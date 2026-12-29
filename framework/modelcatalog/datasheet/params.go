package datasheet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/tidwall/gjson"
)

// LoadModelParamsFromDB bulk-loads model parameters from the DB into the
// provider-utils cache and the in-memory supportedResponseTypes /
// supportedParams indexes. Returns the row count so the composer can decide
// whether to background-sync from URL afterwards.
//
// The provider-utils cache-miss handler in the composer still loads one row
// at a time when an unknown model is queried; both paths use the same JSON
// shape stored in the table.
func (s *Store) LoadModelParamsFromDB(ctx context.Context) (int, error) {
	if s.configStore == nil {
		return 0, nil
	}
	s.modelParamsSyncMu.Lock()
	defer s.modelParamsSyncMu.Unlock()
	rows, err := s.configStore.GetModelParameters(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to load model parameters from database: %w", err)
	}
	if len(rows) == 0 && !s.hasParamsPatches() {
		if s.logger != nil {
			s.logger.Debug("no model parameters rows in database")
		}
		return 0, nil
	}
	paramsData := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		paramsData[row.Model] = json.RawMessage(row.Data)
	}
	applied := s.applyModelParameters(paramsData)
	if s.logger != nil {
		s.logger.Debug("loaded %d model parameters records from database into cache (%d rows scanned)", applied, len(rows))
	}
	return applied, nil
}

// SyncModelParamsFromURL fetches model parameters from the configured URL,
// persists to DB (when configStore != nil), and refreshes the in-memory
// indexes. On URL failure it falls back to DB records when any exist.
func (s *Store) SyncModelParamsFromURL(ctx context.Context) error {
	_, err := s.BeginSync().SyncModelParameters(ctx, AutomaticSync, nil)
	return err
}

// SyncModelParameters reports whether it wrote fresh parameters. Falling back
// to stored rows or keeping all existing rows leaves updated false.
// onCommit runs after a nonempty batch commits, before publication in memory.
func (a SyncAttempt) SyncModelParameters(ctx context.Context, mode SyncMode, onCommit func()) (updated bool, err error) {
	s := a.store
	if s.logger != nil {
		s.logger.Debug("starting model parameters synchronization")
	}

	// Only the fetch is bounded so a hung URL cannot starve the DB fallback below.
	fetchCtx, cancel := context.WithTimeout(ctx, paramsFetchTimeout)
	paramsData, err := withRetries(fetchCtx, urlFetchMaxRetries, urlFetchMaxBackoff, func() (map[string]json.RawMessage, error) {
		return s.loadModelParametersFromURL(fetchCtx)
	})
	cancel()
	if err != nil {
		if mode == ManualSync {
			return false, fmt.Errorf("failed to download model parameters: %w", err)
		}
		if s.configStore != nil {
			rows, dbErr := s.configStore.GetModelParameters(ctx)
			if dbErr != nil {
				return false, fmt.Errorf("failed to load model parameters from URL (%v) and failed to get model parameters records: %w", err, dbErr)
			}
			if len(rows) > 0 {
				if s.logger != nil {
					s.logger.Error("failed to load model parameters from URL, falling back to existing database records: %v", err)
				}
				return false, nil
			}
		}
		return false, fmt.Errorf("failed to load model parameters from URL and no existing data in database: %w", err)
	}

	// Reject unusable rows before either persistence or publication. A valid
	// sibling must not let a malformed or empty feed row erase stored data.
	usableParams := make(map[string]json.RawMessage, len(paramsData))
	for model, data := range paramsData {
		var caps schemas.ModelCapabilities
		if json.Unmarshal(data, &caps) == nil && !IsEmptyModelCapabilities(&caps) {
			usableParams[model] = data
		}
	}
	if len(usableParams) == 0 {
		if mode == ManualSync {
			return false, fmt.Errorf("model parameters datasheet contains no usable records")
		}
		if s.logger != nil {
			s.logger.Warn("model-parameters-sync: no usable records in URL feed, keeping existing model parameters and capabilities")
		}
		return false, nil
	}

	s.modelParamsSyncMu.Lock()
	defer s.modelParamsSyncMu.Unlock()
	synced := len(usableParams)
	if s.configStore != nil {
		rows, err := s.configStore.GetModelParameters(ctx)
		if err != nil {
			return false, fmt.Errorf("failed to load model parameters before sync: %w", err)
		}
		merged := make(map[string]json.RawMessage, len(rows)+len(usableParams))
		for _, row := range rows {
			merged[row.Model] = json.RawMessage(row.Data)
		}
		records := make([]configstoreTables.TableModelParameters, 0, len(usableParams))
		for model, data := range usableParams {
			// Capabilities do not include provider metadata. Keep an existing
			// provider row if this replacement would make its runtime lookup fail.
			storedProvider := gjson.GetBytes(merged[model], "provider")
			incomingProvider := gjson.GetBytes(data, "provider")
			if storedProvider.Type == gjson.String && strings.TrimSpace(storedProvider.Str) != "" &&
				(incomingProvider.Type != gjson.String || strings.TrimSpace(incomingProvider.Str) == "") {
				continue
			}
			records = append(records, configstoreTables.TableModelParameters{
				Model: model,
				Data:  string(data),
			})
			merged[model] = data
		}
		if mode == ManualSync && len(records) == 0 {
			return false, fmt.Errorf("no model parameters could be applied without losing provider metadata")
		}
		if err := a.commit(func() error {
			return s.configStore.UpsertModelParametersBatch(ctx, records)
		}); err != nil {
			return false, fmt.Errorf("failed to sync model parameters to database: %w", err)
		}
		synced = len(records)
		if synced > 0 && onCommit != nil {
			onCommit()
		}
		s.applyModelParameters(merged)
	} else if err := a.publishModelParameters(usableParams); err != nil {
		return false, err
	}
	if s.logger != nil {
		s.logger.Info("successfully synced %d model parameters records", synced)
	}
	return synced > 0, nil
}

