package evals

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// Execution wait bounds: how long an execute call holds the request open for a result.
const (
	DefaultExecutionWait  = 30 * time.Second
	MaxExecutionWait      = 2 * time.Minute
	executionPollInterval = 250 * time.Millisecond
)

// InvalidError is a request the caller can fix: a bad config, a missing field, an
// unknown built-in. Handlers report it as a 400.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &InvalidError{Message: fmt.Sprintf(format, args...)}
}

// ValidateTags checks the tags of an evaluator, dataset or test run. A NUL character is
// refused: Postgres reads the tags back as JSON to filter by them, and one such tag would
// break every tag-filtered list.
func ValidateTags(tags []string) error {
	for _, tag := range tags {
		if strings.IndexByte(tag, 0) >= 0 {
			return invalid("tag %q has a NUL character", tag)
		}
	}
	return nil
}

// IsInvalid reports whether err is a request the caller can fix.
func IsInvalid(err error) bool {
	var target *InvalidError
	return errors.As(err, &target)
}

// ServiceStore is the part of the config store the service uses.
type ServiceStore interface {
	ListEvaluators(ctx context.Context, params configstore.EvaluatorListParams) ([]tables.TableEvaluator, int64, error)
	GetEvaluator(ctx context.Context, id string) (*tables.TableEvaluator, error)
	CreateEvaluator(ctx context.Context, evaluator *tables.TableEvaluator, version *tables.TableEvaluatorVersion) error
	UpdateEvaluator(ctx context.Context, evaluator *tables.TableEvaluator) error
	DeleteEvaluator(ctx context.Context, id string) error
	CreateEvaluatorVersion(ctx context.Context, version *tables.TableEvaluatorVersion) error
	UpdateEvaluatorAndAddVersion(ctx context.Context, evaluator *tables.TableEvaluator, version *tables.TableEvaluatorVersion, baseVersion int) error
	GetEvaluatorVersion(ctx context.Context, evaluatorID string, versionNumber int) (*tables.TableEvaluatorVersion, error)
	ListEvaluatorVersions(ctx context.Context, evaluatorID string) ([]tables.TableEvaluatorVersion, error)
	GetEvaluatorVersionsAt(ctx context.Context, versionByEvaluator map[string]int) (map[string]tables.TableEvaluatorVersion, error)
	CreateEvalExecution(ctx context.Context, execution *tables.TableEvalExecution) error
	GetEvalExecution(ctx context.Context, id string) (*tables.TableEvalExecution, error)
	CompleteEvalExecution(ctx context.Context, id string, resultJSON json.RawMessage) error
}

// Service is the evaluator API: definitions, versions, the built-in catalog and
// execution. The HTTP handlers are a thin layer over it.
type Service struct {
	store  ServiceStore
	engine *Engine
	runner *Runner
}

// NewService returns a service. runner may be nil, in which case evaluators can be
// managed but not executed.
func NewService(store ServiceStore, engine *Engine, runner *Runner) *Service {
	return &Service{store: store, engine: engine, runner: runner}
}

// EvalKeyView is a provider key enabled for evaluations, as the API returns it.
type EvalKeyView struct {
	KeyID       string `json:"key_id"`
	Name        string `json:"name"`
	Provider    string `json:"provider"`
	Concurrency int    `json:"concurrency"` // max evaluations in flight on this key
}

// Keys lists the provider keys enabled for evaluations, by provider and then name. It is
// empty when nothing can execute.
func (s *Service) Keys(ctx context.Context) ([]EvalKeyView, error) {
	views := []EvalKeyView{}
	if s.runner == nil {
		return views, nil
	}
	keys, err := s.runner.Keys(ctx)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		views = append(views, EvalKeyView{KeyID: key.ID, Name: key.Name, Provider: key.Provider, Concurrency: key.Concurrency})
	}
	slices.SortFunc(views, func(a, b EvalKeyView) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Name, b.Name), cmp.Compare(a.KeyID, b.KeyID))
	})
	return views, nil
}

// EvaluatorView is an evaluator as the API returns it, with the config of one version.
type EvaluatorView struct {
	tables.TableEvaluator
	Version           int             `json:"version"`                      // the version Config belongs to
	Config            json.RawMessage `json:"config"`                       // secrets redacted
	Variables         []string        `json:"variables"`                    // required inputs
	OptionalVariables []string        `json:"optional_variables,omitempty"` // read when present
	Executable        bool            `json:"executable"`                   // false for human evaluators
}

