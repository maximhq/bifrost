package warp

import (
	"context"
	"errors"
	"github.com/bytedance/sonic"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

type recordingStore struct {
	row      *tables.TableWarpConfig
	upserted []tables.TableWarpConfig
}

func (s *recordingStore) GetWarpConfig(context.Context) (*tables.TableWarpConfig, error) {
	return s.row, nil
}

func (s *recordingStore) UpsertWarpConfig(_ context.Context, config *tables.TableWarpConfig) error {
	s.upserted = append(s.upserted, *config)
	s.row = config
	return nil
}

func newTestService(t testing.TB, store *recordingStore) *Service {
	return serviceForTest(t, nil, WithConfigStore(store), WithVectorStore(newFakeWarpVectorStore()))
}

func validWarpConfigRow() *tables.TableWarpConfig {
	return &tables.TableWarpConfig{
		ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o",
		EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
		EmbeddingDimension: 1536, LogVectorStoreNamespace: schemas.WarpDefaultLogVectorStoreNamespace,
	}
}

func validWarpConfigInput() *ConfigInput {
	return &ConfigInput{
		Enabled: true, Provider: "openai", Model: "gpt-4o",
		EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
		EmbeddingDimension: 1536, LogVectorStoreNamespace: schemas.WarpDefaultLogVectorStoreNamespace,
	}
}

// A key reference round-trips like any other field: there is no secret here, so
// no redaction step and no presence flag.
func TestWarpConfigViewReturnsKeyReference(t *testing.T) {
	row := validWarpConfigRow()
	row.APIKeyID = "key-abc"
	service := newTestService(t, &recordingStore{row: row})
	view, err := service.ConfigView(context.Background())
	require.NoError(t, err)
	require.Equal(t, "key-abc", view.APIKeyID)
	require.True(t, view.Configured)
	require.Equal(t, "gpt-4o", view.Model)
}

// An unconfigured deployment must render its empty settings form, so this is a
// defaults view rather than an error.
func TestWarpConfigViewUnconfiguredReturnsDefaults(t *testing.T) {
	service := newTestService(t, &recordingStore{})
	view, err := service.ConfigView(context.Background())
	require.NoError(t, err)
	require.False(t, view.Configured)
	require.Empty(t, view.APIKeyID)
	require.Equal(t, schemas.WarpDefaultMaxIterations, view.MaxIterations)
	require.True(t, view.VectorStoreConnected)
}

func TestWarpSaveConfigRequiresConnectedVectorStore(t *testing.T) {
	service := serviceForTest(t, nil, WithConfigStore(&recordingStore{}))
	_, err := service.SaveConfig(context.Background(), validWarpConfigInput())
	require.ErrorIs(t, err, ErrNoVectorStore)
}

func TestWarpConfigViewWithoutStoreIsUnavailable(t *testing.T) {
	_, err := serviceForTest(t, nil).ConfigView(context.Background())
	require.ErrorIs(t, err, ErrUnavailable)
}

// The reference is a plain field, so clearing it is just sending an empty
// value - none of the omitted-versus-empty ambiguity a write-only secret forces.
func TestWarpSaveConfigRoundTripsKeyReference(t *testing.T) {
	row := validWarpConfigRow()
	row.APIKeyID = "key-abc"
	store := &recordingStore{row: row}
	input := validWarpConfigInput()
	input.Model = "gpt-4o-mini"
	input.APIKeyID = "key-xyz"
	view, err := newTestService(t, store).SaveConfig(context.Background(), input)
	require.NoError(t, err)
	require.Len(t, store.upserted, 1)
	require.Equal(t, "key-xyz", store.upserted[0].APIKeyID)
	require.Equal(t, "gpt-4o-mini", store.upserted[0].Model)
	require.Equal(t, "key-xyz", view.APIKeyID)
}

// A provider on a trusted network, or one using ambient credentials, needs no
// key at all - so an empty reference must be accepted, not rejected.
func TestWarpSaveConfigAcceptsEmptyKeyReference(t *testing.T) {
	store := &recordingStore{}
	_, err := newTestService(t, store).SaveConfig(context.Background(), validWarpConfigInput())
	require.NoError(t, err)
	require.Len(t, store.upserted, 1)
	require.Empty(t, store.upserted[0].APIKeyID)
}

// A half-filled draft with the toggle off is legitimate: an operator must be
// able to fill the form in over more than one sitting.
func TestWarpSaveConfigAllowsIncompleteDraftWhenDisabled(t *testing.T) {
	store := &recordingStore{}
	_, err := newTestService(t, store).SaveConfig(context.Background(), &ConfigInput{Enabled: false})
	require.NoError(t, err)
	require.Len(t, store.upserted, 1)
}

func TestWarpValidateConfigInputRejectsIncompleteWhenEnabled(t *testing.T) {
	for name, mutate := range map[string]func(*ConfigInput){
		"no provider": func(input *ConfigInput) { input.Provider = "" },
		"no model":    func(input *ConfigInput) { input.Model = "" },
		// Stored unchecked, this reported the deployment as configured and then
		// failed at provider construction on the first question.
		"unknown provider":       func(input *ConfigInput) { input.Provider = "not-a-provider" },
		"no embedding provider":  func(input *ConfigInput) { input.EmbeddingProvider = "" },
		"no embedding model":     func(input *ConfigInput) { input.EmbeddingModel = "" },
		"no embedding dimension": func(input *ConfigInput) { input.EmbeddingDimension = 0 },
	} {
		input := validWarpConfigInput()
		mutate(input)
		store := &recordingStore{}
		_, err := newTestService(t, store).SaveConfig(context.Background(), input)
		require.ErrorIs(t, err, ErrInvalidConfig, name)
		require.Empty(t, store.upserted, name)
	}
}

func TestWarpValidateConfigInputRejectsIterationsAboveCeiling(t *testing.T) {
	input := validWarpConfigInput()
	input.MaxIterations = 50
	err := ValidateConfigInput(input)
	require.ErrorIs(t, err, ErrInvalidConfig)
}

// nil is the unset state and must never be rejected - it is the default every
// deployment already had before Temperature existed. 0 is a real value (fully
// deterministic) and has to be accepted too, not treated as "not set".
func TestWarpValidateConfigInputAcceptsNilAndZeroTemperature(t *testing.T) {
	input := validWarpConfigInput()
	input.Temperature = nil
	require.NoError(t, ValidateConfigInput(input))

	zero := 0.0
	input.Temperature = &zero
	require.NoError(t, ValidateConfigInput(input))
}

func TestWarpValidateConfigInputRejectsOutOfRangeTemperature(t *testing.T) {
	for name, value := range map[string]float64{"negative": -0.1, "above ceiling": 2.1} {
		input := validWarpConfigInput()
		input.Temperature = &value
		err := ValidateConfigInput(input)
		require.ErrorIs(t, err, ErrInvalidConfig, name)
	}
}

func TestWarpValidateConfigInputRejectsUnknownReasoningEffort(t *testing.T) {
	input := validWarpConfigInput()
	input.ReasoningEffort = "extreme"
	err := ValidateConfigInput(input)
	require.ErrorIs(t, err, ErrInvalidConfig)
}

func TestWarpValidateConfigInputAcceptsEveryKnownReasoningEffort(t *testing.T) {
	for _, effort := range schemas.WarpReasoningEfforts {
		input := validWarpConfigInput()
		input.ReasoningEffort = effort
		require.NoError(t, ValidateConfigInput(input), effort)
	}
}

// Temperature is a pointer specifically so 0 round-trips distinctly from
// "never configured" - this proves the whole path (input -> row -> view)
// actually preserves that distinction rather than collapsing it somewhere.
func TestWarpSaveConfigRoundTripsExplicitZeroTemperature(t *testing.T) {
	store := &recordingStore{}
	input := validWarpConfigInput()
	zero := 0.0
	input.Temperature = &zero
	input.ReasoningEffort = "low"

	view, err := newTestService(t, store).SaveConfig(context.Background(), input)
	require.NoError(t, err)
	require.NotNil(t, store.upserted[0].Temperature)
	require.Equal(t, 0.0, *store.upserted[0].Temperature)
	require.Equal(t, "low", store.upserted[0].ReasoningEffort)
	require.NotNil(t, view.Temperature)
	require.Equal(t, 0.0, *view.Temperature)
	require.Equal(t, "low", view.ReasoningEffort)
}

func TestWarpSaveConfigLeavesTemperatureAndReasoningEffortUnsetByDefault(t *testing.T) {
	store := &recordingStore{}
	view, err := newTestService(t, store).SaveConfig(context.Background(), validWarpConfigInput())
	require.NoError(t, err)
	require.Nil(t, store.upserted[0].Temperature)
	require.Empty(t, store.upserted[0].ReasoningEffort)
	require.Nil(t, view.Temperature)
	require.Empty(t, view.ReasoningEffort)
}

// Config is what the chat path calls. It must refuse a disabled or incomplete
// config rather than handing back something half-usable.
func TestWarpConfigRejectsUnusableConfigs(t *testing.T) {
	for name, row := range map[string]*tables.TableWarpConfig{
		"missing":  nil,
		"disabled": {Enabled: false, Provider: "openai", Model: "gpt-4o", EmbeddingProvider: "openai", EmbeddingModel: "embed", EmbeddingDimension: 3},
		"no model": {Enabled: true, Provider: "openai"},
	} {
		_, err := newTestService(t, &recordingStore{row: row}).Config(context.Background())
		require.ErrorIs(t, err, ErrUnavailable, name)
	}
}

// SaveConfig forwards its input straight into ValidateConfigInput, which
// normalizes in place. An in-process caller holding a nil *ConfigInput must get
// ErrInvalidConfig back rather than panicking inside the framework.
func TestWarpValidateConfigInputRejectsNilInput(t *testing.T) {
	require.ErrorIs(t, ValidateConfigInput(nil), ErrInvalidConfig)

	store := &recordingStore{}
	_, err := newTestService(t, store).SaveConfig(context.Background(), nil)
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.Empty(t, store.upserted, "a rejected write must not reach the store")
}

// Warp has no base URL any more: it calls the gateway client in-process, so
// there is no endpoint to configure. The settings view must not offer one, and
// a write from an older dashboard that still sends base_url must neither fail
// nor have it stick.
func TestWarpConfigHasNoBaseURL(t *testing.T) {
	encoded, err := sonic.Marshal(ConfigView{Configured: true, Provider: schemas.OpenAI, Model: "gpt-5.5"})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "base_url")

	var input ConfigInput
	require.NoError(t, sonic.Unmarshal([]byte(`{"enabled":true,"provider":"openai","model":"gpt-5.5","base_url":"https://gw.example.com/openai"}`), &input))
	require.Equal(t, "gpt-5.5", input.Model)
}