// LoadModelParamsFromURLIntoMemory fetches model parameters from the URL and
// applies them in-memory only. Used when there's no config store.
func (s *Store) LoadModelParamsFromURLIntoMemory(ctx context.Context) error {
	attempt := s.BeginSync()
	paramsData, err := withRetries(ctx, urlFetchMaxRetries, urlFetchMaxBackoff, func() (map[string]json.RawMessage, error) {
		return s.loadModelParametersFromURL(ctx)
	})
	if err != nil {
		return fmt.Errorf("failed to load model parameters from URL: %w", err)
	}
	s.modelParamsSyncMu.Lock()
	defer s.modelParamsSyncMu.Unlock()
	return attempt.publishModelParameters(paramsData)
}

func (a SyncAttempt) publishModelParameters(data map[string]json.RawMessage) error {
	var applied int
	if err := a.commit(func() error {
		applied = a.store.installModelParameters(data)
		return nil
	}); err != nil {
		return err
	}
	a.store.notifyModelParametersApplied(applied)
	return nil
}

// loadModelParametersFromURL fetches and parses the model parameters
// datasheet at the configured URL.
func (s *Store) loadModelParametersFromURL(ctx context.Context) (map[string]json.RawMessage, error) {
	s.syncCfgMu.RLock()
	rawURL, publicOnly := s.modelParametersURL, s.paramsURLPublicOnly
	s.syncCfgMu.RUnlock()

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("failed to parse model parameters URL")
	}

	var data []byte

	if parsed.Scheme == "file" {
		if publicOnly {
			return nil, fmt.Errorf("model parameters URL: %w", ErrFileURLNeedsConfigFile)
		}
		data, err = os.ReadFile(FilePathFromURL(parsed))
		if err != nil {
			return nil, fmt.Errorf("failed to read model parameters file: %w", err)
		}
	} else {
		if err := CheckFeedURL(rawURL, publicOnly); err != nil {
			return nil, fmt.Errorf("model parameters URL validation failed: %w", err)
		}
		client := FeedHTTPClient(DefaultModelParametersTimeout, publicOnly)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create HTTP request: %w", feedRequestError(parsed.Host, err))
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("failed to download model parameters data: %w", feedRequestError(parsed.Host, err))
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("failed to download model parameters data: HTTP %d", resp.StatusCode)
		}
		data, err = io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to read model parameters response: %w", err)
		}
	}
	var paramsData map[string]json.RawMessage
	if err := json.Unmarshal(data, &paramsData); err != nil {
		return nil, fmt.Errorf("failed to unmarshal model parameters data: %w", err)
	}
	if s.logger != nil {
		s.logger.Debug("successfully downloaded and parsed %d model parameters records", len(paramsData))
	}
	return paramsData, nil
}

// responseTypes holds a model's declared outputs and, when text completion
// is implicit, the pricing key that determines whether it is supported.
type responseTypes struct {
	declared             []string
	completionPricingKey string
}

// A listing only needs one nullable capability. Retain it during the existing
// sheet decode, including nil so a more specific row still masks a family row.
type parameterRow struct {
	provider, normalized string
	reasoning            *bool
}

func parameterLeaf(model string) string {
	return model[strings.LastIndexByte(model, '/')+1:]
}