// EvaluatorInput is the body of a create or update.
type EvaluatorInput struct {
	Name          string          `json:"name"`
	Description   string          `json:"description"`
	Type          EvaluatorType   `json:"type"`
	Tags          []string        `json:"tags"`
	Config        json.RawMessage `json:"config"`
	CommitMessage string          `json:"commit_message"`
	CreatedBy     string          `json:"-"`
}

// ----------------------------------------------------------------------------
// Definitions
// ----------------------------------------------------------------------------

// Create stores a new custom evaluator with its first version.
func (s *Service) Create(ctx context.Context, in EvaluatorInput) (*EvaluatorView, error) {
	return s.create(ctx, in, nil)
}

// modelProvider is the provider a config's model calls go to, or "" when the evaluator
// calls no model. It is stored beside each version for the key status filter.
func (s *Service) modelProvider(evaluatorType EvaluatorType, builtinKey string, config json.RawMessage) string {
	provider, _, needsModel := s.engine.modelOf(Definition{Type: evaluatorType, BuiltinKey: builtinKey, Config: config})
	if !needsModel {
		return ""
	}
	return provider
}

func (s *Service) create(ctx context.Context, in EvaluatorInput, builtinKey *string) (*EvaluatorView, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, invalid("name is required")
	}
	if !IsValidEvaluatorType(in.Type) {
		return nil, invalid("type must be one of ai, programmatic, statistical, api, human")
	}
	if in.Type == EvaluatorTypeStatistical && builtinKey == nil {
		return nil, invalid("a statistical evaluator is created from the catalog: install one of the built-in metrics")
	}
	if err := ValidateTags(in.Tags); err != nil {
		return nil, err
	}
	config, err := s.checkedConfig(in.Type, deref(builtinKey), in.Config)
	if err != nil {
		return nil, err
	}
	evaluator := &tables.TableEvaluator{
		Name:        name,
		Description: in.Description,
		Type:        string(in.Type),
		BuiltinKey:  builtinKey,
		Tags:        in.Tags,
		CreatedBy:   in.CreatedBy,
	}
	version := &tables.TableEvaluatorVersion{
		Config: config, CommitMessage: in.CommitMessage, CreatedBy: in.CreatedBy,
		ModelProvider: s.modelProvider(in.Type, deref(builtinKey), config),
	}
	if err := s.store.CreateEvaluator(ctx, evaluator, version); err != nil {
		return nil, err
	}
	return s.view(evaluator, version), nil
}

// checkedConfig validates a config and returns its stored form. It also builds the
// evaluator, so a problem only the evaluator can see (code that does not compile, an
// unknown built-in) is reported at save time rather than at the first run.
func (s *Service) checkedConfig(evaluatorType EvaluatorType, builtinKey string, raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	config, err := NormalizeConfig(evaluatorType, raw)
	if err != nil {
		return nil, &InvalidError{Message: err.Error()}
	}
	if evaluatorType == EvaluatorTypeHuman {
		return config, nil
	}
	if _, err := s.engine.Build(Definition{Type: evaluatorType, BuiltinKey: builtinKey, Config: config}); err != nil {
		return nil, &InvalidError{Message: err.Error()}
	}
	return config, nil
}

// Get returns an evaluator with its current config.
func (s *Service) Get(ctx context.Context, id string) (*EvaluatorView, error) {
	evaluator, err := s.store.GetEvaluator(ctx, id)
	if err != nil {
		return nil, err
	}
	version, err := s.store.GetEvaluatorVersion(ctx, id, evaluator.CurrentVersion)
	if err != nil {
		return nil, err
	}
	return s.view(evaluator, version), nil
}

// EvaluatorSummary is an evaluator as a listing returns it: no config, but the few
// facts a list shows about it.
type EvaluatorSummary struct {
	tables.TableEvaluator
	Variables     []string   `json:"variables"`                // required inputs
	PassCriterion *Criterion `json:"pass_criterion,omitempty"` // the entry-level rule
	LowerIsBetter bool       `json:"lower_is_better"`
	Provider      string     `json:"provider,omitempty"` // judge or embedding provider, when it calls a model
	Model         string     `json:"model,omitempty"`
	Endpoint      string     `json:"endpoint,omitempty"` // method and host, for an API evaluator
}

