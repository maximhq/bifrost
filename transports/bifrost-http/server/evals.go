package server

import (
	"context"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/evals"
	"github.com/maximhq/bifrost/framework/evals/datasets"
	"github.com/maximhq/bifrost/framework/evals/runs"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/queue"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/handlers"
	"gorm.io/gorm"
)

const (
	// evalKeysCacheTTL bounds how stale the list of eval keys may be. The runner asks
	// for it on every job it places and every job it runs, so it is not rebuilt each time.
	evalKeysCacheTTL = time.Second
	// evalKeysCacheName names the live store cache of the eval keys, held under one key.
	evalKeysCacheName = "evals_eval_keys"
	evalKeysCacheKey  = "keys"
	// evalsShutdownTimeout is how long shutdown waits for running evaluations. All of
	// the server's cleanup shares 30 seconds, and the client and the stores close
	// after this, so it takes a third. A job cut short stays in a durable queue.
	evalsShutdownTimeout = 10 * time.Second
)

// evalsRuntime is the part of the evals feature that runs in the background and must
// be stopped on shutdown.
type evalsRuntime struct {
	runner *evals.Runner
	queue  queue.Queue
}

// setupEvals builds the evaluator engine, its queue and runner, and returns the service the
// evals API serves and the service the test runs API is built on. Both are nil when there is
// no config store to keep evaluators in.
func (s *BifrostHTTPServer) setupEvals(ctx context.Context) (*evals.Service, *runs.Service) {
	if s.Config == nil || s.Config.ConfigStore == nil || s.Client == nil {
		return nil, nil
	}
	// RegisterAPIRoutes has one caller today; if that changes, a second call must not
	// leave the first one's consumers running.
	s.shutdownEvals()

	// An evaluator's model call has no caller behind it: the job may run later and on
	// another instance. It goes through the plugin pipeline as a key-less request, so it
	// is logged and governed like one, and it is pinned to the eval key by the adapter.
	judgeOptions := evals.BifrostJudgeOptions{
		PrepareContext: func(_ context.Context, bifrostCtx *schemas.BifrostContext) {
			bifrostCtx.SetGrant(grant.New())
		},
	}
	judge := evals.NewBifrostJudge(s.Client.ChatCompletionRequest, s.Client.ResponsesRequest, judgeOptions)
	embedder := evals.NewBifrostEmbedder(s.Client.EmbeddingRequest, judgeOptions)

	engine := evals.NewEngine(evals.EngineOptions{LiveStore: s.Config.LiveStore})
	evals.RegisterAIEvaluator(engine, judge)
	evals.RegisterBuiltinAIEvaluators(engine, judge)
	evals.RegisterProgrammaticEvaluator(engine, evals.ProgrammaticOptions{})
	evals.RegisterAPIEvaluator(engine, evals.APIOptions{})
	evals.RegisterStatisticalEvaluators(engine, embedder)

	// A test run's work goes through the same runner as every other evaluation, so the
	// runner's job store has to know the jobs of runs. The run service is built first,
	// without a runner: it reads evaluator definitions through a service that needs none.
	var logs datasets.LogReader
	if s.Config.LogsStore != nil {
		logs = s.Config.LogsStore
	}
	runService := runs.NewService(runs.Options{
		Store:      s.Config.ConfigStore,
		Datasets:   datasets.NewService(s.Config.ConfigStore, logs),
		Evaluators: evals.NewService(s.Config.ConfigStore, engine, nil),
		Engine:     engine,
		Model:      evals.NewBifrostModelCaller(s.Client.ChatCompletionRequest, s.Client.ResponsesRequest, judgeOptions),
		LiveStore:  s.Config.LiveStore,
	})

	q, forgets := s.newEvalsQueue(ctx)
	if q == nil {
		// Evaluators and runs can still be read; starting one reports the reason.
		return evals.NewService(s.Config.ConfigStore, engine, nil), runService
	}
	jobs := runs.NewJobStore(evals.NewExecutionJobStore(s.Config.ConfigStore), runService)
	runner := evals.NewRunner(q, engine, s.evalKeySource(), jobs, evals.RunnerOptions{Volatile: forgets, Logger: logger})
	// The run service has its runner before the runner starts: on a queue that forgets,
	// starting it puts unfinished work back, and that work queues more through the service.
	runService.SetRunner(runner)
	if err := runner.Start(ctx); err != nil {
		logger.Error("failed to start the evals runner, evaluators and test runs cannot be executed: %v", err)
		runService.SetRunner(nil)
		_ = q.Close(ctx)
		return evals.NewService(s.Config.ConfigStore, engine, nil), runService
	}
	s.evals = &evalsRuntime{runner: runner, queue: q}
	evaluators := evals.NewService(s.Config.ConfigStore, engine, runner)
	// Tracing projects can run evaluators on their traces as they complete.
	s.traceEvaluator = handlers.NewTraceEvaluator(evaluators)
	s.wireTraceEvaluator()
	return evaluators, runService
}