func TestWarpValidateConfigInputAcceptsRegisteredCustomProvider(t *testing.T) {
	// Custom providers reach the same registry when Bifrost prepares them at
	// startup, so validating against it must not be a standard-providers-only
	// check.
	const custom = schemas.ModelProvider("warp-test-custom")
	schemas.RegisterKnownProvider(custom)
	defer schemas.UnregisterKnownProvider(custom)
	// Asserted on the provider check alone rather than on NoError: later
	// branches add required embedding fields, and a bare input failing on those
	// would make this read as a passing provider test that never ran one.
	err := ValidateConfigInput(&ConfigInput{Enabled: true, Provider: custom, Model: "some-model"})
	if err != nil {
		require.NotContains(t, err.Error(), "unknown provider")
	}
}

// History retention is Warp's own setting, deliberately not logs_store's. A
// deployment that keeps 7 days of request telemetry has not thereby decided to
// throw away somebody's saved chats after a week, and the reverse - keeping
// logs for a year because chats are worth keeping that long - is the expensive
// half of the same mistake.
func TestWarpConfigViewResolvesHistoryRetentionDefault(t *testing.T) {
	// Unconfigured: the form renders the default rather than a bare zero.
	view, err := newTestService(t, &recordingStore{}).ConfigView(context.Background())
	require.NoError(t, err)
	require.Equal(t, schemas.WarpDefaultHistoryRetentionDays, view.HistoryRetentionDays)

	// Stored zero means "never set", which resolves to the same default: a row
	// written before this setting existed must not read as "expire immediately".
	view, err = newTestService(t, &recordingStore{row: validWarpConfigRow()}).ConfigView(context.Background())
	require.NoError(t, err)
	require.Equal(t, schemas.WarpDefaultHistoryRetentionDays, view.HistoryRetentionDays)
}