// List returns a page of evaluators with a summary of each one's current config, and
// the total before paging. The configs are read in one query for the whole page.
func (s *Service) List(ctx context.Context, params configstore.EvaluatorListParams) ([]EvaluatorSummary, int64, error) {
	if params.KeyStatus != "" {
		// Which providers have an eval key is live state the store cannot see.
		keys, err := s.Keys(ctx)
		if err != nil {
			return nil, 0, err
		}
		// A new slice: the caller's KeyProviders must not be overwritten in place.
		providers := make([]string, 0, len(keys))
		for _, key := range keys {
			if !slices.Contains(providers, key.Provider) {
				providers = append(providers, key.Provider)
			}
		}
		params.KeyProviders = providers
	}
	evaluators, total, err := s.store.ListEvaluators(ctx, params)
	if err != nil {
		return nil, 0, err
	}
	current := make(map[string]int, len(evaluators))
	for _, evaluator := range evaluators {
		current[evaluator.ID] = evaluator.CurrentVersion
	}
	versions, err := s.store.GetEvaluatorVersionsAt(ctx, current)
	if err != nil {
		return nil, 0, err
	}
	summaries := make([]EvaluatorSummary, len(evaluators))
	for i, evaluator := range evaluators {
		summaries[i] = s.summarize(evaluator, versions[evaluator.ID])
	}
	return summaries, total, nil
}

// summarize reads the listing facts out of an evaluator's config. A config that no
// longer parses still lists, with the facts left empty.
func (s *Service) summarize(evaluator tables.TableEvaluator, version tables.TableEvaluatorVersion) EvaluatorSummary {
	summary := EvaluatorSummary{TableEvaluator: evaluator, Variables: []string{}}
	evaluatorType := EvaluatorType(evaluator.Type)
	cfg, err := ParseConfig(evaluatorType, version.Config)
	if err != nil {
		return summary
	}
	common := cfg.Common()
	summary.PassCriterion = &common.PassCriteria.EntryLevel
	summary.LowerIsBetter = common.Reversed
	summary.Variables = s.describe(Definition{
		ID: evaluator.ID, Type: evaluatorType, BuiltinKey: deref(evaluator.BuiltinKey), Version: version.Version, Config: version.Config,
	}).Variables
	switch c := cfg.(type) {
	case *AIConfig:
		summary.Provider, summary.Model = c.Provider, c.Model
	case *StatisticalConfig:
		summary.Provider, summary.Model = c.EmbeddingProvider, c.EmbeddingModel
	case *APIConfig:
		// Only the method and host: a path or query may carry identifiers.
		if parsed, err := url.Parse(c.URL); err == nil {
			summary.Endpoint = c.Method + " " + parsed.Host
		}
	}
	return summary
}

// evaluatorUpdateAttempts bounds how often Update builds a save again after another save
// added a version first.
const evaluatorUpdateAttempts = 3

// Update changes an evaluator. Name, description and tags change in place. A config
// that differs from the current one becomes a new version; an unchanged config does not.
// The new version is built on the current one (its stored secrets stand behind redacted
// values), so when another save adds a version in between, Update reads the evaluator
// again and builds the save on that version.
func (s *Service) Update(ctx context.Context, id string, in EvaluatorInput) (*EvaluatorView, error) {
	for attempt := 1; ; attempt++ {
		view, err := s.update(ctx, id, in)
		if !errors.Is(err, configstore.ErrEvaluatorVersionConflict) || attempt == evaluatorUpdateAttempts {
			return view, err
		}
	}
}