// applyModelParameters parses the raw model-parameters JSON and updates:
//   - supportedResponseTypes (per-model normalized output types)
//   - supportedParams (per-model accepted request parameter names)
//   - parameterRows and qualifiedParameterKeys (independent of the allowlist)
//   - the provider-utils model capability cache
//
// Models with no useful info contribute nothing — the indexes are wholly
// replaced under mu.Lock so readers see either the pre- or post-sync state,
// never a partial mix. Returns the count of successfully parsed entries so
// bootstrap callers can distinguish "DB had rows but all malformed" from
// "DB had usable rows".
func (s *Store) applyModelParameters(paramsData map[string]json.RawMessage) int {
	applied := s.installModelParameters(paramsData)
	s.notifyModelParametersApplied(applied)
	return applied
}

func (s *Store) installModelParameters(paramsData map[string]json.RawMessage) int {
	if s.configStore == nil {
		// No rows to reload from: keep the upstream sheet so an override change
		// can rebuild the indexes (refreshEntryOverrides).
		s.mu.Lock()
		s.paramsSheet.store(paramsData)
		s.mu.Unlock()
	}
	upstream := paramsData
	paramsData, overrideOnly := s.withParamsEntryOverrides(paramsData)
	newResponseTypes := make(map[string]responseTypes, len(paramsData))
	newParamsIndex := make(map[string][]string, len(paramsData))
	rows := make(map[string]parameterRow, len(paramsData))
	qualified := make(map[string][]string)
	applied := 0

	for model, rawData := range paramsData {
		// One parse per row. ModelCapabilities covers the whole row: the flags
		// providers read on the request path, and the endpoint/parameter surface
		// the derived indexes below are built from.
		var caps schemas.ModelCapabilities
		if err := json.Unmarshal(rawData, &caps); err != nil {
			if s.logger != nil {
				s.logger.Warn("model-parameters-sync: skipping malformed parameters for model %s: %v", model, err)
			}
			continue
		}
		provider := gjson.GetBytes(rawData, "provider")
		usable := !IsEmptyModelCapabilities(&caps)
		// A provider-specific patch can delete the last capability on a row
		// shared by Bedrock and Mantle. Index the upstream row for listings
		// and apply only the requesting provider's patch at lookup time.
		original, exists := upstream[model]
		sourceProvider, reasoning := provider, caps.SupportsReasoning
		sourceUsable := exists && usable
		if exists && overrideOnly != nil && !bytes.Equal(original, rawData) {
			var source schemas.ModelCapabilities
			sourceUsable = json.Unmarshal(original, &source) == nil && !IsEmptyModelCapabilities(&source)
			sourceProvider, reasoning = gjson.GetBytes(original, "provider"), source.SupportsReasoning
		}
		if sourceUsable {
			name := sourceProvider.String()
			rows[model] = parameterRow{provider: name, normalized: normalizeProvider(name), reasoning: reasoning}
		}
		if usable || sourceUsable {
			applied++
			if leaf := parameterLeaf(model); leaf != model {
				qualified[leaf] = append(qualified[leaf], model)
			}
		}

		outputs := make([]string, 0, len(caps.SupportedEndpoints))
		for _, endpoint := range caps.SupportedEndpoints {
			if normalized := normalizeEndpointToOutputType(endpoint); normalized != "" && !slices.Contains(outputs, normalized) {
				outputs = append(outputs, normalized)
			}
		}
		if caps.Mode != nil {
			if normalized := normalizeModeToOutputType(*caps.Mode); normalized != "" && !slices.Contains(outputs, normalized) {
				outputs = append(outputs, normalized)
			}
		}

		// Pricing and parameters can load in either order. Keep the key so
		// the fallback follows the current prices, including a later reload.
		types := responseTypes{declared: outputs}
		if provider.Exists() && !slices.Contains(outputs, string(schemas.TextCompletionRequest)) {
			types.completionPricingKey = makeKeyNormalized(model, normalizeProvider(provider.String()), normalizeRequestType(schemas.TextCompletionRequest))
		}
		if len(outputs) > 0 || types.completionPricingKey != "" {
			newResponseTypes[model] = types
		}

		if supported := extractSupportedParams(&caps); len(supported) > 0 {
			newParamsIndex[model] = supported
		}

	}

	// A feed with nothing usable changes nothing: the derived indexes and the
	// capability cache move together, or neither moves. Swapping the indexes
	// while the guard below keeps the cache would leave the two describing
	// different sheets while capability records still answer from the previous
	// sheet.
	//
	// Every pod reloads from here on the gossip hook.
	if applied == 0 {
		if s.logger != nil {
			s.logger.Warn("model-parameters-sync: no parseable records, keeping existing model parameters and capabilities")
		}
		return applied
	}

	// Prefer plain provider/model over regional and vendor paths. Resolve
	// ties once here so even a large listing never scans or sorts the sheet.
	for _, keys := range qualified {
		slices.SortFunc(keys, func(a, b string) int {
			if n := strings.Count(a, "/") - strings.Count(b, "/"); n != 0 {
				return n
			}
			return strings.Compare(a, b)
		})
	}

	s.mu.Lock()
	fillTable(s.supportedResponseTypes, newResponseTypes)
	fillTable(s.supportedParams, newParamsIndex)
	fillTable(s.paramsOverrideOnly, overrideOnly)
	s.parameterRows.store(rows)
	s.qualifiedParameterKeys.store(qualified)
	s.mu.Unlock()
	return applied
}