func TestWarpSaveConfigRoundTripsHistoryRetention(t *testing.T) {
	store := &recordingStore{row: validWarpConfigRow()}
	input := validWarpConfigInput()
	input.HistoryRetentionDays = 7
	view, err := newTestService(t, store).SaveConfig(context.Background(), input)
	require.NoError(t, err)
	require.Len(t, store.upserted, 1)
	require.Equal(t, 7, store.upserted[0].HistoryRetentionDays)
	require.Equal(t, 7, view.HistoryRetentionDays)
}

// Negative is rejected rather than treated as "keep forever": a setting whose
// sign silently changes its meaning is how an operator ends up with a retention
// policy they did not choose.
func TestWarpValidateConfigInputRejectsNegativeHistoryRetention(t *testing.T) {
	input := validWarpConfigInput()
	input.HistoryRetentionDays = -1
	err := ValidateConfigInput(input)
	require.ErrorIs(t, err, ErrInvalidConfig)
	// Named explicitly: every validation failure wraps ErrInvalidConfig, so
	// asserting the sentinel alone would pass on somebody else's rejection.
	require.ErrorContains(t, err, "history_retention_days")
}

func TestWarpSaveConfigRequiresNewNamespaceForEmbeddingSpace(t *testing.T) {
	store := &recordingStore{row: validWarpConfigRow()}
	input := validWarpConfigInput()
	input.EmbeddingModel = "text-embedding-3-large"
	_, err := newTestService(t, store).SaveConfig(context.Background(), input)
	require.ErrorIs(t, err, ErrInvalidConfig)

	input.LogVectorStoreNamespace = "BifrostWarpLogsV2"
	view, err := newTestService(t, store).SaveConfig(context.Background(), input)
	require.NoError(t, err)
	require.Equal(t, "BifrostWarpLogsV2", view.LogVectorStoreNamespace)
	require.Equal(t, []string{schemas.WarpDefaultLogVectorStoreNamespace}, retiredNamespaces(store.row))
}