func (s *Service) update(ctx context.Context, id string, in EvaluatorInput) (*EvaluatorView, error) {
	evaluator, err := s.store.GetEvaluator(ctx, id)
	if err != nil {
		return nil, err
	}
	current, err := s.store.GetEvaluatorVersion(ctx, id, evaluator.CurrentVersion)
	if err != nil {
		return nil, err
	}
	if in.Type != "" && string(in.Type) != evaluator.Type {
		return nil, invalid("the type of an evaluator cannot be changed")
	}
	if err := ValidateTags(in.Tags); err != nil {
		return nil, err
	}
	if name := strings.TrimSpace(in.Name); name != "" {
		evaluator.Name = name
	}
	evaluator.Description = in.Description
	evaluator.Tags = in.Tags

	// The config is checked before anything is written: a save that is refused must
	// not leave the new name, description and tags behind.
	var next *tables.TableEvaluatorVersion
	if len(in.Config) > 0 {
		evaluatorType := EvaluatorType(evaluator.Type)
		// A client saves the redacted config it was shown; stored secrets are put back first.
		incoming, err := RestoreRedactedSecrets(evaluatorType, in.Config, current.Config)
		if err != nil {
			return nil, &InvalidError{Message: err.Error()}
		}
		config, err := s.checkedConfig(evaluatorType, deref(evaluator.BuiltinKey), incoming)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(config, current.Config) {
			next = &tables.TableEvaluatorVersion{
				EvaluatorID: id, Config: config, CommitMessage: in.CommitMessage, CreatedBy: in.CreatedBy,
				ModelProvider: s.modelProvider(evaluatorType, deref(evaluator.BuiltinKey), config),
			}
		}
	}
	// A rename with a new config is one write, so a version that cannot be stored does not
	// leave the new name behind.
	if next == nil {
		if err := s.store.UpdateEvaluator(ctx, evaluator); err != nil {
			return nil, err
		}
	} else {
		if err := s.store.UpdateEvaluatorAndAddVersion(ctx, evaluator, next, current.Version); err != nil {
			return nil, err
		}
		evaluator.CurrentVersion = next.Version
		current = next
	}
	return s.view(evaluator, current), nil
}

// Delete soft-deletes an evaluator.
func (s *Service) Delete(ctx context.Context, id string) error {
	return s.store.DeleteEvaluator(ctx, id)
}

// Duplicate copies an evaluator's current config under a new name.
func (s *Service) Duplicate(ctx context.Context, id, name, createdBy string) (*EvaluatorView, error) {
	evaluator, err := s.store.GetEvaluator(ctx, id)
	if err != nil {
		return nil, err
	}
	version, err := s.store.GetEvaluatorVersion(ctx, id, evaluator.CurrentVersion)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		name = evaluator.Name + " (copy)"
	}
	// The stored config is copied as it is, sealed secrets included.
	return s.create(ctx, EvaluatorInput{
		Name:          name,
		Description:   evaluator.Description,
		Type:          EvaluatorType(evaluator.Type),
		Tags:          evaluator.Tags,
		Config:        version.Config,
		CommitMessage: "Copied from " + evaluator.Name,
		CreatedBy:     createdBy,
	}, evaluator.BuiltinKey)
}

// Versions lists an evaluator's versions, newest first, with secrets redacted.
func (s *Service) Versions(ctx context.Context, id string) ([]tables.TableEvaluatorVersion, error) {
	evaluator, err := s.store.GetEvaluator(ctx, id)
	if err != nil {
		return nil, err
	}
	versions, err := s.store.ListEvaluatorVersions(ctx, id)
	if err != nil {
		return nil, err
	}
	for i := range versions {
		versions[i].Config = RedactConfig(EvaluatorType(evaluator.Type), versions[i].Config)
	}
	return versions, nil
}

// Version returns an evaluator as of one version.
func (s *Service) Version(ctx context.Context, id string, versionNumber int) (*EvaluatorView, error) {
	evaluator, err := s.store.GetEvaluator(ctx, id)
	if err != nil {
		return nil, err
	}
	version, err := s.store.GetEvaluatorVersion(ctx, id, versionNumber)
	if err != nil {
		return nil, err
	}
	return s.view(evaluator, version), nil
}

// view assembles the API form of an evaluator at a version.
func (s *Service) view(evaluator *tables.TableEvaluator, version *tables.TableEvaluatorVersion) *EvaluatorView {
	evaluatorType := EvaluatorType(evaluator.Type)
	view := &EvaluatorView{
		TableEvaluator: *evaluator,
		Version:        version.Version,
		Config:         RedactConfig(evaluatorType, version.Config),
		Executable:     evaluatorType != EvaluatorTypeHuman,
	}
	described := s.describe(Definition{
		ID: evaluator.ID, Type: evaluatorType, BuiltinKey: deref(evaluator.BuiltinKey), Version: version.Version, Config: version.Config,
	})
	view.Variables, view.OptionalVariables = described.Variables, described.OptionalVariables
	return view
}

// ----------------------------------------------------------------------------
// Validation
// ----------------------------------------------------------------------------

// Validation is the outcome of checking a config without saving or running it.
type Validation struct {
	Valid             bool            `json:"valid"`
	Error             string          `json:"error,omitempty"`
	Variables         []string        `json:"variables"`
	OptionalVariables []string        `json:"optional_variables,omitempty"`
	Config            json.RawMessage `json:"config,omitempty"` // the config with defaults filled in
}