func (s *Store) notifyModelParametersApplied(applied int) {
	// Anything cached against the previous sheet — records and "no such model"
	// alike — has to be re-resolved.
	if applied > 0 && s.onModelParametersApplied != nil {
		s.onModelParametersApplied()
	}
}

// SetOnModelParametersApplied registers a callback fired after a model-parameters
// reload lands. The catalog uses it to drop capability records built from the
// previous sheet; keeping it a hook means the sync path does not need to know
// what caches exist above it.
func (s *Store) SetOnModelParametersApplied(fn func()) {
	s.onModelParametersApplied = fn
}

// LoadModelCapabilities resolves a runtime (provider, model) pair to its
// capability record by reading datasheet rows out of the DB. It is the loader
// behind the provider-utils capability cache, and it owns the key translation
// that cache deliberately knows nothing about: the datasheet keys rows by a raw,
// often provider-prefixed name ("azure/gpt-5.1-chat") while callers ask by bare
// model plus provider.
//
// A row only answers for a model when its own provider matches, so an OpenAI
// request for "o1" can never be served the "azure/o1" row.
//
// Returns (nil, nil) when nothing matches — the cache remembers that, so an
// unknown model is looked up once rather than on every capability check. A
// store failure returns an error instead, which keeps the caller from caching
// "no capabilities" for a model whose row exists but was unreachable.
func (s *Store) LoadModelCapabilities(ctx context.Context, provider schemas.ModelProvider, model string) (*schemas.ModelCapabilities, error) {
	if model == "" {
		return nil, nil
	}
	if s.configStore == nil {
		caps, _ := s.patchedCapabilities(nil, string(provider), model)
		return caps, nil
	}
	candidates := s.modelParameterCandidates(model)
	for _, candidate := range candidates {
		row, err := s.configStore.GetModelParametersByModel(ctx, candidate)
		if err != nil {
			if errors.Is(err, configstore.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("load capabilities for %s/%s: %w", provider, candidate, err)
		}
		if row == nil {
			continue
		}
		rowProvider := gjson.Get(row.Data, "provider").String()
		// Exact match first: normalizeProvider folds every row that contains
		// "bedrock" (like "bedrock_mantle") onto "bedrock".
		if rowProvider == "" || (rowProvider != string(provider) && normalizeProvider(rowProvider) != string(provider)) {
			continue
		}
		if caps, ok := s.patchedCapabilities([]byte(row.Data), string(provider), model, candidate); ok {
			return caps, nil
		}
	}
	// A datasheet override can describe a model the params sheet does not list.
	caps, _ := s.patchedCapabilities(nil, string(provider), model)
	return caps, nil
}

// GetModelParametersByModel reads a single model-parameter row from the DB.
// Used by the composer's cache-miss handler — installed via
// providerUtils.SetCacheMissHandler in the composer's Init.
func (s *Store) GetModelParametersByModel(ctx context.Context, model string) (*configstoreTables.TableModelParameters, error) {
	if s.configStore == nil {
		return nil, nil
	}
	return s.configStore.GetModelParametersByModel(ctx, model)
}

// ResolveModelParameters looks up a model-parameter row for model, falling
// back through equivalent identifiers when the exact key has no row. The
// model-parameters datasheet keys models inconsistently — some bare
// ("gpt-5.5"), some provider-qualified ("openrouter/moonshotai/kimi-k2.5") —
// so clients querying with the IDs returned by /v1/models need this
// resolution to land on the stored key. Mirrors GetCapabilityEntry's
// exact → stripped → base-model fallback chain.
func (s *Store) ResolveModelParameters(ctx context.Context, model string) (*configstoreTables.TableModelParameters, error) {
	if s.configStore == nil {
		return nil, nil
	}
	var firstErr error
	for _, candidate := range s.modelParameterCandidates(model) {
		params, err := s.configStore.GetModelParametersByModel(ctx, candidate)
		if err == nil {
			return s.patchParamsRow(params, model), nil
		}
		if !errors.Is(err, configstore.ErrNotFound) {
			return nil, err
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if custom := s.customParamsRow(model); custom != nil {
		return custom, nil
	}
	return nil, firstErr
}

// patchParamsRow applies the datasheet override for the row's own provider,
// if any, returning a copy so the stored row is never mutated.
func (s *Store) patchParamsRow(row *configstoreTables.TableModelParameters, model string) *configstoreTables.TableModelParameters {
	if row == nil {
		return nil
	}
	provider := gjson.Get(row.Data, "provider").String()
	p, ok := s.paramsPatchFor(provider, model, row.Model)
	if !ok && normalizeProvider(provider) != provider {
		p, ok = s.paramsPatchFor(normalizeProvider(provider), model, row.Model)
	}
	if !ok {
		return row
	}
	patched, err := patchParamsBlob([]byte(row.Data), p.provider, p.patches...)
	if err != nil {
		return row
	}
	out := *row
	out.Data = string(patched)
	return &out
}

// customParamsRow synthesizes a parameters row from a datasheet override for
// a model the params sheet does not list.
func (s *Store) customParamsRow(model string) *configstoreTables.TableModelParameters {
	s.entryOverridesMu.RLock()
	var match paramsPatch
	found := false
	for _, p := range s.paramsPatches.load() {
		if p.model == model && (!found || p.provider < match.provider) {
			match, found = p, true
		}
	}
	s.entryOverridesMu.RUnlock()
	if !found {
		return nil
	}
	blob, err := patchParamsBlob(nil, match.provider, match.patches...)
	if err != nil {
		return nil
	}
	return &configstoreTables.TableModelParameters{Model: model, Data: string(blob)}
}

// modelParameterCandidates returns the ordered lookup keys tried by
// ResolveModelParameters: the exact model, each progressively
// provider-stripped form ("openrouter/openai/gpt-5.5" → "openai/gpt-5.5" →
// "gpt-5.5"), the canonical base name, and finally any datasheet keys that
// qualify the bare name with a provider path ("kimi-k2.5" →
// "openrouter/moonshotai/kimi-k2.5"). Suffix matches are sorted so
// resolution is deterministic when multiple qualified keys exist.
func (s *Store) modelParameterCandidates(model string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var candidates []string
	s.visitParameterKeysLocked(model, func(c string) bool {
		if c != "" && !slices.Contains(candidates, c) {
			candidates = append(candidates, c)
		}
		return false
	})
	return candidates
}

// Stop at the first match for in-memory lookups. Database callers collect
// distinct keys before releasing the lock and doing any I/O.
func (s *Store) visitParameterKeysLocked(model string, visit func(string) bool) {
	bare := model
	for {
		if visit(bare) {
			return
		}
		_, stripped := schemas.ParseModelString(bare, "")
		if stripped == bare {
			break
		}
		bare = stripped
	}

	if base := s.baseModelNameUnsafe(model); base != bare && base != "" && visit(base) {
		return
	}
	for _, key := range s.qualifiedParameterKeys.load()[parameterLeaf(bare)] {
		if len(key) > len(bare) && key[len(key)-len(bare)-1] == '/' && strings.HasSuffix(key, bare) && visit(key) {
			return
		}
	}
}

// ModelListReasoning mirrors LoadModelCapabilities' provider and candidate
// precedence without a database read or an entry in the inference cache.
func (s *Store) ModelListReasoning(provider schemas.ModelProvider, model string) (bool, bool) {
	var supported *bool
	var matched string
	s.mu.RLock()
	rows := s.parameterRows.load()
	s.visitParameterKeysLocked(model, func(key string) bool {
		row, ok := rows[key]
		if ok && row.provider != "" && (row.provider == string(provider) || row.normalized == string(provider)) {
			supported, matched = row.reasoning, key
			return true
		}
		return false
	})
	s.mu.RUnlock()
	// A provider-specific override can also target an alias or a model
	// whose bare row belongs to a different provider.
	if p, ok := s.paramsPatchFor(string(provider), model, matched); ok {
		for i := len(p.patches) - 1; i >= 0; i-- {
			if raw, present := p.patches[i]["supports_reasoning"]; present {
				value, set := raw.(bool)
				return value, set
			}
		}
	}
	if supported == nil {
		return false, false
	}
	return *supported, true
}