// A disabled save is a draft: validation deliberately accepts missing embedding
// fields so a form can be filled in over more than one sitting. Comparing those
// zeros against a complete stored embedding space then reads as "the space
// changed" - which either rejects the save for not renaming a namespace nobody
// touched, or retires the live namespace while writing zeros over the config.
func TestWarpEmbeddingSpaceUnchangedByIncompleteInput(t *testing.T) {
	stored := &tables.TableWarpConfig{
		ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o",
		EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
		EmbeddingDimension: 1536, LogVectorStoreNamespace: "BifrostWarpLogs",
	}

	for name, input := range map[string]*ConfigInput{
		"all embedding fields omitted": {Enabled: false, Provider: "openai", Model: "gpt-4o"},
		"provider only":                {Enabled: false, EmbeddingProvider: "openai"},
		"missing dimension":            {Enabled: false, EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small"},
		"zero dimension":               {Enabled: false, EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small", EmbeddingDimension: 0},
	} {
		require.False(t, embeddingSpaceChanged(stored, input), name)
	}

	// A complete input that genuinely names a different space still counts.
	changed := &ConfigInput{
		Enabled: true, EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-large", EmbeddingDimension: 3072,
	}
	require.True(t, embeddingSpaceChanged(stored, changed))

	// And a complete input naming the same space does not.
	same := &ConfigInput{
		Enabled: true, EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small", EmbeddingDimension: 1536,
	}
	require.False(t, embeddingSpaceChanged(stored, same))
}

// A disabled draft that omits embedding fields must save without retiring the
// namespace the live config is still indexing under.
func TestWarpSaveDraftDoesNotRetireLiveNamespace(t *testing.T) {
	store := &recordingStore{row: &tables.TableWarpConfig{
		ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o",
		EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
		EmbeddingDimension: 1536, LogVectorStoreNamespace: "BifrostWarpLogs",
	}}
	_, err := newTestService(t, store).SaveConfig(context.Background(), &ConfigInput{
		Enabled: false, Provider: "openai", Model: "gpt-4o",
	})
	require.NoError(t, err, "a draft must not be rejected for a namespace it never changed")
	require.Len(t, store.upserted, 1)
	require.Empty(t, retiredNamespaces(&store.upserted[0]),
		"the live namespace must not be retired by a draft that named no embedding space")
}

// A disabled draft must not wipe the embedding settings it never mentioned.
//
// UpsertWarpConfig writes the whole row with UpdateAll, so copying an omitted
// field through as its zero value is a delete. Validation deliberately accepts
// an incomplete draft when enabled is false - that is the point of a draft - so
// the two together silently cleared the stored embedding space, and the next
// attempt to enable Warp failed validation for fields the operator had already
// supplied and never touched.
func TestWarpSaveDraftPreservesStoredEmbeddingSettings(t *testing.T) {
	store := &recordingStore{row: &tables.TableWarpConfig{
		ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o",
		EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
		EmbeddingAPIKeyID: "key-embed", EmbeddingDimension: 1536,
		LogVectorStoreNamespace: "BifrostWarpLogs",
		SemanticSearchThreshold: 0.8, SemanticSearchLimit: 10,
	}}

	_, err := newTestService(t, store).SaveConfig(context.Background(), &ConfigInput{
		Enabled: false, Provider: "openai", Model: "gpt-4o",
	})
	require.NoError(t, err)
	require.Len(t, store.upserted, 1)

	saved := store.upserted[0]
	require.Equal(t, "openai", saved.EmbeddingProvider, "the embedding provider must survive a draft that never named one")
	require.Equal(t, "text-embedding-3-small", saved.EmbeddingModel)
	require.Equal(t, "key-embed", saved.EmbeddingAPIKeyID)
	require.Equal(t, 1536, saved.EmbeddingDimension)
	require.Equal(t, "BifrostWarpLogs", saved.LogVectorStoreNamespace)
	require.False(t, saved.Enabled, "the one field the draft did set must still be written")
}

// Clearing has to stay possible: a complete input that names a different space
// replaces the stored one rather than merging into it.
func TestWarpSaveConfigStillReplacesANamedEmbeddingSpace(t *testing.T) {
	store := &recordingStore{row: validWarpConfigRow()}
	input := validWarpConfigInput()
	input.EmbeddingModel = "text-embedding-3-large"
	input.EmbeddingDimension = 3072
	input.LogVectorStoreNamespace = "BifrostWarpLogsV2"

	_, err := newTestService(t, store).SaveConfig(context.Background(), input)
	require.NoError(t, err)
	require.Equal(t, "text-embedding-3-large", store.upserted[0].EmbeddingModel)
	require.Equal(t, 3072, store.upserted[0].EmbeddingDimension)
}

// The namespace is created in the vector store before the save is validated, so
// a save that is about to be rejected had already provisioned one - leaving a
// namespace behind with no configuration naming it. It also meant the caller
// saw whatever Qdrant or Redis said about a dimension mismatch instead of the
// ErrInvalidConfig the request actually earned.
func TestWarpSaveConfigValidatesBeforeProvisioning(t *testing.T) {
	vectors := newFakeWarpVectorStore()
	store := &recordingStore{row: &tables.TableWarpConfig{
		ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o",
		EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
		EmbeddingDimension: 1536, LogVectorStoreNamespace: "BifrostWarpLogs",
	}}
	service := serviceForTest(t, nil, WithConfigStore(store), WithVectorStore(vectors))

	// Changes the embedding space without renaming the namespace: rejected.
	_, err := service.SaveConfig(context.Background(), &ConfigInput{
		Enabled: true, Provider: "openai", Model: "gpt-4o",
		EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-large", EmbeddingDimension: 3072,
		LogVectorStoreNamespace: "BifrostWarpLogs",
	})
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.Empty(t, vectors.namespace, "no namespace may be provisioned for a save that is rejected")
	require.Empty(t, store.upserted)
}

// A stored custom namespace must survive a save that never mentions it.
//
// ValidateConfigInput replaces an omitted namespace with the default before the
// stored row is even loaded, so a merge afterwards cannot tell "not supplied"
// from "explicitly the default". A deployment on a custom namespace was
// therefore moved back to the default by any save that did not restate it - and
// because the namespace is part of the embedding space, that silently orphaned
// every vector already indexed under it.
func TestWarpSaveConfigKeepsStoredCustomEmbeddingSettings(t *testing.T) {
	store := &recordingStore{row: &tables.TableWarpConfig{
		ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o",
		EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
		EmbeddingDimension: 1536, LogVectorStoreNamespace: "CustomWarpLogs",
		SemanticSearchThreshold: 0.6, SemanticSearchLimit: 20, TopicDiscoveryMinRequests: 40,
	}}

	_, err := newTestService(t, store).SaveConfig(context.Background(), inputFromJSON(t, `{
		"enabled": true, "provider": "openai", "model": "gpt-4o-mini"
	}`))
	require.NoError(t, err)
	require.Len(t, store.upserted, 1)

	saved := store.upserted[0]
	require.Equal(t, "CustomWarpLogs", saved.LogVectorStoreNamespace, "a custom namespace must not be reset to the default")
	require.InDelta(t, 0.6, saved.SemanticSearchThreshold, 1e-9)
	require.Equal(t, 20, saved.SemanticSearchLimit)
	require.Equal(t, 40, saved.TopicDiscoveryMinRequests)
	require.Equal(t, "gpt-4o-mini", saved.Model, "the field that was supplied still changes")
}

// A partial embedding change must still count as a change.
//
// embeddingSpaceChanged ran on the incomplete input and returned false, then the
// merge combined the new model with the stored provider and dimension - so a
// different embedding space was persisted without the namespace rule applying
// and without the old namespace being retired. Detection has to run on the
// effective configuration, after the stored values are folded in.
func TestWarpSaveConfigDetectsPartialEmbeddingSpaceChange(t *testing.T) {
	row := func() *tables.TableWarpConfig {
		return &tables.TableWarpConfig{
			ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o",
			EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
			EmbeddingDimension: 1536, LogVectorStoreNamespace: "BifrostWarpLogs",
		}
	}

	refused := &recordingStore{row: row()}
	_, err := newTestService(t, refused).SaveConfig(context.Background(), inputFromJSON(t, `{
		"enabled": false, "embedding_model": "text-embedding-3-large"
	}`))
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.ErrorContains(t, err, "log_vector_store_namespace")
	require.Empty(t, refused.upserted, "a rejected save must not reach the store")

	accepted := &recordingStore{row: row()}
	_, err = newTestService(t, accepted).SaveConfig(context.Background(), inputFromJSON(t, `{
		"enabled": false, "embedding_model": "text-embedding-3-large",
		"log_vector_store_namespace": "BifrostWarpLogsV2"
	}`))
	require.NoError(t, err)
	require.Len(t, accepted.upserted, 1)
	require.Equal(t, []string{"BifrostWarpLogs"}, retiredNamespaces(&accepted.upserted[0]))
}

// An explicitly empty key reference must clear, not restore.
func TestWarpSaveConfigDistinguishesOmittedFromExplicitlyEmpty(t *testing.T) {
	row := func() *tables.TableWarpConfig {
		return &tables.TableWarpConfig{
			ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o",
			EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
			EmbeddingAPIKeyID: "key-embed", EmbeddingDimension: 1536,
			LogVectorStoreNamespace: "BifrostWarpLogs",
		}
	}

	omitted := &recordingStore{row: row()}
	_, err := newTestService(t, omitted).SaveConfig(context.Background(), inputFromJSON(t, `{"enabled": false}`))
	require.NoError(t, err)
	require.Equal(t, "key-embed", omitted.upserted[0].EmbeddingAPIKeyID, "an omitted field keeps the stored value")

	cleared := &recordingStore{row: row()}
	_, err = newTestService(t, cleared).SaveConfig(context.Background(), inputFromJSON(t, `{
		"enabled": false, "embedding_api_key_id": ""
	}`))
	require.NoError(t, err)
	require.Empty(t, cleared.upserted[0].EmbeddingAPIKeyID, "an explicit empty value clears the reference")
}

// inputFromJSON decodes a write the way the HTTP handler does, so field
// presence is recorded. A ConfigInput literal cannot express "absent".
func inputFromJSON(t *testing.T, body string) *ConfigInput {
	t.Helper()
	var input ConfigInput
	require.NoError(t, sonic.Unmarshal([]byte(body), &input))
	return &input
}

// A blank stored namespace means the default, not "no namespace". Comparing the
// raw values read "" and BifrostWarpLogs as two different places, so the model
// could change without a rename and new vectors of one shape landed in the same
// namespace as incompatible old ones.
func TestWarpSaveConfigResolvesNamespaceBeforeComparing(t *testing.T) {
	stored := validWarpConfigRow()
	stored.LogVectorStoreNamespace = ""
	input := validWarpConfigInput()
	// A different embedding model, and the namespace spelled as the default the
	// blank stored value already resolves to.
	input.EmbeddingModel = "text-embedding-3-large"
	input.LogVectorStoreNamespace = schemas.WarpDefaultLogVectorStoreNamespace

	store := &recordingStore{row: stored}
	_, err := newTestService(t, store).SaveConfig(context.Background(), input)
	require.ErrorIs(t, err, ErrInvalidConfig, "the namespace did not actually change")
	require.Empty(t, store.upserted)

	// A genuinely new namespace is accepted, and the retired list records what
	// was in use - the default, not the empty string, which names nothing.
	input.LogVectorStoreNamespace = "BifrostWarpLogsV2"
	store = &recordingStore{row: stored}
	_, err = newTestService(t, store).SaveConfig(context.Background(), input)
	require.NoError(t, err)
	require.Len(t, store.upserted, 1)
	require.NotNil(t, store.upserted[0].RetiredLogVectorStoreNamespaces)
	require.Contains(t, *store.upserted[0].RetiredLogVectorStoreNamespaces, schemas.WarpDefaultLogVectorStoreNamespace)
}

// failingStore persists nothing, so a save gets past namespace creation and
// then fails on the write - the window where an orphan is made.
type failingStore struct {
	recordingStore
	err error
}

func (s *failingStore) UpsertWarpConfig(context.Context, *tables.TableWarpConfig) error {
	return s.err
}

// A namespace created by a save that then failed to persist is referenced by no
// stored config, and the next save under a different name never reclaims it.
// One that already existed belongs to whatever configuration is still live.
func TestWarpSaveConfigCompensatesOnlyItsOwnNamespace(t *testing.T) {
	t.Run("removes the namespace it created", func(t *testing.T) {
		vectors := newFakeWarpVectorStore()
		store := &failingStore{err: errors.New("write failed")}
		service := serviceForTest(t, nil, WithConfigStore(store), WithVectorStore(vectors))
		_, err := service.SaveConfig(context.Background(), validWarpConfigInput())
		require.Error(t, err)
		require.Equal(t, []string{validWarpConfigInput().LogVectorStoreNamespace}, vectors.deleted)
	})

	t.Run("leaves a namespace it did not create", func(t *testing.T) {
		input := validWarpConfigInput()
		vectors := newFakeWarpVectorStore()
		vectors.existing = []string{input.LogVectorStoreNamespace}
		store := &failingStore{err: errors.New("write failed")}
		service := serviceForTest(t, nil, WithConfigStore(store), WithVectorStore(vectors))
		_, err := service.SaveConfig(context.Background(), input)
		require.Error(t, err)
		require.Empty(t, vectors.deleted, "a pre-existing namespace may hold vectors a live config still indexes")
	})
}

// A legacy row with no namespace stored still resolves to the default one.
//
// The rejection compared raw strings, so a row holding "" looked different from
// a request naming the default - and an embedding-space change was allowed to
// reuse the namespace it was already indexed under, mixing vectors from two
// configurations in one place. Comparing effective namespaces closes that.
func TestWarpSaveConfigRejectsReusingALegacyDefaultNamespace(t *testing.T) {
	for name, stored := range map[string]string{
		"empty":            "",
		"whitespace only":  "   ",
		"padded default":   "  " + schemas.WarpDefaultLogVectorStoreNamespace + "  ",
		"explicit default": schemas.WarpDefaultLogVectorStoreNamespace,
	} {
		store := &recordingStore{row: &tables.TableWarpConfig{
			ID: tables.WarpConfigRowID, Enabled: true, Provider: "openai", Model: "gpt-4o",
			EmbeddingProvider: "openai", EmbeddingModel: "text-embedding-3-small",
			EmbeddingDimension: 1536, LogVectorStoreNamespace: stored,
		}}
		_, err := newTestService(t, store).SaveConfig(context.Background(), inputFromJSON(t, `{
			"enabled": false, "embedding_model": "text-embedding-3-large",
			"log_vector_store_namespace": "`+schemas.WarpDefaultLogVectorStoreNamespace+`"
		}`))
		require.ErrorIs(t, err, ErrInvalidConfig, "%s: the effective namespace is unchanged, so the space may not move", name)
		require.ErrorContains(t, err, "log_vector_store_namespace", name)
	}
}

// Warp must still answer questions on a deployment with no vector store.
//
// Config is what NewTurn calls on every chat request, so returning
// ErrNoVectorStore there failed the whole feature - the handler maps it to 503
// - rather than just the semantic tool. Semantic search is one of several
// tools: buildToolsFor already adds semantic_search_logs only when a searcher
// exists, so the loop degrades to the other tools by construction.
func TestWarpConfigDoesNotRequireAVectorStoreToAnswer(t *testing.T) {
	service := serviceForTest(t, nil, WithConfigStore(&recordingStore{row: validWarpConfigRow()}))
	require.Nil(t, service.vectorStore, "precondition: no vector store on this deployment")

	config, err := service.Config(context.Background())
	require.NoError(t, err, "chat must not be refused for want of a vector store")
	require.NotNil(t, config)
	require.Equal(t, "gpt-4o", config.Model)
}

// Enabling Warp without a vector store is still refused: that is a save the
// operator can fix, and accepting it would promise semantic search the
// deployment cannot provide.
func TestWarpSaveConfigStillRequiresAVectorStoreToEnable(t *testing.T) {
	service := serviceForTest(t, nil, WithConfigStore(&recordingStore{}))
	_, err := service.SaveConfig(context.Background(), validWarpConfigInput())
	require.ErrorIs(t, err, ErrNoVectorStore)
}

// A one-step budget cannot both research and answer.
//
// The loop reserves its last step for answering, but exempts a budget of 1 so
// Warp is not left unable to look at anything. The result is that a deployment
// configured with 1 spends its only step on a tool call and the run ends as
// ErrMaxIterations - every time, with no answer ever produced. Two is the
// smallest budget that can do both, so 1 is rejected rather than silently
// meaning "never answers".
func TestWarpMaxIterationsRejectsAOneStepBudget(t *testing.T) {
	input := validWarpConfigInput()
	input.MaxIterations = 1
	err := ValidateConfigInput(input)
	require.ErrorIs(t, err, ErrInvalidConfig)
	require.ErrorContains(t, err, "max_iterations")

	// Zero still means "use the default", and two upwards is fine.
	for _, value := range []int{0, 2, 8, schemas.WarpMaxIterationsCeiling} {
		accepted := validWarpConfigInput()
		accepted.MaxIterations = value
		require.NoError(t, ValidateConfigInput(accepted), "max_iterations %d must be accepted", value)
	}
}

// A row written before that rule must not keep the broken budget.
func TestWarpEffectiveMaxIterationsLiftsAStoredOne(t *testing.T) {
	require.Equal(t, 2, (&schemas.WarpConfig{MaxIterations: 1}).EffectiveMaxIterations(),
		"a stored 1 would otherwise answer nothing at all")
	require.Equal(t, schemas.WarpDefaultMaxIterations, (&schemas.WarpConfig{}).EffectiveMaxIterations())
	require.Equal(t, 5, (&schemas.WarpConfig{MaxIterations: 5}).EffectiveMaxIterations())
}

// The models an operator exposes beside the default round-trip through a save
// and come back on the view, normalized, in the order they were given.
func TestWarpSaveConfigRoundTripsAdditionalModels(t *testing.T) {
	store := &recordingStore{}
	input := validWarpConfigInput()
	input.AdditionalModels = []schemas.WarpModel{
		{Provider: " anthropic ", Model: " claude-sonnet-5 ", APIKeyID: " key-anthropic "},
		{Provider: "openai", Model: "gpt-4o-mini"},
	}
	want := []schemas.WarpModel{
		{Provider: schemas.Anthropic, Model: "claude-sonnet-5", APIKeyID: "key-anthropic"},
		{Provider: schemas.OpenAI, Model: "gpt-4o-mini"},
	}
	service := newTestService(t, store)
	view, err := service.SaveConfig(context.Background(), input)
	require.NoError(t, err)
	require.Equal(t, want, view.AdditionalModels)
	require.Equal(t, "gpt-4o", view.Model, "the default is still the top-level pair")

	// Read back from what was stored, not from the input the save was handed.
	require.Len(t, store.upserted, 1)
	require.NotNil(t, store.upserted[0].AdditionalModels)
	view, err = service.ConfigView(context.Background())
	require.NoError(t, err)
	require.Equal(t, want, view.AdditionalModels)
	config, err := service.Config(context.Background())
	require.NoError(t, err)
	require.Equal(t, want, config.AdditionalModels)
}

// The list is replaced whole on every write, the same as the default model it
// sits beside: a save that leaves it out clears it, and the column goes back
// to NULL rather than holding an empty array.
func TestWarpSaveConfigClearsOmittedAdditionalModels(t *testing.T) {
	row := validWarpConfigRow()
	stored := `[{"provider":"anthropic","model":"claude-sonnet-5"}]`
	row.AdditionalModels = &stored
	store := &recordingStore{row: row}
	view, err := newTestService(t, store).SaveConfig(context.Background(), validWarpConfigInput())
	require.NoError(t, err)
	require.Empty(t, view.AdditionalModels)
	require.Len(t, store.upserted, 1)
	require.Nil(t, store.upserted[0].AdditionalModels)
}

func TestWarpValidateConfigInputRejectsBadAdditionalModels(t *testing.T) {
	tooMany := make([]schemas.WarpModel, schemas.WarpMaxAdditionalModels+1)
	for i := range tooMany {
		tooMany[i] = schemas.WarpModel{Provider: schemas.OpenAI, Model: "gpt-" + string(rune('a'+i))}
	}
	for name, test := range map[string]struct {
		models []schemas.WarpModel
		want   string
	}{
		"no provider":      {[]schemas.WarpModel{{Model: "gpt-4o-mini"}}, "additional_models[0]: provider is required"},
		"unknown provider": {[]schemas.WarpModel{{Provider: "not-a-provider", Model: "x"}}, "additional_models[0]: unknown provider"},
		"no model":         {[]schemas.WarpModel{{Provider: schemas.OpenAI, Model: "  "}}, "additional_models[0]: model is required"},
		// The pair is how a chat request names its model, so a repeat is ambiguous.
		"repeats the default": {[]schemas.WarpModel{{Provider: schemas.OpenAI, Model: "gpt-4o", APIKeyID: "other-key"}}, "additional_models[0]: openai/gpt-4o is already listed"},
		"repeats an entry": {[]schemas.WarpModel{
			{Provider: schemas.Anthropic, Model: "claude-sonnet-5"},
			{Provider: schemas.Anthropic, Model: " claude-sonnet-5 "},
		}, "additional_models[1]: anthropic/claude-sonnet-5 is already listed"},
		"too many": {tooMany, "additional_models must not list more than"},
	} {
		t.Run(name, func(t *testing.T) {
			input := validWarpConfigInput()
			input.AdditionalModels = test.models
			store := &recordingStore{}
			_, err := newTestService(t, store).SaveConfig(context.Background(), input)
			require.ErrorIs(t, err, ErrInvalidConfig)
			require.ErrorContains(t, err, test.want)
			require.Empty(t, store.upserted)
		})
	}
}

// A disabled draft may leave the default blank, but a list entry is never a
// draft: stored half-filled it would be a switcher row that fails when picked.
func TestWarpValidateConfigInputChecksAdditionalModelsOnADisabledDraft(t *testing.T) {
	err := ValidateConfigInput(&ConfigInput{AdditionalModels: []schemas.WarpModel{{Provider: schemas.OpenAI}}})
	require.ErrorIs(t, err, ErrInvalidConfig)

	// Complete entries are fine on a draft, and the same model under two
	// providers is two different choices.
	require.NoError(t, ValidateConfigInput(&ConfigInput{AdditionalModels: []schemas.WarpModel{
		{Provider: schemas.OpenAI, Model: "gpt-4o"},
		{Provider: schemas.Azure, Model: "gpt-4o"},
	}}))
}

// A column that does not parse must cost the extra choices, not the feature.
func TestWarpConfigIgnoresUnreadableAdditionalModels(t *testing.T) {
	row := validWarpConfigRow()
	damaged := `{not json`
	row.AdditionalModels = &damaged
	config, err := newTestService(t, &recordingStore{row: row}).Config(context.Background())
	require.NoError(t, err)
	require.Empty(t, config.AdditionalModels)
	require.Equal(t, "gpt-4o", config.Model)
}

// How many requests that matched no topic start a discovery is the operator's
// choice: a quiet deployment may want new topics from a few dozen, a busy one
// only from thousands. Omitted means the default; the bounds keep it where a
// discovery can still find a topic and the pool can still reach it.
func TestWarpTopicDiscoveryMinRequestsIsConfigurable(t *testing.T) {
	input := validWarpConfigInput()
	require.NoError(t, ValidateConfigInput(input))
	require.Equal(t, schemas.WarpDefaultTopicDiscoveryMinRequests, input.TopicDiscoveryMinRequests, "omitted is the default")
	for _, bad := range []int{-1, schemas.WarpMinTopicDiscoveryMinRequests - 1, schemas.WarpMaxTopicDiscoveryMinRequests + 1} {
		input := validWarpConfigInput()
		input.TopicDiscoveryMinRequests = bad
		require.ErrorIs(t, ValidateConfigInput(input), ErrInvalidConfig, "%d", bad)
	}

	store := &recordingStore{}
	service := newTestService(t, store)
	view, err := service.SaveConfig(context.Background(), inputFromJSON(t, `{
		"enabled": true, "provider": "openai", "model": "gpt-4o",
		"embedding_provider": "openai", "embedding_model": "text-embedding-3-small", "embedding_dimension": 1536,
		"topic_discovery_min_requests": 40
	}`))
	require.NoError(t, err)
	require.Equal(t, 40, view.TopicDiscoveryMinRequests)
	require.Equal(t, 40, store.upserted[0].TopicDiscoveryMinRequests)
	require.Equal(t, 40, configFromRow(store.row).EffectiveTopicDiscoveryMinRequests())

	unset, err := newTestService(t, &recordingStore{}).ConfigView(context.Background())
	require.NoError(t, err)
	require.Equal(t, schemas.WarpDefaultTopicDiscoveryMinRequests, unset.TopicDiscoveryMinRequests)
}

// Warp offers reads only until its settings allow kinds of change. A write is
// normalized (case, duplicates, order), an unknown kind - reads among them,
// which are always on - is refused, an omitted field keeps what is stored, and
// [] goes back to reads only.
func TestWarpManagementWritesAreConfigurable(t *testing.T) {
	base := `"enabled": true, "provider": "openai", "model": "gpt-4o",
		"embedding_provider": "openai", "embedding_model": "text-embedding-3-small", "embedding_dimension": 1536`
	store := &recordingStore{}
	service := newTestService(t, store)

	view, err := service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`}`))
	require.NoError(t, err)
	require.Equal(t, []string{}, view.ManagementWrites, "reads only by default, shown as an empty list")
	require.Nil(t, store.row.ManagementWrites)

	view, err = service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`, "management_writes": [" DELETE", "create", "create"]}`))
	require.NoError(t, err)
	require.Equal(t, []string{schemas.WarpManagementCreate, schemas.WarpManagementDelete}, view.ManagementWrites)
	require.Equal(t, []string{schemas.WarpManagementCreate, schemas.WarpManagementDelete}, configFromRow(store.row).ManagementWrites)

	view, err = service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`}`))
	require.NoError(t, err)
	require.Equal(t, []string{schemas.WarpManagementCreate, schemas.WarpManagementDelete}, view.ManagementWrites, "omitted keeps what is stored")

	view, err = service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`, "management_writes": []}`))
	require.NoError(t, err)
	require.Equal(t, []string{}, view.ManagementWrites, "[] is reads only again")
	require.Nil(t, store.row.ManagementWrites)

	for _, bad := range []string{`["read"]`, `["patch"]`, `["create", "everything"]`} {
		_, err := service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`, "management_writes": `+bad+`}`))
		require.ErrorIs(t, err, ErrInvalidConfig, bad)
	}
}