// Validate checks a config as a save would, and reports the variables it reads. An
// editor calls it as the user types.
func (s *Service) Validate(evaluatorType EvaluatorType, builtinKey string, raw json.RawMessage) Validation {
	if !IsValidEvaluatorType(evaluatorType) {
		return Validation{Error: "type must be one of ai, programmatic, statistical, api, human", Variables: []string{}}
	}
	config, err := s.checkedConfig(evaluatorType, builtinKey, raw)
	if err != nil {
		return Validation{Error: err.Error(), Variables: []string{}}
	}
	out := s.describe(Definition{Type: evaluatorType, BuiltinKey: builtinKey, Config: config})
	out.Valid = true
	out.Config = RedactConfig(evaluatorType, config)
	return out
}

// ValidateSaved checks the edited config of a saved evaluator against what a save would
// accept. A save refuses a changed type and checks the stored type and builtin key, so
// the same applies here and the body's builtin key is ignored. The editor holds the
// config it was shown, with stored secrets redacted, so the stored secrets are put back
// first, as Update does. The answer is redacted like any other. An unknown evaluator is
// an error; an invalid config is the answer, as with Validate.
func (s *Service) ValidateSaved(ctx context.Context, id string, evaluatorType EvaluatorType, _ string, raw json.RawMessage) (Validation, error) {
	evaluator, err := s.store.GetEvaluator(ctx, id)
	if err != nil {
		return Validation{}, err
	}
	if evaluatorType != "" && string(evaluatorType) != evaluator.Type {
		return Validation{Error: "the type of an evaluator cannot be changed", Variables: []string{}}, nil
	}
	current, err := s.store.GetEvaluatorVersion(ctx, id, evaluator.CurrentVersion)
	if err != nil {
		return Validation{}, err
	}
	storedType := EvaluatorType(evaluator.Type)
	restored, err := RestoreRedactedSecrets(storedType, raw, current.Config)
	if err != nil {
		return Validation{Error: err.Error(), Variables: []string{}}, nil
	}
	return s.Validate(storedType, deref(evaluator.BuiltinKey), restored), nil
}

// describe reports the variables a definition reads.
func (s *Service) describe(def Definition) Validation {
	out := Validation{Variables: []string{}}
	cfg, err := ParseConfig(def.Type, def.Config)
	if err != nil {
		return out
	}
	out.OptionalVariables = sortedKeys(cfg.Common().OptionalVariables)
	if def.Type == EvaluatorTypeHuman {
		out.Variables = sortedKeys(cfg.Common().Variables)
		return out
	}
	if b, err := s.engine.build(context.Background(), def); err == nil {
		out.Variables = append(out.Variables, b.required...)
	}
	if programmatic, ok := cfg.(*ProgrammaticConfig); ok {
		if params, err := ProgrammaticVariables(programmatic.Code); err == nil {
			out.OptionalVariables = append(out.OptionalVariables, params.Optional...)
		}
	}
	if entry, ok := CatalogEntryFor(def.BuiltinKey); ok && def.BuiltinKey != "" {
		out.OptionalVariables = append(out.OptionalVariables, entry.OptionalVariables...)
	}
	return out
}

// ----------------------------------------------------------------------------
// Catalog
// ----------------------------------------------------------------------------

// InstallInput is the body of a catalog install.
type InstallInput struct {
	Name         string         `json:"name"` // defaults to the built-in's name
	Description  string         `json:"description"`
	Tags         []string       `json:"tags"`
	Provider     string         `json:"provider"`
	Model        string         `json:"model"`
	ModelParams  map[string]any `json:"model_params"`
	PassCriteria *PassCriteria  `json:"pass_criteria"`
	CreatedBy    string         `json:"-"`
}

// Install creates an evaluator from a built-in.
func (s *Service) Install(ctx context.Context, key string, in InstallInput) (*EvaluatorView, error) {
	entry, ok := CatalogEntryFor(key)
	if !ok {
		return nil, configstore.ErrNotFound
	}
	config, err := entry.InstallConfig(InstallOptions{Provider: in.Provider, Model: in.Model, ModelParams: in.ModelParams, PassCriteria: in.PassCriteria})
	if err != nil {
		return nil, &InvalidError{Message: err.Error()}
	}
	name, description := in.Name, in.Description
	if strings.TrimSpace(name) == "" {
		name = entry.Name
	}
	if description == "" {
		description = entry.Description
	}
	return s.create(ctx, EvaluatorInput{
		Name: name, Description: description, Type: entry.Type, Tags: in.Tags, Config: config,
		CommitMessage: "Installed from the catalog", CreatedBy: in.CreatedBy,
	}, &key)
}