// newEvalsQueue returns the queue evaluations run on: backed by the log store when one
// is configured, so jobs survive a restart and are shared between instances, and
// in-memory otherwise. The second result reports that the queue loses its messages when the
// gateway stops, so the runner knows to put unfinished jobs back when it starts.
//
// With a log store there is no in-memory fallback. Other instances may share the
// execution store, and a runner on a queue that forgets takes over every running job on
// start, theirs included. When the log store cannot back the queue, evaluations are
// unavailable and the reason is logged. Without a log store the in-memory queue is used only when
// no other gateway can share the config store, since a database shared with another gateway would
// have both run the same jobs.
func (s *BifrostHTTPServer) newEvalsQueue(ctx context.Context) (queue.Queue, bool) {
	if s.Config.LogsStore != nil {
		q, err := queue.NewQueue(ctx, &queue.Config{Enabled: true, Type: queue.QueueTypeLogStore, Config: &queue.LogStoreQueueConfig{}}, queue.Dependencies{
			LogStore: s.Config.LogsStore,
			Locker:   configstore.NewDistributedLockManager(s.Config.ConfigStore, logger, configstore.WithDefaultTTL(30*time.Second)),
		}, logger)
		if err == nil && q != nil {
			return q, false
		}
		logger.Error("evals: the log store cannot back the evaluation queue, evaluators cannot be executed: %v", err)
		return nil, false
	}
	if configStoreMayBeShared(s.Config.ConfigStore) {
		logger.Error("evals: with no log store the evaluation queue is in memory, and another gateway sharing this config store would run its jobs a second time, so evaluators cannot be executed; enable the log store to run them")
		return nil, false
	}
	q, err := queue.NewQueue(ctx, &queue.Config{Enabled: true, Type: queue.QueueTypeMemory}, queue.Dependencies{}, logger)
	if err != nil {
		logger.Error("evals: failed to create the evaluation queue, evaluators cannot be executed: %v", err)
		return nil, false
	}
	return q, true
}

// configStoreMayBeShared reports whether another gateway can use the same config store: any database
// that is not a local SQLite file. A gateway with no config store shares nothing.
func configStoreMayBeShared(store configstore.ConfigStore) bool {
	if store == nil {
		return false
	}
	withDB, ok := store.(interface{ DB() *gorm.DB })
	if !ok {
		return true
	}
	db := withDB.DB()
	return db == nil || db.Dialector == nil || db.Dialector.Name() != "sqlite"
}