// BF-2990: Warp's own virtual key, presented on its model calls when the person
// asking has no user identity of their own. It is a reference to a key row, not
// the secret, so it round-trips in the clear. An omitted field keeps what is
// stored, so an API client that predates it cannot clear it on save, and ""
// clears it. A key that does not exist or is switched off is refused when the
// setting changes, rather than surfacing as a refused chat later.
func TestWarpVirtualKeyIsConfigurable(t *testing.T) {
	base := `"enabled": true, "provider": "openai", "model": "gpt-4o",
		"embedding_provider": "openai", "embedding_model": "text-embedding-3-small", "embedding_dimension": 1536`
	inactive := false
	governance := &fakeGovernanceReader{byID: map[string]*tables.TableVirtualKey{
		"vk-warp": {ID: "vk-warp", Name: "warp"},
		"vk-off":  {ID: "vk-off", Name: "off", IsActive: &inactive},
	}}
	store := &recordingStore{}
	service := serviceForTest(t, nil, WithConfigStore(store), WithVectorStore(newFakeWarpVectorStore()), WithGovernanceReader(governance))
	service := NewService(nil, WithConfigStore(store), WithVectorStore(newFakeWarpVectorStore()), WithGovernanceReader(governance))

	view, err := service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`}`))
	require.NoError(t, err)
	require.Empty(t, view.VirtualKeyID, "unset by default")

	view, err = service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`, "virtual_key_id": " vk-warp "}`))
	require.NoError(t, err)
	require.Equal(t, "vk-warp", view.VirtualKeyID)
	require.Equal(t, "vk-warp", store.row.VirtualKeyID)
	require.Equal(t, "vk-warp", configFromRow(store.row).VirtualKeyID)

	view, err = service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`}`))
	require.NoError(t, err)
	require.Equal(t, "vk-warp", view.VirtualKeyID, "omitted keeps what is stored")

	// Not looked up again while unchanged: a key switched off after it was
	// chosen must not block saving an unrelated setting.
	governance.byID["vk-warp"].IsActive = &inactive
	_, err = service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`, "virtual_key_id": "vk-warp", "max_iterations": 6}`))
	require.NoError(t, err)

	view, err = service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`, "virtual_key_id": ""}`))
	require.NoError(t, err)
	require.Empty(t, view.VirtualKeyID, `"" clears it`)
	require.Empty(t, store.row.VirtualKeyID)

	for name, id := range map[string]string{"unknown": "vk-nobody", "inactive": "vk-off"} {
		_, err := service.SaveConfig(context.Background(), inputFromJSON(t, `{`+base+`, "virtual_key_id": "`+id+`"}`))
		require.ErrorIs(t, err, ErrInvalidConfig, name)
	}
}