// ----------------------------------------------------------------------------
// Execution
// ----------------------------------------------------------------------------

// ExecuteInput asks for one evaluator run. Either EvaluatorID names a saved evaluator,
// or Draft carries an unsaved one.
type ExecuteInput struct {
	EvaluatorID string            `json:"-"`
	Version     int               `json:"version"` // 0 means the current version
	Draft       *DraftEvaluator   `json:"draft"`
	Variables   map[string]string `json:"variables"`
	WaitMs      *int              `json:"wait_ms"` // how long to hold the call for a result
	CreatedBy   string            `json:"-"`
}

// DraftEvaluator is an evaluator that has not been saved, as an editor's test panel
// sends it.
type DraftEvaluator struct {
	Type        EvaluatorType   `json:"type"`
	BuiltinKey  string          `json:"builtin_key"`
	Config      json.RawMessage `json:"config"`
	EvaluatorID string          `json:"evaluator_id"` // evaluator being edited; its stored secrets stand behind redacted values
}

// ExecutionView is an execution as the API returns it.
type ExecutionView struct {
	ID               string     `json:"id"`
	Status           string     `json:"status"`
	EvaluatorID      *string    `json:"evaluator_id,omitempty"`
	EvaluatorVersion int        `json:"evaluator_version,omitempty"`
	KeyID            string     `json:"key_id,omitempty"`
	Result           *Result    `json:"result,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	StartedAt        *time.Time `json:"started_at,omitempty"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
}

// Execute queues one evaluator run and waits for its result. Every run goes through
// the queue, so a model-calling evaluator always runs on an eval key within that key's
// concurrency. If the result is not ready when the wait ends, the execution is
// returned as it stands and the caller polls Execution for the rest.
func (s *Service) Execute(ctx context.Context, in ExecuteInput) (*ExecutionView, error) {
	if s.runner == nil {
		return nil, errors.New("evaluations are not available: no queue is configured")
	}
	if in.Version < 0 {
		return nil, invalid("version must be 0 or more")
	}
	def, err := s.definitionFor(ctx, in)
	if err != nil {
		return nil, err
	}
	// Built here so a broken evaluator is refused at once instead of failing in the queue.
	if _, err := s.engine.Build(def); err != nil {
		if errors.Is(err, ErrNotExecutable) {
			return nil, invalid("a human evaluator is scored by reviewers and cannot be executed")
		}
		return nil, &InvalidError{Message: err.Error()}
	}

	snapshot, err := json.Marshal(def)
	if err != nil {
		return nil, err
	}
	variables := in.Variables
	if variables == nil {
		variables = map[string]string{}
	}
	variablesJSON, err := json.Marshal(variables)
	if err != nil {
		return nil, err
	}
	execution := &tables.TableEvalExecution{
		EvaluatorVersion: def.Version,
		Definition:       snapshot,
		Variables:        variablesJSON,
		CreatedBy:        in.CreatedBy,
	}
	if def.ID != "" {
		execution.EvaluatorID = &def.ID
	}
	if err := s.store.CreateEvalExecution(ctx, execution); err != nil {
		return nil, err
	}

	done, cancel := s.runner.Watch(execution.ID)
	defer cancel()
	if err := s.runner.Submit(ctx, &Job{ID: execution.ID, Definition: def, Input: Input{Variables: variables}}); err != nil {
		// A failed queue publish may still have stored the message, so the row stays queued:
		// the message runs if it exists, and the runner's sweep publishes the job again
		// under the same message ID if it does not. The caller gets the execution to poll,
		// as for a publish that succeeded. Every other failure means the job was never
		// placed, and the row must not sit queued forever for it.
		var unknown *placementUnknownError
		if errors.As(err, &unknown) {
			if logger := s.runner.opts.Logger; logger != nil {
				logger.Warn("evals: execution %s stays queued after an uncertain publish: %v", execution.ID, err)
			}
			return s.await(ctx, queuedView(execution), done, waitFor(in.WaitMs))
		}
		// The write has its own deadline: a store that stops answering must not hold the API
		// call open. It holds only while the row is still queued and unrouted: another
		// instance's sweep may have placed it on a key enabled since, and then it runs.
		writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), completeWriteTimeout)
		closed, writeErr := s.runner.store.CompleteQueuedJob(writeCtx, execution.ID, "", errorResult(err))
		cancelWrite()
		if closed && writeErr == nil {
			return nil, err
		}
		// The row stays queued and the runner's sweep picks it up, or another instance
		// already placed it, so the execution still ends. The caller gets its ID and the
		// queued status to poll, rather than an error that hides it. This does not wait.
		return queuedView(execution), nil
	}
	return s.await(ctx, queuedView(execution), done, waitFor(in.WaitMs))
}