// evalKeySource lists the provider keys marked "use for evaluations". Only enabled keys
// count. The list is kept briefly in a live store cache: it is read far more often than
// keys change. Without the cache (one of that name already exists) every call lists the
// keys again, which is slower but correct.
func (s *BifrostHTTPServer) evalKeySource() evals.KeySource {
	cache, err := s.Config.LiveStore.NewCache[[]evals.EvalKey](context.Background(), evalKeysCacheName,
		livestore.WithSharedFills[[]evals.EvalKey](),
		livestore.WithCacheTTL(func([]evals.EvalKey) time.Duration { return evalKeysCacheTTL }))
	if err != nil {
		logger.Warn("evals: the eval key list is not cached: %v", err)
		return func(context.Context) ([]evals.EvalKey, error) { return s.listEvalKeys(), nil }
	}
	return func(ctx context.Context) ([]evals.EvalKey, error) {
		if keys, ok := cache.Get(evalKeysCacheKey); ok {
			return keys, nil
		}
		return cache.Fill(ctx, evalKeysCacheKey, func() ([]evals.EvalKey, string, error) {
			return s.listEvalKeys(), "", nil
		})
	}
}

func (s *BifrostHTTPServer) listEvalKeys() []evals.EvalKey {
	var keys []evals.EvalKey
	s.Config.LiveStore.Collections.Providers.Range(func(p *registry.Provider) bool {
		provider, config := p.Name, p.Config
		// Key selection checks a key against the provider's base type (a vLLM key serves
		// only its instance's model), so placement checks it the same way.
		baseProviderType := provider
		if config.CustomProviderConfig != nil && config.CustomProviderConfig.BaseProviderType != "" {
			baseProviderType = config.CustomProviderConfig.BaseProviderType
		}
		for _, key := range s.Config.GetProviderKeys(provider) {
			if key.UseForEvals == nil || !*key.UseForEvals {
				continue
			}
			if key.Enabled != nil && !*key.Enabled {
				continue
			}
			// Core refuses a key without the credential or config it needs for any
			// request, so a job pinned to one would fail without trying a sibling key.
			if !bifrost.KeyUsableOn(baseProviderType, &key) {
				continue
			}
			concurrency := evals.DefaultEvalKeyConcurrency
			if key.EvalConcurrency != nil && *key.EvalConcurrency > 0 {
				// A value saved before the maximum existed must not start that many workers.
				concurrency = min(*key.EvalConcurrency, evals.MaxEvalKeyConcurrency)
			}
			served := key // GetProviderKeys returns a copy, so Supports can keep it
			keys = append(keys, evals.EvalKey{
				ID:          key.ID,
				Name:        key.Name,
				Provider:    string(provider),
				Concurrency: concurrency,
				Supports: func(model string) bool {
					return bifrost.KeySupportsModelOn(baseProviderType, &served, model)
				},
			})
		}
		return true
	})
	return keys
}

// shutdownEvals stops consuming evaluation jobs and waits for the ones in flight. Jobs
// still queued stay in the queue for the next start, when the queue is durable.
func (s *BifrostHTTPServer) shutdownEvals() {
	if s.evals == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), evalsShutdownTimeout)
	defer cancel()
	if err := s.evals.runner.Close(ctx); err != nil {
		logger.Warn("evals: runner did not shut down cleanly: %v", err)
	}
	if err := s.evals.queue.Close(ctx); err != nil {
		logger.Warn("evals: queue did not shut down cleanly: %v", err)
	}
	s.evals = nil
}

// evalDatasetsService builds the service behind the dataset API. Datasets live in the
// config store, so there is nothing to serve without one and it returns nil. The log store
// is optional: without it rows cannot be added from logs or sessions, and everything else
// works.
func (s *BifrostHTTPServer) evalDatasetsService() *datasets.Service {
	if s.Config.ConfigStore == nil {
		return nil
	}
	var logs datasets.LogReader
	if s.Config.LogsStore != nil {
		logs = s.Config.LogsStore
	}
	service := datasets.NewService(s.Config.ConfigStore, logs)
	service.SetLogger(logger)
	if s.Config.LogsStore != nil {
		// Rows can be curated from spans of pushed traces too.
		service.SetSpanReader(s.Config.LogsStore)
	}
	// Uploaded files go to the object store when the gateway has one. Without it
	// they are kept in the config database, with a size cap.
	if s.Config.ObjectStore != nil {
		service.SetFileStore(s.Config.ObjectStore)
	}
	return service
}