// queuedView is the view of an execution that was just inserted and not yet run.
func queuedView(execution *tables.TableEvalExecution) *ExecutionView {
	return &ExecutionView{
		ID: execution.ID, Status: tables.EvalExecutionQueued, EvaluatorID: execution.EvaluatorID,
		EvaluatorVersion: execution.EvaluatorVersion, CreatedAt: execution.CreatedAt,
	}
}

// definitionFor resolves what an execute call should run. When the draft carries an
// EvaluatorID, the stored config's secrets replace the redacted values in the draft.
func (s *Service) definitionFor(ctx context.Context, in ExecuteInput) (Definition, error) {
	if in.Draft != nil {
		draft := in.Draft
		if !IsValidEvaluatorType(draft.Type) {
			return Definition{}, invalid("draft.type must be one of ai, programmatic, statistical, api, human")
		}
		raw := draft.Config
		if len(raw) == 0 {
			raw = json.RawMessage(`{}`)
		}
		if draft.EvaluatorID != "" {
			saved, err := s.store.GetEvaluator(ctx, draft.EvaluatorID)
			if err != nil {
				return Definition{}, err
			}
			current, err := s.store.GetEvaluatorVersion(ctx, saved.ID, saved.CurrentVersion)
			if err != nil {
				return Definition{}, err
			}
			restored, err := RestoreRedactedSecrets(draft.Type, raw, current.Config)
			if err != nil {
				return Definition{}, &InvalidError{Message: err.Error()}
			}
			raw = restored
		}
		config, err := NormalizeConfig(draft.Type, raw)
		if err != nil {
			return Definition{}, &InvalidError{Message: err.Error()}
		}
		// No ID or version: a draft has no stable identity, so it is never cached.
		return Definition{Type: draft.Type, BuiltinKey: draft.BuiltinKey, Config: config}, nil
	}
	if in.EvaluatorID == "" {
		return Definition{}, invalid("an evaluator id or a draft is required")
	}
	if in.Version < 0 {
		return Definition{}, invalid("version must be 0 (the current version) or a saved version number")
	}
	evaluator, err := s.store.GetEvaluator(ctx, in.EvaluatorID)
	if err != nil {
		return Definition{}, err
	}
	versionNumber := in.Version
	if versionNumber <= 0 {
		versionNumber = evaluator.CurrentVersion
	}
	version, err := s.store.GetEvaluatorVersion(ctx, evaluator.ID, versionNumber)
	if err != nil {
		return Definition{}, err
	}
	return Definition{
		ID: evaluator.ID, Name: evaluator.Name, Type: EvaluatorType(evaluator.Type),
		BuiltinKey: deref(evaluator.BuiltinKey), Version: version.Version, Config: version.Config,
	}, nil
}

// Definition returns everything the engine needs to run a saved evaluator: the given
// version, or its current one when version is 0. A test run copies it at start.
func (s *Service) Definition(ctx context.Context, evaluatorID string, version int) (Definition, error) {
	return s.definitionFor(ctx, ExecuteInput{EvaluatorID: evaluatorID, Version: version})
}

// Describe reports the variables a definition reads.
func (s *Service) Describe(def Definition) Validation {
	return s.describe(def)
}

// waitFor bounds the requested wait.
func waitFor(waitMs *int) time.Duration {
	if waitMs == nil {
		return DefaultExecutionWait
	}
	// Clamp before converting: a huge millisecond count would overflow the multiplication.
	if *waitMs < 0 {
		return 0
	}
	if *waitMs > int(MaxExecutionWait/time.Millisecond) {
		return MaxExecutionWait
	}
	return time.Duration(*waitMs) * time.Millisecond
}

// await waits for an execution to complete. This instance is told directly when it
// runs the job itself; a job run by another instance is seen by polling the store.
// last is the execution as it was queued. With no wait the store is read once, within
// completeWriteTimeout. With a wait, the store reads share its deadline. Either way a store
// that stops answering cannot hold the call open; when the wait ends, the last execution
// observed is returned.
//
// The execution is stored and queued by then, so a failed read does not fail the call:
// the last execution observed is returned with its ID to poll. Only the end of the
// request's own context is an error.
//
// Neither deadline is derived from ctx itself. ctx may be a *fasthttp.RequestCtx, whose
// Done() stays closed after a shutdown drains connections while Err() returns to nil, and
// the watcher WithTimeout starts for such a parent panics (see handlers.RequestWorkContext).
// Both derive from context.WithoutCancel(ctx), and the wait loop reads ctx.Done() in its
// select, which starts no watcher. A store read is ended when the caller goes away through
// followCaller, which acts on ctx.Done() only while ctx.Err() reports the end.
func (s *Service) await(ctx context.Context, last *ExecutionView, done <-chan struct{}, wait time.Duration) (*ExecutionView, error) {
	base := context.WithoutCancel(ctx)
	if wait <= 0 {
		// A request context has no deadline of its own, so the one read gets one: a store
		// that stops answering must not hold the call and hide the execution's ID.
		timed, cancelTimed := context.WithTimeout(base, completeWriteTimeout)
		readCtx, cancelRead := followCaller(ctx, timed)
		view, err := s.Execution(readCtx, last.ID)
		cancelRead()
		cancelTimed()
		if err != nil {
			return s.lastOnReadError(ctx, last, err)
		}
		return view, nil
	}
	waitCtx, cancel := context.WithTimeout(base, wait)
	defer cancel()
	poll := time.NewTicker(executionPollInterval)
	defer poll.Stop()
	for {
		readCtx, cancelRead := followCaller(ctx, waitCtx)
		view, err := s.Execution(readCtx, last.ID)
		cancelRead()
		if err != nil {
			if ctx.Err() == nil && waitCtx.Err() != nil {
				return last, nil // the wait ended during the read
			}
			return s.lastOnReadError(ctx, last, err)
		}
		last = view
		if view.Status == tables.EvalExecutionCompleted {
			return view, nil
		}
		select {
		case <-done:
			done = nil // a closed channel would spin the loop; the next read sees the result
		case <-poll.C:
		case <-waitCtx.Done():
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return last, nil
		case <-ctx.Done():
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return last, nil
		}
	}
}

// followCaller returns a context for one store read: it ends with read, and when the
// caller's ctx ends. A drained *fasthttp.RequestCtx closes Done() while Err() stays nil,
// and that does not end the read, so its own deadline still holds. The returned func
// stops the goroutine that watches ctx and must be called once the read returns.
func followCaller(ctx, read context.Context) (context.Context, context.CancelFunc) {
	read, cancel := context.WithCancel(read)
	finished := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			if ctx.Err() != nil {
				cancel()
			}
		case <-finished:
		}
	}()
	return read, func() {
		close(finished)
		cancel()
	}
}

// lastOnReadError answers a failed read of a queued execution with the last view of it,
// unless the request's own context ended.
func (s *Service) lastOnReadError(ctx context.Context, last *ExecutionView, err error) (*ExecutionView, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if s.runner != nil {
		s.runner.warn("evals: failed to read execution %s after queueing it, returning it as queued: %v", last.ID, err)
	}
	return last, nil
}

// Execution returns an execution and, once it has completed, its result.
func (s *Service) Execution(ctx context.Context, id string) (*ExecutionView, error) {
	execution, err := s.store.GetEvalExecution(ctx, id)
	if err != nil {
		return nil, err
	}
	view := &ExecutionView{
		ID:               execution.ID,
		Status:           execution.Status,
		EvaluatorID:      execution.EvaluatorID,
		EvaluatorVersion: execution.EvaluatorVersion,
		KeyID:            execution.KeyID,
		CreatedAt:        execution.CreatedAt,
		StartedAt:        execution.StartedAt,
		CompletedAt:      execution.CompletedAt,
	}
	if len(execution.Result) > 0 {
		result, err := DecodeResult(execution.Result)
		if err != nil {
			return nil, err
		}
		view.Result = &result
	}
	return view, nil
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
