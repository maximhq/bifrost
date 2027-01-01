package configstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/migrator"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// setupRDBTestStore creates an in-memory SQLite database and returns an RDBConfigStore for testing
func setupRDBTestStore(t *testing.T) *RDBConfigStore {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err, "Failed to create test database")

	// Run migrations for all tables
	err = db.AutoMigrate(
		&tables.TableProvider{},
		&tables.TableKey{},
		&tables.TableBudget{},
		&tables.TableRateLimit{},
		&tables.TableModelConfig{},
		&tables.TableRoutingRule{},
		&tables.TableRoutingTarget{},
		&tables.TablePricingOverride{},
		&tables.TableDatasheetOverride{},
		&tables.TableVirtualKey{},
		&tables.TableVirtualKeyProviderConfig{},
		&tables.TableVirtualKeyProviderConfigKey{},
		&tables.TableModelConfig{},
		&tables.TableEntityType{},
		&tables.TableEntity{},
		&tables.TableEntityLink{},
		&tables.TableClientConfig{},
		&tables.TableGovernanceConfig{},
		&tables.TableModelRouter{},
		&tables.TableModelRouterTarget{},
		&tables.TablePlugin{},
		&tables.TableMCPClient{},
		&tables.TableMCPLibrary{},
		&tables.TableVirtualKeyMCPConfig{},
		&tables.TableFolder{},
		&tables.TablePrompt{},
		&tables.TablePromptVersion{},
		&tables.TablePromptVersionMessage{},
		&tables.TablePromptSession{},
		&tables.TablePromptSessionMessage{},
		&tables.TableOauthUserSession{},
		&tables.TableOauthUserToken{},
		&tables.TableOauthToken{},
		&tables.TableMCPOauthToken{},
		&tables.TableMCPOauthFlow{},
		&tables.TableMCPPerUserHeaderCredential{},
		&tables.TableMCPPerUserHeaderFlow{},
		&tables.TableMCPPerUserDiscovery{},
		&tables.TableOAuth2RefreshToken{},
		&tables.TableWebhookEndpoint{},
		&tables.TableWebhookJob{},
	)
	require.NoError(t, err, "Failed to migrate test database")
	require.NoError(t, migrationAddAgentGatewayTables(context.Background(), db, testMigrationLogger), "Failed to migrate Agent Gateway tables")
	require.NoError(t, migrationAddRelaysTables(context.Background(), db, testMigrationLogger), "Failed to migrate relay tables")
	require.NoError(t, migrationAddRelayRoutesTable(context.Background(), db, testMigrationLogger), "Failed to migrate relay route table")
	require.NoError(t, migrationAddRelayGrantRoutesColumn(context.Background(), db, testMigrationLogger), "Failed to migrate relay grant routes")

	// Virtual MCP tables (separate call: the in-batch AutoMigrate above does not create
	// enterprise_mcp_tool_groups reliably). MCP client create now cross-checks slugs against them.
	require.NoError(t, db.AutoMigrate(&tables.TableVirtualMCP{}, &tables.TableVirtualKeyVirtualMCP{}), "Failed to migrate virtual MCP tables")

	// Setup join table
	err = db.SetupJoinTable(&tables.TableVirtualKeyProviderConfig{}, "Keys", &tables.TableVirtualKeyProviderConfigKey{})
	require.NoError(t, err, "Failed to setup join table")

	s := &RDBConfigStore{logger: nil}
	s.db.Store(db)
	s.migrateOnFreshFn = func(ctx context.Context, fn func(context.Context, *gorm.DB) error) error {
		return fn(ctx, s.DB())
	}
	s.refreshPoolFn = func(ctx context.Context) error { return nil }
	return s
}

func testComplexityAnalyzerConfig() *ComplexityAnalyzerConfig {
	return &ComplexityAnalyzerConfig{
		Keywords: ComplexityEditableKeywordConfig{
			SimpleKeywords:  []string{"hello"},
			MediumKeywords:  []string{" Function ", "api", "API", "latency"},
			ComplexKeywords: []string{"tradeoffs"},
		},
	}
}

// DefaultComplexityComplexReasoningBoundary is the third boundary the
// pre-semantic analyzer required, which the analyzer row written for it carries.
const DefaultComplexityComplexReasoningBoundary = 0.60

// legacyComplexReasoningBoundary returns a third boundary that satisfies the
// pre-semantic validation rule 0 < simple_medium < medium_complex <
// complex_reasoning < 1.
//
// The released default is used whenever it fits, so a rolled-back Bifrost
// behaves as it would on a fresh install. It does not fit when an operator has
// raised medium_complex above it, and a persisted value that fails the old
// validator is exactly the breakage this exists to prevent, so the midpoint of
// the remaining range is used instead.
func legacyComplexReasoningBoundary(mediumComplex float64) float64 {
	if DefaultComplexityComplexReasoningBoundary > mediumComplex &&
		DefaultComplexityComplexReasoningBoundary < 1 {
		return DefaultComplexityComplexReasoningBoundary
	}
	return mediumComplex + (1-mediumComplex)/2
}

// complexityAnalyzerConfigPersistedRecord is the shape written to the
// ConfigComplexityAnalyzerConfigKey row: exactly what a Bifrost predating the
// semantic router expects, and nothing else. Everything in it is either a value
// that version reads or a value it requires in order to validate.
type complexityAnalyzerConfigPersistedRecord struct {
	TierBoundaries persistedComplexityTierBoundaries     `json:"tier_boundaries"`
	Keywords       legacyComplexityEditableKeywordConfig `json:"keywords"`
}

// persistedComplexityTierBoundaries adds the third boundary the pre-semantic
// validator requires. Nothing in this version reads ComplexReasoning.
type persistedComplexityTierBoundaries struct {
	SimpleMedium     float64 `json:"simple_medium"`
	MediumComplex    float64 `json:"medium_complex"`
	ComplexReasoning float64 `json:"complex_reasoning"`
}

// encodeComplexityAnalyzerConfig writes the analyzer row in the pre-semantic
// shape, as a release that saved Complexity Router settings left it: the default
// tier boundaries, and keyword lists that are always the frozen released
// defaults, since an older Bifrost scores lexically against whatever is in them
// -- what an operator edits is exemplars, which belong to the semantic row.
func encodeComplexityAnalyzerConfig(ComplexityAnalyzerConfig) ([]byte, error) {
	boundaries := DefaultComplexityTierBoundaries()
	record := complexityAnalyzerConfigPersistedRecord{
		TierBoundaries: persistedComplexityTierBoundaries{
			SimpleMedium:     boundaries.SimpleMedium,
			MediumComplex:    boundaries.MediumComplex,
			ComplexReasoning: legacyComplexReasoningBoundary(boundaries.MediumComplex),
		},
		Keywords: legacyComplexityEditableKeywordConfig{
			CodeKeywords:      legacyCodeKeywords,
			ReasoningKeywords: legacyReasoningKeywords,
			TechnicalKeywords: legacyTechnicalKeywords,
			SimpleKeywords:    legacySimpleKeywords,
		},
	}
	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal complexity analyzer config: %w", err)
	}
	return data, nil
}

// encodeComplexitySemanticConfigRow writes the semantic row.
func encodeComplexitySemanticConfigRow(config ComplexityAnalyzerConfig) ([]byte, error) {
	decision, minConfidence := config.Decision, 0.0
	if decision != nil {
		stripped := *decision
		minConfidence, stripped.MinConfidence = stripped.MinConfidence, 0
		decision = &stripped
	}
	record := complexitySemanticConfigRecord{
		Keywords:              config.Keywords,
		Classifier:            config.Classifier,
		Semantic:              config.Semantic,
		Decision:              decision,
		DecisionMinConfidence: minConfidence,
		LLM:                   config.LLM,
		Session:               config.Session,
		Suggestions:           config.Suggestions,
		ConfigHashes: complexitySemanticRowHashes{
			SimpleKeywords:      config.ConfigHashes.SimpleKeywords,
			MediumKeywords:      config.ConfigHashes.MediumKeywords,
			ComplexKeywords:     config.ConfigHashes.ComplexKeywords,
			SemanticSettings:    config.ConfigHashes.SemanticSettings,
			ClassifierSettings:  config.ConfigHashes.ClassifierSettings,
			DecisionSettings:    config.ConfigHashes.DecisionSettings,
			LLMSettings:         config.ConfigHashes.LLMSettings,
			SessionSettings:     config.ConfigHashes.SessionSettings,
			SuggestionsSettings: config.ConfigHashes.SuggestionsSettings,
		},
		EmbeddingFingerprint: config.EmbeddingFingerprint,
	}
	data, err := json.Marshal(record)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal complexity semantic config: %w", err)
	}
	return data, nil
}

// storeComplexityAnalyzerConfig writes cfg, normalized, to the analyzer and semantic
// governance_config rows that the stored Complexity Router settings are read from.
func storeComplexityAnalyzerConfig(t *testing.T, db *gorm.DB, cfg *ComplexityAnalyzerConfig) {
	t.Helper()
	normalized := cfg.Normalized()
	require.NoError(t, normalized.Validate())
	analyzerRaw, err := encodeComplexityAnalyzerConfig(normalized)
	require.NoError(t, err)
	semanticRaw, err := encodeComplexitySemanticConfigRow(normalized)
	require.NoError(t, err)
	require.NoError(t, db.Save(&tables.TableGovernanceConfig{Key: tables.ConfigComplexityAnalyzerConfigKey, Value: string(analyzerRaw)}).Error)
	require.NoError(t, db.Save(&tables.TableGovernanceConfig{Key: tables.ConfigComplexitySemanticConfigKey, Value: string(semanticRaw)}).Error)
}

// readStoredComplexityRouterSettings reads the stored Complexity Router settings the way the
// upgrade to model routers reads them, failing the test on a database error.
func readStoredComplexityRouterSettings(t *testing.T, db *gorm.DB) *ComplexityAnalyzerConfig {
	t.Helper()
	settings, err := storedComplexityRouterSettings(db, testMigrationLogger, "test")
	require.NoError(t, err)
	return settings
}

func TestRDBConfigStore_UpsertModelPricesSyncsIsDeprecated(t *testing.T) {
	store := setupRDBTestStore(t)
	require.NoError(t, store.DB().AutoMigrate(&tables.TableModelPricing{}))
	ctx := context.Background()

	require.NoError(t, store.UpsertModelPrices(ctx, &tables.TableModelPricing{
		Model:        "deprecated-model",
		Provider:     "openai",
		Mode:         "chat",
		IsDeprecated: true,
	}))

	prices, err := store.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, prices, 1)
	assert.True(t, prices[0].IsDeprecated)

	require.NoError(t, store.UpsertModelPrices(ctx, &tables.TableModelPricing{
		Model:        "deprecated-model",
		Provider:     "openai",
		Mode:         "chat",
		IsDeprecated: false,
	}))

	prices, err = store.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, prices, 1)
	assert.False(t, prices[0].IsDeprecated)
}

// TestRDBConfigStore_ComplexityAnalyzerConfigRoundTrip pins that settings written to the two
// governance_config rows read back normalized, with their config.json hashes.
func TestRDBConfigStore_ComplexityAnalyzerConfigRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)

	cfg := testComplexityAnalyzerConfig()
	cfg.ConfigHashes = ComplexityAnalyzerConfigHashes{
		SimpleKeywords:  "simple-hash-1",
		MediumKeywords:  "medium-hash-1",
		ComplexKeywords: "complex-hash-1",
	}
	storeComplexityAnalyzerConfig(t, store.DB(), cfg)

	got := readStoredComplexityRouterSettings(t, store.DB())
	require.NotNil(t, got)
	assert.Equal(t, []string{"api", "function", "latency"}, got.Keywords.MediumKeywords)
	assert.Equal(t, cfg.ConfigHashes, got.ConfigHashes)
}

// TestStoredComplexityRouterSettingsSkipsUnreadableRows pins that stored settings this version
// cannot run read as no settings, with a warning and no error, so the upgrade still makes its
// routers (with default phrases) instead of failing the start.
func TestStoredComplexityRouterSettingsSkipsUnreadableRows(t *testing.T) {
	ctx := context.Background()

	t.Run("analyzer row", func(t *testing.T) {
		store := setupRDBTestStore(t)
		require.NoError(t, store.UpdateConfig(ctx, &tables.TableGovernanceConfig{
			Key:   tables.ConfigComplexityAnalyzerConfigKey,
			Value: `{"tier_boundaries":{"simple_medium":0.9,"medium_complex":0.1}}`,
		}))

		logger := newMockLogger()
		got, err := storedComplexityRouterSettings(store.DB(), logger, "test")
		require.NoError(t, err)
		assert.Nil(t, got)
		require.Len(t, logger.warnMessages, 1)
		assert.Contains(t, logger.warnMessages[0], "cannot be read")
	})

	t.Run("semantic row", func(t *testing.T) {
		store := setupRDBTestStore(t)
		storeComplexityAnalyzerConfig(t, store.DB(), testComplexityAnalyzerConfig())
		require.NoError(t, store.UpdateConfig(ctx, &tables.TableGovernanceConfig{
			Key:   tables.ConfigComplexitySemanticConfigKey,
			Value: `{"keywords":`,
		}))

		logger := newMockLogger()
		got, err := storedComplexityRouterSettings(store.DB(), logger, "test")
		require.NoError(t, err)
		assert.Nil(t, got)
		require.Len(t, logger.warnMessages, 1)
		assert.Contains(t, logger.warnMessages[0], "cannot be read")
	})

	t.Run("rows that do not combine into a runnable config", func(t *testing.T) {
		store := setupRDBTestStore(t)
		storeComplexityAnalyzerConfig(t, store.DB(), testComplexityAnalyzerConfig())
		// Each row is well formed on its own; the pair is not, because one
		// phrase claims two tiers. The semantic block has to be present for the
		// phrase rules to apply at all — without a classifier to embed them,
		// the lists are just unused strings.
		require.NoError(t, store.UpdateConfig(ctx, &tables.TableGovernanceConfig{
			Key: tables.ConfigComplexitySemanticConfigKey,
			Value: `{"semantic":{"provider":"openai","embedding_model":"text-embedding-3-small"},` +
				`"keywords":{"simple_keywords":["shared phrase"],` +
				`"medium_keywords":["shared phrase"],"complex_keywords":["complex"]}}`,
		}))

		logger := newMockLogger()
		got, err := storedComplexityRouterSettings(store.DB(), logger, "test")
		require.NoError(t, err)
		assert.Nil(t, got)
		require.Len(t, logger.warnMessages, 1)
		assert.Contains(t, logger.warnMessages[0], "are not valid")
	})

	t.Run("stored semantic config exceeds phrase limit", func(t *testing.T) {
		store := setupRDBTestStore(t)
		base := testComplexityAnalyzerConfig()
		storeComplexityAnalyzerConfig(t, store.DB(), base)

		oversized := *base
		oversized.Semantic = &ComplexitySemanticConfig{
			Provider:       "openai",
			EmbeddingModel: "text-embedding-3-small",
		}
		oversized.Keywords.SimpleKeywords = make([]string, MaxComplexitySemanticPhrases-1)
		for index := range oversized.Keywords.SimpleKeywords {
			oversized.Keywords.SimpleKeywords[index] = fmt.Sprintf("simple-%d", index)
		}
		oversized.Keywords.MediumKeywords = []string{"medium"}
		oversized.Keywords.ComplexKeywords = []string{"complex"}
		semanticRaw, err := encodeComplexitySemanticConfigRow(oversized)
		require.NoError(t, err)
		require.NoError(t, store.UpdateConfig(ctx, &tables.TableGovernanceConfig{
			Key:   tables.ConfigComplexitySemanticConfigKey,
			Value: string(semanticRaw),
		}))

		logger := newMockLogger()
		got, err := storedComplexityRouterSettings(store.DB(), logger, "test")
		require.NoError(t, err)
		assert.Nil(t, got)
		require.Len(t, logger.warnMessages, 1)
		assert.Contains(t, logger.warnMessages[0], "are not valid")
	})
}

// TestStoredComplexityRouterSettingsMissingReturnsNil pins that a database with no saved
// settings reads as none, without a warning.
func TestStoredComplexityRouterSettingsMissingReturnsNil(t *testing.T) {
	store := setupRDBTestStore(t)
	logger := newMockLogger()

	got, err := storedComplexityRouterSettings(store.DB(), logger, "test")
	require.NoError(t, err)
	assert.Nil(t, got)
	assert.Empty(t, logger.warnMessages)
}

func TestGenerateComplexityAnalyzerConfigHashesCanonicalizesKeywords(t *testing.T) {
	left := testComplexityAnalyzerConfig()
	right := testComplexityAnalyzerConfig()
	right.Keywords.MediumKeywords = []string{"api", "function", "latency"}
	left.ConfigHashes = ComplexityAnalyzerConfigHashes{MediumKeywords: "stored-medium-hash-a"}
	right.ConfigHashes = ComplexityAnalyzerConfigHashes{MediumKeywords: "stored-medium-hash-b"}

	leftHashes, err := GenerateComplexityAnalyzerConfigHashes(left)
	require.NoError(t, err)
	rightHashes, err := GenerateComplexityAnalyzerConfigHashes(right)
	require.NoError(t, err)

	assert.Equal(t, leftHashes, rightHashes)
}

func TestMergeComplexityAnalyzerConfigAddsKeywords(t *testing.T) {
	base := testComplexityAnalyzerConfig()
	file := testComplexityAnalyzerConfig()
	file.Keywords.MediumKeywords = []string{"GraphQL", "api", "latency", "kubernetes"}
	file.Keywords.ComplexKeywords = []string{"tradeoffs", "step by step"}
	file.Keywords.SimpleKeywords = []string{"hello", "thanks"}

	merged, err := MergeComplexityAnalyzerConfig(base, file)
	require.NoError(t, err)
	require.NotNil(t, merged)

	assert.Equal(t, []string{"api", "function", "graphql", "kubernetes", "latency"}, merged.Keywords.MediumKeywords)
	assert.Equal(t, []string{"step by step", "tradeoffs"}, merged.Keywords.ComplexKeywords)
	assert.Equal(t, []string{"hello", "thanks"}, merged.Keywords.SimpleKeywords)
}

func TestMergeComplexityAnalyzerConfigByHashesOnlyAppliesChangedSections(t *testing.T) {
	base := testComplexityAnalyzerConfig()
	base.ConfigHashes = ComplexityAnalyzerConfigHashes{
		SimpleKeywords:  "simple-hash-1",
		MediumKeywords:  "medium-hash-1",
		ComplexKeywords: "complex-hash-1",
	}
	base.Keywords.MediumKeywords = []string{"ui-medium"}
	base.Keywords.ComplexKeywords = []string{"ui-complex"}

	file := testComplexityAnalyzerConfig()
	file.ConfigHashes = base.ConfigHashes
	file.ConfigHashes.MediumKeywords = "medium-hash-2"
	file.Keywords.MediumKeywords = []string{"file-medium"}
	file.Keywords.ComplexKeywords = []string{"file-complex"}

	merged, err := MergeComplexityAnalyzerConfigByHashes(base, file)
	require.NoError(t, err)
	require.NotNil(t, merged)

	assert.Equal(t, []string{"file-medium", "ui-medium"}, merged.Keywords.MediumKeywords)
	assert.Equal(t, []string{"ui-complex"}, merged.Keywords.ComplexKeywords)
	assert.Equal(t, "medium-hash-2", merged.ConfigHashes.MediumKeywords)
	assert.Equal(t, "complex-hash-1", merged.ConfigHashes.ComplexKeywords)
}

// TestRDBConfigStore_CreateModelRouterRejectsInvalidClassifierSettings pins that a classifier
// router is refused when its phrase lists are invalid, while the same settings without the fault
// are stored.
func TestRDBConfigStore_CreateModelRouterRejectsInvalidClassifierSettings(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	classifierRouter := func(id string, cfg *ComplexityAnalyzerConfig) *ModelRouter {
		return &ModelRouter{ID: id, Name: id, Mode: tables.ModelRouterModeClassifier, ComplexityAnalyzerConfig: *cfg}
	}
	require.NoError(t, store.CreateModelRouter(ctx, classifierRouter("valid", testComplexityAnalyzerConfig())))

	tests := []struct {
		name   string
		mutate func(*ComplexityAnalyzerConfig)
	}{
		{
			name: "empty medium keywords",
			mutate: func(cfg *ComplexityAnalyzerConfig) {
				cfg.Keywords.MediumKeywords = nil
			},
		},
		{
			name: "empty complex keywords",
			mutate: func(cfg *ComplexityAnalyzerConfig) {
				cfg.Keywords.ComplexKeywords = nil
			},
		},
		{
			name: "empty simple keywords",
			mutate: func(cfg *ComplexityAnalyzerConfig) {
				cfg.Keywords.SimpleKeywords = nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			invalid := testComplexityAnalyzerConfig()
			tt.mutate(invalid)

			err := store.CreateModelRouter(ctx, classifierRouter("invalid", invalid))
			require.Error(t, err)
		})
	}
}

func TestUpsertMCPLibraryEntry(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	entry := &tables.TableMCPLibrary{
		Slug:           "filesystem",
		Name:           "Filesystem",
		Description:    "original",
		ConnectionType: schemas.MCPConnectionTypeSTDIO,
		AuthType:       schemas.MCPAuthTypeNone,
		Source:         "remote",
	}
	require.NoError(t, store.UpsertMCPLibraryEntry(ctx, entry))

	entry.Description = "updated"
	require.NoError(t, store.UpsertMCPLibraryEntry(ctx, entry))

	entries, totalCount, err := store.GetMCPLibraryPaginated(ctx, MCPLibraryQueryParams{Limit: 1})
	require.NoError(t, err)
	require.Equal(t, int64(1), totalCount)
	require.Len(t, entries, 1)
	require.Equal(t, "updated", entries[0].Description)
}

// TestCreateCustomMCPLibraryEntry_ReplacesADeletedRemoteEntry checks that a
// deleted remote entry frees its name for a custom entry, that the custom entry
// keeps the remote sync off the slug, and that a live entry still blocks it.
func TestCreateCustomMCPLibraryEntry_ReplacesADeletedRemoteEntry(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	remote := &tables.TableMCPLibrary{Slug: "notes", Name: "Notes", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionURL: "https://remote.example/mcp", Source: "remote"}
	require.NoError(t, store.UpsertMCPLibraryEntry(ctx, remote))

	live := &tables.TableMCPLibrary{Slug: "notes", Name: "Notes", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionURL: "https://custom.example/mcp"}
	require.ErrorIs(t, store.CreateCustomMCPLibraryEntry(ctx, live), ErrAlreadyExists, "a live remote entry keeps its name")

	require.NoError(t, store.DeleteMCPLibraryEntry(ctx, remote.ID))

	custom := &tables.TableMCPLibrary{Slug: "notes", Name: "Notes", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionURL: "https://custom.example/mcp"}
	require.NoError(t, store.CreateCustomMCPLibraryEntry(ctx, custom))

	entries, totalCount, err := store.GetMCPLibraryPaginated(ctx, MCPLibraryQueryParams{})
	require.NoError(t, err)
	require.Equal(t, int64(1), totalCount)
	require.Len(t, entries, 1)
	assert.Equal(t, custom.ID, entries[0].ID)
	assert.Equal(t, "custom", entries[0].Source)
	assert.Equal(t, "https://custom.example/mcp", entries[0].ConnectionURL)

	protected, err := store.GetProtectedMCPLibrarySlugs(ctx)
	require.NoError(t, err)
	assert.Contains(t, protected, "notes")

	// A sync that still lists the remote entry leaves the custom one in place.
	require.NoError(t, store.UpsertMCPLibraryEntry(ctx, &tables.TableMCPLibrary{Slug: "notes", Name: "Notes", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionURL: "https://remote.example/mcp", Source: "remote"}))
	entries, _, err = store.GetMCPLibraryPaginated(ctx, MCPLibraryQueryParams{})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "custom", entries[0].Source)
	assert.Equal(t, "https://custom.example/mcp", entries[0].ConnectionURL)

	again := &tables.TableMCPLibrary{Slug: "notes", Name: "Notes", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionURL: "https://other.example/mcp"}
	require.ErrorIs(t, store.CreateCustomMCPLibraryEntry(ctx, again), ErrAlreadyExists, "a live custom entry keeps its name")
}

func TestValidateSkillVersionIncrementRequiresGreaterVersion(t *testing.T) {
	tests := []struct {
		name    string
		latest  string
		next    string
		wantErr bool
	}{
		{name: "rejects lower prerelease core", latest: "1.0.3", next: "1.0.2-1", wantErr: true},
		{name: "accepts same core with suffix after release", latest: "1.0.3", next: "1.0.3-1", wantErr: false},
		{name: "accepts release after same core suffix", latest: "1.0.3-beta1", next: "1.0.3", wantErr: false},
		{name: "accepts higher patch", latest: "1.0.3", next: "1.0.4", wantErr: false},
		{name: "accepts higher minor", latest: "1.0.3", next: "1.1.0", wantErr: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateSkillVersionIncrement(tt.latest, tt.next)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestLatestCreatedSkillVersionUsesCreationOrder(t *testing.T) {
	store := setupRDBTestStore(t)
	err := store.DB().AutoMigrate(
		&tables.TableSkill{},
		&tables.TableSkillVersion{},
		&tables.TableSkillFile{},
		&tables.TableSkillFileBlob{},
	)
	require.NoError(t, err)
	ctx := context.Background()
	baseTime := time.Now()

	skillID := "skill-latest-created"
	err = store.DB().Create(&tables.TableSkill{
		ID:            skillID,
		Name:          "latest-created",
		Description:   "Latest created version test",
		SkillMDBody:   "body",
		LatestVersion: "1.0.3",
		CreatedAt:     baseTime,
		UpdatedAt:     baseTime,
	}).Error
	require.NoError(t, err)
	err = store.DB().Create(&tables.TableSkillVersion{
		ID:                  "skill-version-old",
		SkillID:             skillID,
		Version:             "1.0.3",
		SkillMDBody:         "body",
		FrontmatterSnapshot: tables.SkillJSONMap{"name": "latest-created", "description": "Latest created version test"},
		CreatedAt:           baseTime,
	}).Error
	require.NoError(t, err)
	err = store.DB().Create(&tables.TableSkillVersion{
		ID:                  "skill-version-new",
		SkillID:             skillID,
		Version:             "1.0.2-1",
		SkillMDBody:         "body",
		FrontmatterSnapshot: tables.SkillJSONMap{"name": "latest-created", "description": "Latest created version test"},
		CreatedAt:           baseTime.Add(time.Minute),
	}).Error
	require.NoError(t, err)

	latest, err := latestCreatedSkillVersion(store.DB(), skillID)
	require.NoError(t, err)
	assert.Equal(t, "1.0.2-1", latest)

	skill, err := store.GetSkillLean(ctx, skillID)
	require.NoError(t, err)
	assert.Equal(t, "1.0.2-1", skill.HighestVersion)
}

func setupSkillTestStore(t *testing.T) *RDBConfigStore {
	store := setupRDBTestStore(t)
	err := store.DB().AutoMigrate(
		&tables.TableSkill{},
		&tables.TableSkillVersion{},
		&tables.TableSkillFile{},
		&tables.TableSkillFileBlob{},
	)
	require.NoError(t, err)
	return store
}

func skillURLFile(path string) tables.TableSkillFile {
	sourceURL := "https://example.com/" + path
	return tables.TableSkillFile{Path: path, SourceType: tables.SkillSourceTypeURL, SourceURL: &sourceURL}
}

// The config-driven skills registry passes a freshly built skill whose
// LatestVersion is empty, so serving the new version must not depend on it.
func TestUpdateSkillServesNewVersionWhenLatestVersionIsUnset(t *testing.T) {
	store := setupSkillTestStore(t)
	ctx := context.Background()

	created := &tables.TableSkill{
		Name:        "config-update",
		Description: "first",
		SkillMDBody: "body 1",
		Files:       []tables.TableSkillFile{skillURLFile("references/v1.md")},
	}
	require.NoError(t, store.CreateSkill(ctx, created, "1.0.0", nil))

	updated := &tables.TableSkill{
		ID:          created.ID,
		Name:        created.Name,
		Description: "second",
		SkillMDBody: "body 2",
		Files:       []tables.TableSkillFile{skillURLFile("references/v2.md")},
	}
	require.NoError(t, store.UpdateSkill(ctx, updated, "1.1.0", true, nil))

	assert.Equal(t, "1.1.0", updated.LatestVersion)
	require.Len(t, updated.Files, 1)
	assert.Equal(t, "references/v2.md", updated.Files[0].Path)

	skill, err := store.GetSkill(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "1.1.0", skill.LatestVersion)
	assert.Equal(t, "body 2", skill.SkillMDBody)
	require.Len(t, skill.Files, 1)
	assert.Equal(t, "references/v2.md", skill.Files[0].Path)
}

func TestUpdateSkillWithoutServeKeepsServingVersion(t *testing.T) {
	store := setupSkillTestStore(t)
	ctx := context.Background()

	created := &tables.TableSkill{
		Name:        "config-draft",
		Description: "first",
		SkillMDBody: "body 1",
		Files:       []tables.TableSkillFile{skillURLFile("references/v1.md")},
	}
	require.NoError(t, store.CreateSkill(ctx, created, "1.0.0", nil))

	updated := &tables.TableSkill{
		ID:          created.ID,
		Name:        created.Name,
		Description: "second",
		SkillMDBody: "body 2",
		Files:       []tables.TableSkillFile{skillURLFile("references/v2.md")},
	}
	require.NoError(t, store.UpdateSkill(ctx, updated, "1.1.0", false, nil))

	assert.Equal(t, "1.0.0", updated.LatestVersion)
	require.Len(t, updated.Files, 1)
	assert.Equal(t, "references/v1.md", updated.Files[0].Path)

	skill, err := store.GetSkill(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, "1.0.0", skill.LatestVersion)
	assert.Equal(t, "body 1", skill.SkillMDBody)

	version, err := store.GetSkillVersion(ctx, created.ID, "1.1.0")
	require.NoError(t, err)
	assert.Equal(t, "body 2", version.SkillMDBody)
}

// =============================================================================
// Provider and Key Tests
// =============================================================================

func TestUpdateProvidersConfig_CreateNew(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	providers := map[schemas.ModelProvider]ProviderConfig{"openai": {}}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai": {
			{
				ID:     "key-uuid-1",
				Name:   "openai-primary",
				Value:  *schemas.NewSecretVar("sk-test-key"),
				Weight: 1.0,
			},
		},
	}

	err := store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err)

	// Verify provider was created
	result, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	assert.Len(t, result, 1)
	assert.Contains(t, result, schemas.ModelProvider("openai"))
	openaiKeys := storedProviderKeys(t, store, "openai")
	assert.Len(t, openaiKeys, 1)
	assert.Equal(t, "openai-primary", openaiKeys[0].Name)
}

// TestUpdateProvidersConfig_ServiceTierRoundTrip pins that a key's service_tier and an alias's
// survive save and reload, and that clearing the key tier persists.
func TestUpdateProvidersConfig_ServiceTierRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	priority := schemas.BifrostServiceTierPriority
	flex := schemas.BifrostServiceTierFlex

	key := schemas.Key{
		ID:          "key-uuid-1",
		Name:        "vertex-priority",
		Value:       *schemas.NewSecretVar("sk-test-key"),
		Weight:      0,
		ServiceTier: &priority,
		Aliases:     schemas.KeyAliases{"carbon-flex": {ModelID: "gemini-4-carbon", ServiceTier: &flex}},
	}
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{"vertex": {}}, map[schemas.ModelProvider][]schemas.Key{"vertex": {key}}))

	keys := storedProviderKeys(t, store, "vertex")
	require.Len(t, keys, 1)
	got := keys[0]
	require.NotNil(t, got.ServiceTier, "key service_tier must survive the round trip")
	assert.Equal(t, priority, *got.ServiceTier)
	alias, ok := got.Aliases["carbon-flex"]
	require.True(t, ok)
	require.NotNil(t, alias.ServiceTier, "alias service_tier must survive the round trip")
	assert.Equal(t, flex, *alias.ServiceTier)

	key.ServiceTier = nil
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{"vertex": {}}, map[schemas.ModelProvider][]schemas.Key{"vertex": {key}}))
	keys = storedProviderKeys(t, store, "vertex")
	require.Len(t, keys, 1)
	assert.Nil(t, keys[0].ServiceTier, "clearing the key service_tier must persist")
}

// TestUpdateProvidersConfig_VertexBatchGCSConfigRoundTrip pins that a Vertex key's bucket list
// survives save and reload, that an edit to the list persists, and that clearing it persists.
func TestUpdateProvidersConfig_VertexBatchGCSConfigRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	key := schemas.Key{
		ID:     "key-uuid-gcs",
		Name:   "vertex-buckets",
		Value:  *schemas.NewSecretVar(""),
		Weight: 1,
		VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar("my-gcp-project"),
			Region:    *schemas.NewSecretVar("us-central1"),
			BatchGCSConfig: &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{
				{BucketName: "team-batch", Prefix: "jobs/"},
				{BucketName: "team-files"},
			}},
		},
	}
	save := func() schemas.Key {
		t.Helper()
		require.NoError(t, store.UpdateProvidersConfig(ctx,
			map[schemas.ModelProvider]ProviderConfig{"vertex": {}},
			map[schemas.ModelProvider][]schemas.Key{"vertex": {key}}))
		stored := storedProviderKeys(t, store, "vertex")
		require.Len(t, stored, 1)
		require.NotNil(t, stored[0].VertexKeyConfig)
		return stored[0]
	}

	got := save()
	require.NotNil(t, got.VertexKeyConfig.BatchGCSConfig, "the bucket list must survive the round trip")
	assert.Equal(t, []schemas.GCSBucketConfig{{BucketName: "team-batch", Prefix: "jobs/"}, {BucketName: "team-files"}}, got.VertexKeyConfig.BatchGCSConfig.Buckets)

	key.VertexKeyConfig.BatchGCSConfig = &schemas.BatchGCSConfig{Buckets: []schemas.GCSBucketConfig{{BucketName: "team-files", Prefix: "uploads"}}}
	got = save()
	require.NotNil(t, got.VertexKeyConfig.BatchGCSConfig)
	assert.Equal(t, []schemas.GCSBucketConfig{{BucketName: "team-files", Prefix: "uploads"}}, got.VertexKeyConfig.BatchGCSConfig.Buckets, "an edit to the bucket list must persist")

	key.VertexKeyConfig.BatchGCSConfig = nil
	got = save()
	assert.Nil(t, got.VertexKeyConfig.BatchGCSConfig, "clearing the bucket list must persist")
}

// TestUpdateProvidersConfig_RawRequestResponseModeRoundTrip pins that the mode survives save,
// reload and redaction, and that only errors_only changes the config hash.
func TestUpdateProvidersConfig_RawRequestResponseModeRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	cfg := ProviderConfig{StoreRawRequestResponse: true, RawRequestResponseMode: schemas.RawRequestResponseModeErrorsOnly}
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{"openai": cfg}, nil))

	result, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, schemas.RawRequestResponseModeErrorsOnly, result["openai"].RawRequestResponseMode)
	assert.Equal(t, schemas.RawRequestResponseModeErrorsOnly, cfg.Redacted().RawRequestResponseMode)

	unset, err := (&ProviderConfig{StoreRawRequestResponse: true}).GenerateConfigHash("openai")
	require.NoError(t, err)
	all, err := (&ProviderConfig{StoreRawRequestResponse: true, RawRequestResponseMode: schemas.RawRequestResponseModeAll}).GenerateConfigHash("openai")
	require.NoError(t, err)
	errorsOnly, err := cfg.GenerateConfigHash("openai")
	require.NoError(t, err)
	assert.Equal(t, unset, all, "explicit all must hash like unset so existing hashes stay stable")
	assert.NotEqual(t, unset, errorsOnly)
}

// TestUpdateProvidersConfig_ExcludeChatGPTPassthroughFromLimitsRoundTrip pins that the openai
// provider's setting survives save and reload, that turning it on changes the config hash, and that
// leaving it off keeps the hash an existing openai_config already has.
func TestUpdateProvidersConfig_ExcludeChatGPTPassthroughFromLimitsRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	cfg := ProviderConfig{OpenAIConfig: &schemas.OpenAIConfig{DisableStore: true, ExcludeChatGPTPassthroughFromLimits: true}}
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{"openai": cfg}, nil))

	result, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, result["openai"].OpenAIConfig)
	assert.True(t, result["openai"].OpenAIConfig.ExcludeChatGPTPassthroughFromLimits)
	assert.True(t, result["openai"].OpenAIConfig.DisableStore)

	off, err := (&ProviderConfig{OpenAIConfig: &schemas.OpenAIConfig{DisableStore: true}}).GenerateConfigHash("openai")
	require.NoError(t, err)
	on, err := cfg.GenerateConfigHash("openai")
	require.NoError(t, err)
	assert.NotEqual(t, off, on, "turning the setting on must change the hash so a config.json edit is picked up")

	// GenerateConfigHash hashes the sonic encoding of OpenAIConfig, so pin that exact encoding: with the
	// setting off it must be byte-for-byte what an openai_config without the field produced.
	data, err := sonic.Marshal(&schemas.OpenAIConfig{DisableStore: true})
	require.NoError(t, err)
	assert.Equal(t, `{"disable_store":true}`, string(data), "the setting is omitted when off, so existing hashes stay stable")
}

func TestUpdateProvidersConfig_UpdateExistingByKeyID(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create initial provider with key
	providers := map[schemas.ModelProvider]ProviderConfig{"openai": {}}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai": {
			{
				ID:     "key-uuid-1",
				Name:   "openai-primary",
				Value:  *schemas.NewSecretVar("sk-test-key-v1"),
				Weight: 1.0,
			},
		},
	}
	err := store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err)

	// Update with same KeyID but different value
	keys["openai"] = []schemas.Key{
		{
			ID:     "key-uuid-1", // Same KeyID
			Name:   "openai-primary",
			Value:  *schemas.NewSecretVar("sk-test-key-v2"), // Updated value
			Weight: 2.0,
		},
	}
	err = store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err)

	// Verify key was updated, not duplicated
	openaiKeys := storedProviderKeys(t, store, "openai")
	assert.Len(t, openaiKeys, 1)
	assert.Equal(t, "sk-test-key-v2", openaiKeys[0].Value.Val)
}

func TestUpdateProvidersConfig_UpdateExistingByName_FallbackFix(t *testing.T) {
	// This test verifies the fix for the unique constraint violation issue
	// when a new UUID is generated for a key that already exists by name
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create initial provider with key
	providers := map[schemas.ModelProvider]ProviderConfig{"openai": {}}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai": {
			{
				ID:     "original-uuid",
				Name:   "openai-primary",
				Value:  *schemas.NewSecretVar("sk-test-key-v1"),
				Weight: 1.0,
			},
		},
	}
	err := store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err)

	// Simulate config reload with NEW UUID (as happens when loading from config file)
	keys["openai"] = []schemas.Key{
		{
			ID:     "new-uuid-from-config-reload", // Different UUID!
			Name:   "openai-primary",              // Same name
			Value:  *schemas.NewSecretVar("sk-test-key-v2"),
			Weight: 1.5,
		},
	}
	err = store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err, "Should not fail with unique constraint violation")

	// Verify key was updated (not duplicated) and original KeyID preserved
	openaiKeys := storedProviderKeys(t, store, "openai")
	assert.Len(t, openaiKeys, 1, "Should have exactly one key, not duplicated")
	assert.Equal(t, "sk-test-key-v2", openaiKeys[0].Value.Val, "Value should be updated")
	assert.Equal(t, "original-uuid", openaiKeys[0].ID, "Original KeyID should be preserved")
}

// TestUpdateProvidersConfig_NameFallbackKeepsTheRowsProvider holds a key row reused through the
// name fallback to the provider that owns it. Key names are unique across providers, so when a
// second provider's key carries a name already stored (config.json files reuse "OpenAI API Key"
// across custom providers), the fallback updates the stored row; the row's provider column must
// stay the provider its provider_id names, since the live store loads keys by that column.
func TestUpdateProvidersConfig_NameFallbackKeepsTheRowsProvider(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	providers := map[schemas.ModelProvider]ProviderConfig{
		"openai":           {},
		"openai_websearch": {CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI}},
	}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai":           {{ID: "k-openai", Name: "OpenAI API Key", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 1}},
		"openai_websearch": {{ID: "k-websearch", Name: "OpenAI API Key", Value: *schemas.NewSecretVar("sk-a"), Models: schemas.WhiteList{"*"}, Weight: 1}},
	}
	require.NoError(t, store.UpdateProvidersConfig(ctx, providers, keys))

	var rows []struct {
		Provider string
		Owner    string
	}
	require.NoError(t, store.DB().Raw(`SELECT k.provider AS provider, p.name AS owner FROM config_keys k
		JOIN config_providers p ON p.id = k.provider_id WHERE k.name = ?`, "OpenAI API Key").Scan(&rows).Error)
	require.Len(t, rows, 1, "key names are unique, so the second key reuses the stored row")
	assert.Equal(t, rows[0].Owner, rows[0].Provider, "the reused row keeps the provider its provider_id names")
}

// storedProviderKey returns provider's stored key keyID as GetProviderKeys reads it, failing the
// test when the read fails or the key is not stored.
func storedProviderKey(t *testing.T, store *RDBConfigStore, provider schemas.ModelProvider, keyID string) *schemas.Key {
	t.Helper()
	keys, err := store.GetProviderKeys(context.Background(), provider)
	require.NoError(t, err)
	for i := range keys {
		if keys[i].ID == keyID {
			return &keys[i]
		}
	}
	t.Fatalf("provider %s holds no key %q", provider, keyID)
	return nil
}

// storedProviderKeys returns provider's stored keys as GetProviderKeys reads them, in creation
// order, failing the test when the read fails.
func storedProviderKeys(t *testing.T, store *RDBConfigStore, provider schemas.ModelProvider) []schemas.Key {
	t.Helper()
	keys, err := store.GetProviderKeys(context.Background(), provider)
	require.NoError(t, err)
	return keys
}

// TestUpdateProvidersConfig_EnabledFromFileIsPersisted verifies that an explicit enabled
// value on an existing key is written to the store, while a key that leaves enabled unset
// keeps the stored value (for example a toggle made in the UI).
func TestUpdateProvidersConfig_EnabledFromFileIsPersisted(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	enabledFalse := false

	providers := map[schemas.ModelProvider]ProviderConfig{"openai": {}}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai": {
			{ID: "key-a", Name: "key-a", Value: *schemas.NewSecretVar("sk-a"), Weight: 1.0},
			{ID: "key-b", Name: "key-b", Value: *schemas.NewSecretVar("sk-b"), Weight: 1.0},
		},
	}
	require.NoError(t, store.UpdateProvidersConfig(ctx, providers, keys))

	// key-b is disabled outside the file, as the UI toggle does
	keyB := storedProviderKey(t, store, "openai", "key-b")
	keyB.Enabled = &enabledFalse
	require.NoError(t, store.UpdateProviderKey(ctx, "openai", "key-b", *keyB))

	// The file now disables key-a and still leaves enabled unset on key-b
	keys["openai"] = []schemas.Key{
		{ID: "key-a", Name: "key-a", Value: *schemas.NewSecretVar("sk-a"), Weight: 1.0, Enabled: &enabledFalse},
		{ID: "key-b", Name: "key-b", Value: *schemas.NewSecretVar("sk-b"), Weight: 1.0},
	}
	require.NoError(t, store.UpdateProvidersConfig(ctx, providers, keys))

	enabledByName := map[string]bool{}
	for _, key := range storedProviderKeys(t, store, "openai") {
		require.NotNil(t, key.Enabled)
		enabledByName[key.Name] = *key.Enabled
	}
	assert.False(t, enabledByName["key-a"], "explicit enabled=false from the file should be stored")
	assert.False(t, enabledByName["key-b"], "unset enabled should keep the stored value")
}

func TestUpdateProvidersConfig_MultipleKeys(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	providers := map[schemas.ModelProvider]ProviderConfig{
		"openai":    {},
		"anthropic": {},
	}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai": {
			{ID: "key-1", Name: "openai-primary", Value: *schemas.NewSecretVar("sk-key-1"), Weight: 1.0},
			{ID: "key-2", Name: "openai-secondary", Value: *schemas.NewSecretVar("sk-key-2"), Weight: 0.5},
		},
		"anthropic": {
			{ID: "key-3", Name: "anthropic-main", Value: *schemas.NewSecretVar("sk-key-3"), Weight: 1.0},
		},
	}

	err := store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err)

	result, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	assert.Len(t, result, 2)
	assert.Len(t, storedProviderKeys(t, store, "openai"), 2)
	assert.Len(t, storedProviderKeys(t, store, "anthropic"), 1)
}

func TestProviderKeyCRUD(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	err := store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		"openai": {},
	}, nil)
	require.NoError(t, err)

	keys, err := store.GetProviderKeys(ctx, "openai")
	require.NoError(t, err)
	assert.Empty(t, keys)

	key := schemas.Key{
		ID:     "key-uuid-1",
		Name:   "openai-primary",
		Value:  *schemas.NewSecretVar("sk-test-key-v1"),
		Weight: 1.0,
	}

	err = store.CreateProviderKey(ctx, "openai", key)
	require.NoError(t, err)

	keys, err = store.GetProviderKeys(ctx, "openai")
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, "openai-primary", keys[0].Name)

	storedKey := storedProviderKey(t, store, "openai", key.ID)
	assert.Equal(t, "sk-test-key-v1", storedKey.Value.Val)

	key.Value = *schemas.NewSecretVar("sk-test-key-v2")
	key.Weight = 2.0

	err = store.UpdateProviderKey(ctx, "openai", key.ID, key)
	require.NoError(t, err)

	storedKey = storedProviderKey(t, store, "openai", key.ID)
	assert.Equal(t, "sk-test-key-v2", storedKey.Value.Val)
	assert.Equal(t, 2.0, storedKey.Weight)

	// Content logging is tri-state and every state must survive create, read and update, including
	// clearing a decision back to inherit.
	for _, decision := range []*bool{new(true), new(false), nil} {
		key.DisableContentLogging = decision
		require.NoError(t, store.UpdateProviderKey(ctx, "openai", key.ID, key))
		storedKey = storedProviderKey(t, store, "openai", key.ID)
		assert.Equal(t, decision, storedKey.DisableContentLogging)
		keys, err = store.GetProviderKeys(ctx, "openai")
		require.NoError(t, err)
		require.Len(t, keys, 1)
		assert.Equal(t, decision, keys[0].DisableContentLogging, "the list path converts keys separately")
	}

	err = store.DeleteProviderKey(ctx, "openai", key.ID)
	require.NoError(t, err)

	keys, err = store.GetProviderKeys(ctx, "openai")
	require.NoError(t, err)
	assert.Empty(t, keys)
}

// TestUpdateProviderLeavesKeyRowsAsStored checks that UpdateProvider writes the provider's settings
// and nothing else: every key row stays as stored, and the config hash and status keep their
// stored values.
func TestUpdateProviderLeavesKeyRowsAsStored(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	stored := schemas.Key{ID: "k1", Name: "first", Value: *schemas.NewSecretVar("sk-1"), Weight: 1}
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		"openai": {ConfigHash: "from-file"},
	}, map[schemas.ModelProvider][]schemas.Key{
		"openai": {stored},
	}))
	require.NoError(t, store.UpdateStatus(ctx, "openai", "", "list_models_failed", "upstream 503"))
	var before tables.TableKey
	require.NoError(t, store.DB().Where("key_id = ?", "k1").First(&before).Error)

	require.NoError(t, store.UpdateProvider(ctx, "openai", ProviderConfig{
		SendBackRawRequest: true,
		ConfigHash:         "from-request",
	}))

	config, err := store.GetProviderConfig(ctx, "openai")
	require.NoError(t, err)
	assert.True(t, config.SendBackRawRequest, "the settings are saved")
	assert.Equal(t, "from-file", config.ConfigHash)
	assert.Equal(t, "list_models_failed", config.Status)
	require.Len(t, storedProviderKeys(t, store, "openai"), 1, "no key row is added or deleted")
	var after tables.TableKey
	require.NoError(t, store.DB().Where("key_id = ?", "k1").First(&after).Error)
	assert.Equal(t, before.UpdatedAt, after.UpdatedAt, "the key row is not rewritten")
	assert.Equal(t, "sk-1", after.Value.GetValue())

	require.ErrorIs(t, store.UpdateProvider(ctx, "anthropic", ProviderConfig{}), ErrNotFound)
}

// TestGetProviderKeyReadsOneKeyOfItsProvider checks that GetProviderKey returns the stored key and
// answers not found for a key of another provider or a key with no row.
func TestGetProviderKeyReadsOneKeyOfItsProvider(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		"openai":    {},
		"anthropic": {},
	}, map[schemas.ModelProvider][]schemas.Key{
		"openai":    {{ID: "o1", Name: "o1", Value: *schemas.NewSecretVar("sk-o1"), Weight: 2}},
		"anthropic": {{ID: "a1", Name: "a1", Value: *schemas.NewSecretVar("sk-a1"), Weight: 1}},
	}))

	key, err := store.GetProviderKey(ctx, "openai", "o1")
	require.NoError(t, err)
	assert.Equal(t, "sk-o1", key.Value.GetValue())
	require.NotNil(t, key.Weight)
	assert.Equal(t, 2.0, *key.Weight)

	_, err = store.GetProviderKey(ctx, "openai", "a1")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = store.GetProviderKey(ctx, "openai", "missing")
	require.ErrorIs(t, err, ErrNotFound)
}

// TestProviderKeyReadsReturnCreationOrder checks that GetProviderKeys lists a provider's keys by
// row ID, the order they were created in, even when created_at says otherwise, as clock skew
// between nodes can make it.
func TestProviderKeyReadsReturnCreationOrder(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{"openai": {}}, nil))
	want := []string{"k1", "k2", "k3"}
	for _, id := range want {
		require.NoError(t, store.CreateProviderKey(ctx, "openai", schemas.Key{ID: id, Name: id, Value: *schemas.NewSecretVar("sk-" + id), Weight: 1}))
	}
	// k1 was created first but carries the latest timestamp.
	require.NoError(t, store.DB().Exec("UPDATE config_keys SET created_at = ? WHERE key_id = ?", time.Now().Add(time.Hour), "k1").Error)

	ids := func(keys []schemas.Key) []string {
		out := make([]string, 0, len(keys))
		for _, k := range keys {
			out = append(out, k.ID)
		}
		return out
	}
	keys, err := store.GetProviderKeys(ctx, "openai")
	require.NoError(t, err)
	assert.Equal(t, want, ids(keys))
}

func TestProviderKeyCRUD_ProviderMustExist(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	key := schemas.Key{
		ID:     "key-uuid-1",
		Name:   "openai-primary",
		Value:  *schemas.NewSecretVar("sk-test-key-v1"),
		Weight: 1.0,
	}

	err := store.CreateProviderKey(ctx, "openai", key)
	require.ErrorIs(t, err, ErrNotFound)

	_, err = store.GetProviderKeys(ctx, "openai")
	require.ErrorIs(t, err, ErrNotFound)

	err = store.UpdateProviderKey(ctx, "openai", key.ID, key)
	require.ErrorIs(t, err, ErrNotFound)

	err = store.DeleteProviderKey(ctx, "openai", key.ID)
	require.ErrorIs(t, err, ErrNotFound)
}

// =============================================================================
// Budget Tests
// =============================================================================

func TestCreateBudget(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	budget := &tables.TableBudget{
		ID:            "budget-test",
		MaxLimit:      100.0,
		ResetDuration: "1M",
	}

	err := store.CreateBudget(ctx, budget)
	require.NoError(t, err)

	// Verify budget was created
	result, err := store.GetBudget(ctx, "budget-test")
	require.NoError(t, err)
	assert.Equal(t, "budget-test", result.ID)
	assert.Equal(t, 100.0, result.MaxLimit)
	assert.Equal(t, "1M", result.ResetDuration)
}

func TestCreateBudget_InvalidDuration(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	budget := &tables.TableBudget{
		ID:            "budget-invalid",
		MaxLimit:      100.0,
		ResetDuration: "invalid",
	}

	err := store.CreateBudget(ctx, budget)
	assert.Error(t, err, "Should fail with invalid duration")
}

func TestCreateBudget_NegativeLimit(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	budget := &tables.TableBudget{
		ID:            "budget-negative",
		MaxLimit:      -50.0,
		ResetDuration: "1h",
	}

	err := store.CreateBudget(ctx, budget)
	assert.Error(t, err, "Should fail with negative max limit")
}

func TestUpdateBudget(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create budget
	budget := &tables.TableBudget{
		ID:            "budget-update",
		MaxLimit:      100.0,
		ResetDuration: "1h",
	}
	err := store.CreateBudget(ctx, budget)
	require.NoError(t, err)

	// Update budget
	budget.MaxLimit = 200.0
	err = store.UpdateBudget(ctx, budget)
	require.NoError(t, err)

	// Verify update
	result, err := store.GetBudget(ctx, "budget-update")
	require.NoError(t, err)
	assert.Equal(t, 200.0, result.MaxLimit)
}

// TestUpdateBudgetPreservesRuntimeCounters verifies a configuration-shaped update
// cannot clobber the runtime-owned counters.
//
// CurrentUsage and LastReset are advanced by the governance dump path, never by
// config.json, which is why GenerateBudgetHash deliberately excludes them. A
// source_of_truth=config.json startup force-sync replays the file row through
// UpdateBudget with those fields at their Go zero values, so UpdateBudget must
// carry the persisted values forward the same way it already does for the
// override grant and the owner FKs.
func TestUpdateBudgetPreservesRuntimeCounters(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	lastReset := time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{
		ID:            "budget-runtime-counters",
		MaxLimit:      100.0,
		ResetDuration: "1h",
		CurrentUsage:  42.5,
		LastReset:     lastReset,
	}))

	// The shape config.json produces: configuration-owned fields only, with the
	// runtime counters absent and therefore zero.
	require.NoError(t, store.UpdateBudget(ctx, &tables.TableBudget{
		ID:            "budget-runtime-counters",
		MaxLimit:      200.0,
		ResetDuration: "1h",
	}))

	result, err := store.GetBudget(ctx, "budget-runtime-counters")
	require.NoError(t, err)
	assert.Equal(t, 200.0, result.MaxLimit, "configuration-owned max_limit must follow the file")
	assert.Equal(t, "1h", result.ResetDuration, "configuration-owned reset_duration must follow the file")
	assert.Equal(t, 42.5, result.CurrentUsage, "runtime-owned current_usage must survive a config-shaped update")
	assert.True(t, result.LastReset.Equal(lastReset),
		"runtime-owned last_reset must survive a config-shaped update: got %s, want %s",
		result.LastReset.UTC(), lastReset)
}

// TestCreateBudgetWithOverride verifies finite and permanent override state round-trips through the config store.
func TestCreateBudgetWithOverride(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	// A finite grant must carry its anchor and total, which is what the remaining
	// count is derived from. A cycles override without them is rejected by
	// validation rather than persisted as a lifecycle-less override.
	grantAnchor := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	tests := []*tables.TableBudget{
		{
			ID:                      "budget-override-cycles",
			MaxLimit:                100,
			ResetDuration:           "1h",
			LastReset:               grantAnchor,
			OverrideAmount:          25,
			OverrideMode:            tables.BudgetOverrideModeCycles,
			OverrideCyclesRemaining: 4,
			OverrideCyclesTotal:     4,
			OverrideAnchorReset:     &grantAnchor,
		},
		{
			ID:             "budget-override-forever",
			MaxLimit:       200,
			ResetDuration:  "1d",
			OverrideAmount: 50,
			OverrideMode:   tables.BudgetOverrideModeForever,
		},
	}

	for _, budget := range tests {
		require.NoError(t, store.CreateBudget(ctx, budget))
		got, err := store.GetBudget(ctx, budget.ID)
		require.NoError(t, err)
		assert.Equal(t, budget.OverrideAmount, got.OverrideAmount)
		assert.Equal(t, budget.OverrideMode, got.OverrideMode)
		assert.Equal(t, budget.OverrideCyclesRemaining, got.OverrideCyclesRemaining)
		assert.Equal(t, budget.OverrideCyclesTotal, got.OverrideCyclesTotal)
		if budget.OverrideAnchorReset == nil {
			assert.Nil(t, got.OverrideAnchorReset)
			continue
		}
		require.NotNil(t, got.OverrideAnchorReset)
		assert.True(t, got.OverrideAnchorReset.Equal(*budget.OverrideAnchorReset),
			"grant anchor did not round-trip: got %s, want %s", got.OverrideAnchorReset.UTC(), budget.OverrideAnchorReset.UTC())
	}
}

// TestUpdateBudgetOverridePreservesBudgetState verifies the partial update cannot clobber usage or base configuration.
func TestUpdateBudgetOverridePreservesBudgetState(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	budget := &tables.TableBudget{
		ID:            "budget-override-partial-update",
		MaxLimit:      100,
		ResetDuration: "1d",
		CurrentUsage:  40,
	}
	require.NoError(t, store.CreateBudget(ctx, budget))

	updated, err := store.UpdateBudgetOverride(ctx, budget.ID, 25, tables.BudgetOverrideModeCycles, 4, false)
	require.NoError(t, err)
	assert.Equal(t, 100.0, updated.MaxLimit)
	assert.Equal(t, "1d", updated.ResetDuration)
	assert.Equal(t, 40.0, updated.CurrentUsage)
	assert.Equal(t, 25.0, updated.OverrideAmount)
	assert.Equal(t, tables.BudgetOverrideModeCycles, updated.OverrideMode)
	assert.Equal(t, 4, updated.OverrideCyclesRemaining)
	assert.Equal(t, 4, updated.OverrideCyclesTotal)
	require.NotNil(t, updated.OverrideAnchorReset, "a finite grant must be anchored so its remaining count can be derived")

	cleared, err := store.UpdateBudgetOverride(ctx, budget.ID, 0, "", 0, false)
	require.NoError(t, err)
	assert.Equal(t, 100.0, cleared.MaxLimit)
	assert.Equal(t, 40.0, cleared.CurrentUsage)
	assert.Zero(t, cleared.OverrideAmount)
	assert.Empty(t, cleared.OverrideMode)
	assert.Zero(t, cleared.OverrideCyclesRemaining)
	assert.Zero(t, cleared.OverrideCyclesTotal)
	assert.Nil(t, cleared.OverrideAnchorReset, "clearing must drop the grant so it cannot be re-derived")
}

// TestUpdateBudgetOverrideAnchorsAtCurrentWindow verifies a rolling grant is
// anchored on the budget's CreatedAt lattice, so every node derives the same
// remaining count from it.
func TestUpdateBudgetOverrideAnchorsAtCurrentWindow(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	created := time.Now().UTC().Add(-10 * time.Hour).Truncate(time.Second)
	budget := &tables.TableBudget{
		ID:            "budget-override-rolling-anchor",
		MaxLimit:      100,
		ResetDuration: "1h",
		CreatedAt:     created,
		LastReset:     created,
	}
	require.NoError(t, store.CreateBudget(ctx, budget))

	updated, err := store.UpdateBudgetOverride(ctx, budget.ID, 25, tables.BudgetOverrideModeCycles, 2, false)
	require.NoError(t, err)
	require.NotNil(t, updated.OverrideAnchorReset)

	// The anchor must be a lattice point: an exact number of windows past the
	// budget's creation instant, not the wall clock at grant time.
	offset := updated.OverrideAnchorReset.Sub(updated.CreatedAt)
	assert.Zero(t, offset%time.Hour,
		"grant anchor is not lattice aligned: %s past CreatedAt is not a whole number of 1h windows", offset)
}

// TestUpdateBudgetOverrideAnchorsAtCalendarPeriodStart verifies a calendar-aligned
// grant is anchored on the calendar boundary rather than the rolling lattice.
func TestUpdateBudgetOverrideAnchorsAtCalendarPeriodStart(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	created := time.Now().UTC().AddDate(0, 0, -10).Truncate(time.Second)
	budget := &tables.TableBudget{
		ID:            "budget-override-calendar-anchor",
		MaxLimit:      100,
		ResetDuration: "1d",
		CreatedAt:     created,
		LastReset:     created,
	}
	require.NoError(t, store.CreateBudget(ctx, budget))

	updated, err := store.UpdateBudgetOverride(ctx, budget.ID, 25, tables.BudgetOverrideModeCycles, 2, true)
	require.NoError(t, err)
	require.NotNil(t, updated.OverrideAnchorReset)

	wantAnchor := tables.GetCalendarPeriodStart("1d", time.Now(), tables.QuarterStartNotApplicable)
	assert.True(t, updated.OverrideAnchorReset.Equal(wantAnchor),
		"calendar-aligned grant anchor should be midnight UTC today: got %s, want %s",
		updated.OverrideAnchorReset.UTC(), wantAnchor.UTC())
}

func TestGetBudgets(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create multiple budgets
	budgets := []*tables.TableBudget{
		{ID: "budget-1", MaxLimit: 100.0, ResetDuration: "1h"},
		{ID: "budget-2", MaxLimit: 200.0, ResetDuration: "1d"},
		{ID: "budget-3", MaxLimit: 300.0, ResetDuration: "1M"},
	}

	for _, b := range budgets {
		err := store.CreateBudget(ctx, b)
		require.NoError(t, err)
	}

	result, err := store.GetBudgets(ctx)
	require.NoError(t, err)
	assert.Len(t, result, 3)
}

// =============================================================================
// Rate Limit Tests
// =============================================================================

func TestCreateRateLimit(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	tokenMax := int64(100000)
	requestMax := int64(1000)
	tokenDuration := "1h"
	requestDuration := "1h"

	rateLimit := &tables.TableRateLimit{
		ID:                   "rate-limit-test",
		TokenMaxLimit:        &tokenMax,
		TokenResetDuration:   &tokenDuration,
		RequestMaxLimit:      &requestMax,
		RequestResetDuration: &requestDuration,
	}

	err := store.CreateRateLimit(ctx, rateLimit)
	require.NoError(t, err)

	result, err := store.GetRateLimit(ctx, "rate-limit-test")
	require.NoError(t, err)
	assert.Equal(t, "rate-limit-test", result.ID)
	assert.Equal(t, int64(100000), *result.TokenMaxLimit)
	assert.Equal(t, int64(1000), *result.RequestMaxLimit)
}

func TestCreateRateLimit_InvalidDuration(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	tokenMax := int64(100000)
	invalidDuration := "invalid"

	rateLimit := &tables.TableRateLimit{
		ID:                 "rate-limit-invalid",
		TokenMaxLimit:      &tokenMax,
		TokenResetDuration: &invalidDuration,
	}

	err := store.CreateRateLimit(ctx, rateLimit)
	assert.Error(t, err, "Should fail with invalid duration")
}

func TestCreateRateLimit_MissingDuration(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	tokenMax := int64(100000)

	rateLimit := &tables.TableRateLimit{
		ID:            "rate-limit-missing",
		TokenMaxLimit: &tokenMax,
		// Missing TokenResetDuration
	}

	err := store.CreateRateLimit(ctx, rateLimit)
	assert.Error(t, err, "Should fail when max limit set without duration")
}

func TestUpdateRateLimit(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	tokenMax := int64(100000)
	tokenDuration := "1h"

	rateLimit := &tables.TableRateLimit{
		ID:                 "rate-limit-update",
		TokenMaxLimit:      &tokenMax,
		TokenResetDuration: &tokenDuration,
	}
	err := store.CreateRateLimit(ctx, rateLimit)
	require.NoError(t, err)

	// Update
	newMax := int64(200000)
	rateLimit.TokenMaxLimit = &newMax
	err = store.UpdateRateLimit(ctx, rateLimit)
	require.NoError(t, err)

	result, err := store.GetRateLimit(ctx, "rate-limit-update")
	require.NoError(t, err)
	assert.Equal(t, int64(200000), *result.TokenMaxLimit)
}

// TestUpdateRateLimitPreservesRuntimeCounters is the rate-limit counterpart of
// TestUpdateBudgetPreservesRuntimeCounters: the same startup force-sync replays
// the file-shaped rate limit, and the token/request counters are runtime-owned
// for the same reason (GenerateRateLimitHash excludes them).
func TestUpdateRateLimitPreservesRuntimeCounters(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	tokenMax := int64(100000)
	tokenDuration := "1h"
	requestMax := int64(500)
	requestDuration := "1h"
	tokenLastReset := time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC)
	requestLastReset := time.Date(2026, time.August, 1, 0, 30, 0, 0, time.UTC)

	require.NoError(t, store.CreateRateLimit(ctx, &tables.TableRateLimit{
		ID:                   "rate-limit-runtime-counters",
		TokenMaxLimit:        &tokenMax,
		TokenResetDuration:   &tokenDuration,
		TokenCurrentUsage:    1234,
		TokenLastReset:       tokenLastReset,
		RequestMaxLimit:      &requestMax,
		RequestResetDuration: &requestDuration,
		RequestCurrentUsage:  56,
		RequestLastReset:     requestLastReset,
	}))

	newTokenMax := int64(200000)
	require.NoError(t, store.UpdateRateLimit(ctx, &tables.TableRateLimit{
		ID:                   "rate-limit-runtime-counters",
		TokenMaxLimit:        &newTokenMax,
		TokenResetDuration:   &tokenDuration,
		RequestMaxLimit:      &requestMax,
		RequestResetDuration: &requestDuration,
	}))

	result, err := store.GetRateLimit(ctx, "rate-limit-runtime-counters")
	require.NoError(t, err)
	require.NotNil(t, result.TokenMaxLimit)
	assert.Equal(t, int64(200000), *result.TokenMaxLimit, "configuration-owned token_max_limit must follow the file")
	assert.Equal(t, int64(1234), result.TokenCurrentUsage, "runtime-owned token_current_usage must survive a config-shaped update")
	assert.Equal(t, int64(56), result.RequestCurrentUsage, "runtime-owned request_current_usage must survive a config-shaped update")
	assert.True(t, result.TokenLastReset.Equal(tokenLastReset),
		"runtime-owned token_last_reset must survive a config-shaped update: got %s, want %s",
		result.TokenLastReset.UTC(), tokenLastReset)
	assert.True(t, result.RequestLastReset.Equal(requestLastReset),
		"runtime-owned request_last_reset must survive a config-shaped update: got %s, want %s",
		result.RequestLastReset.UTC(), requestLastReset)
}

// TestUpdateRateLimitKeepsTheStoredCachedReadFlagOnlyWhenAsked: an update marked to keep the
// stored exclude_cached_read_tokens takes the flag from the row it reads, whatever the struct
// carries, while an unmarked update (a full row, as a config.json reload passes) writes the value
// it carries, true or false.
func TestUpdateRateLimitKeepsTheStoredCachedReadFlagOnlyWhenAsked(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	tokenMax, window := int64(1000), "1h"
	require.NoError(t, store.CreateRateLimit(ctx, &tables.TableRateLimit{
		ID: "rate-limit-keep-flag", TokenMaxLimit: &tokenMax, TokenResetDuration: &window, ExcludeCachedReadTokens: true,
	}))
	stored := func() bool {
		t.Helper()
		result, err := store.GetRateLimit(ctx, "rate-limit-keep-flag")
		require.NoError(t, err)
		return result.ExcludeCachedReadTokens
	}

	newMax := int64(2000)
	update := &tables.TableRateLimit{ID: "rate-limit-keep-flag", TokenMaxLimit: &newMax, TokenResetDuration: &window, KeepStoredExcludeCachedReadTokens: true}
	require.NoError(t, store.UpdateRateLimit(ctx, update))
	assert.True(t, stored(), "a marked update keeps the stored flag over the false it carries")
	assert.True(t, update.ExcludeCachedReadTokens, "the caller's row is left holding what was saved")

	require.NoError(t, store.UpdateRateLimit(ctx, &tables.TableRateLimit{ID: "rate-limit-keep-flag", TokenMaxLimit: &newMax, TokenResetDuration: &window}))
	assert.False(t, stored(), "an unmarked update writes the false it carries")

	require.NoError(t, store.UpdateRateLimit(ctx, &tables.TableRateLimit{ID: "rate-limit-keep-flag", TokenMaxLimit: &newMax, TokenResetDuration: &window, ExcludeCachedReadTokens: true}))
	assert.True(t, stored(), "an unmarked update writes the true it carries")
}

// TestKeepStoredCachedReadFlagMarkStaysOutOfJSONHashAndDatabase: the mark that asks an update to
// keep the stored exclude_cached_read_tokens is request state only. A JSON answer or config.json
// never carries it, a body naming it cannot set it, the config hash is the same with it on or off,
// the table has no column for it, and a row read back never has it set.
func TestKeepStoredCachedReadFlagMarkStaysOutOfJSONHashAndDatabase(t *testing.T) {
	tokenMax, window := int64(1000), "1h"
	marked := tables.TableRateLimit{ID: "rate-limit-mark", TokenMaxLimit: &tokenMax, TokenResetDuration: &window, KeepStoredExcludeCachedReadTokens: true}

	encoded, err := json.Marshal(marked)
	require.NoError(t, err)
	assert.NotContains(t, strings.ToLower(string(encoded)), "keep", "the JSON of a marked row: %s", encoded)

	var decoded tables.TableRateLimit
	require.NoError(t, json.Unmarshal([]byte(`{"id":"rate-limit-mark","KeepStoredExcludeCachedReadTokens":true,"keep_stored_exclude_cached_read_tokens":true}`), &decoded))
	assert.False(t, decoded.KeepStoredExcludeCachedReadTokens, "a body cannot set the mark")

	unmarked := marked
	unmarked.KeepStoredExcludeCachedReadTokens = false
	markedHash, err := GenerateRateLimitHash(marked)
	require.NoError(t, err)
	unmarkedHash, err := GenerateRateLimitHash(unmarked)
	require.NoError(t, err)
	assert.Equal(t, unmarkedHash, markedHash, "the mark is not part of the config hash")

	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateRateLimit(ctx, &marked))
	assert.False(t, store.DB().Migrator().HasColumn(&tables.TableRateLimit{}, "keep_stored_exclude_cached_read_tokens"), "no column holds the mark")
	assert.False(t, store.DB().Migrator().HasColumn(&tables.TableRateLimit{}, "KeepStoredExcludeCachedReadTokens"), "no column holds the mark")
	require.NoError(t, store.UpdateRateLimit(ctx, &tables.TableRateLimit{ID: "rate-limit-mark", TokenMaxLimit: &tokenMax, TokenResetDuration: &window, KeepStoredExcludeCachedReadTokens: true}))
	read, err := store.GetRateLimit(ctx, "rate-limit-mark")
	require.NoError(t, err)
	assert.False(t, read.KeepStoredExcludeCachedReadTokens, "a row read back is unmarked")
}

// =============================================================================
// Virtual Key Tests
// =============================================================================

// TestGetVirtualKeysPaginated_AssignmentFilters covers how the customer / team /
// user filters compose. A virtual key is assigned to at most one of the three, so
// supplying several ORs them rather than narrowing to nothing.
//
// UserID is unresolvable in the OSS build — the VK↔user link lives in an
// enterprise-only table — so it contributes a never-true disjunct here: a
// user-only filter matches nothing instead of silently returning every key. It
// deliberately does NOT suppress a customer/team disjunct supplied alongside it;
// those are still resolvable, and dropping them would diverge from the enterprise
// store, which returns exactly that union.
func TestGetVirtualKeysPaginated_AssignmentFilters(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	createTestEntity(t, store, tables.EntityTypeCustomer, "cust-1", "Customer One")
	createTestEntity(t, store, tables.EntityTypeTeam, "team-1", "Team One")

	custType, custID := ownerPair(tables.EntityTypeCustomer, "cust-1")
	teamType, teamID := ownerPair(tables.EntityTypeTeam, "team-1")
	seed := []*tables.TableVirtualKey{
		{ID: "vk-cust", Name: "Customer Key", Value: *schemas.NewSecretVar("vk-cust-val"), IsActive: schemas.Ptr(true), OwnerType: custType, OwnerID: custID},
		{ID: "vk-team", Name: "Team Key", Value: *schemas.NewSecretVar("vk-team-val"), IsActive: schemas.Ptr(true), OwnerType: teamType, OwnerID: teamID},
		{ID: "vk-none", Name: "Unassigned Key", Value: *schemas.NewSecretVar("vk-none-val"), IsActive: schemas.Ptr(true)},
	}
	for _, vk := range seed {
		require.NoError(t, store.CreateVirtualKey(ctx, vk))
	}

	tests := []struct {
		name    string
		params  VirtualKeyQueryParams
		wantIDs []string
	}{
		{
			name:    "no filters returns every key",
			params:  VirtualKeyQueryParams{},
			wantIDs: []string{"vk-cust", "vk-none", "vk-team"},
		},
		{
			name:    "customer only",
			params:  VirtualKeyQueryParams{Owners: []OwnerRef{OwnerRef{Type: tables.EntityTypeCustomer, ID: "cust-1"}}},
			wantIDs: []string{"vk-cust"},
		},
		{
			name:    "team only",
			params:  VirtualKeyQueryParams{Owners: []OwnerRef{OwnerRef{Type: tables.EntityTypeTeam, ID: "team-1"}}},
			wantIDs: []string{"vk-team"},
		},
		{
			name:    "customer or team",
			params:  VirtualKeyQueryParams{Owners: []OwnerRef{OwnerRef{Type: tables.EntityTypeCustomer, ID: "cust-1"}, OwnerRef{Type: tables.EntityTypeTeam, ID: "team-1"}}},
			wantIDs: []string{"vk-cust", "vk-team"},
		},
		{
			// Fail closed: OSS cannot resolve the assignment, so it matches nothing
			// rather than falling through to an unfiltered list.
			name:    "user only matches nothing in OSS",
			params:  VirtualKeyQueryParams{UserID: "user-1"},
			wantIDs: nil,
		},
		{
			name:    "user plus customer keeps the resolvable customer disjunct",
			params:  VirtualKeyQueryParams{UserID: "user-1", Owners: []OwnerRef{OwnerRef{Type: tables.EntityTypeCustomer, ID: "cust-1"}}},
			wantIDs: []string{"vk-cust"},
		},
		{
			name:    "user plus team keeps the resolvable team disjunct",
			params:  VirtualKeyQueryParams{UserID: "user-1", Owners: []OwnerRef{OwnerRef{Type: tables.EntityTypeTeam, ID: "team-1"}}},
			wantIDs: []string{"vk-team"},
		},
		{
			name:    "user plus customer and team keeps both resolvable disjuncts",
			params:  VirtualKeyQueryParams{UserID: "user-1", Owners: []OwnerRef{OwnerRef{Type: tables.EntityTypeCustomer, ID: "cust-1"}, OwnerRef{Type: tables.EntityTypeTeam, ID: "team-1"}}},
			wantIDs: []string{"vk-cust", "vk-team"},
		},
		{
			name:    "user filter never widens a non-matching search",
			params:  VirtualKeyQueryParams{UserID: "user-1", Search: "Unassigned"},
			wantIDs: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vks, totalCount, err := store.GetVirtualKeysPaginated(ctx, tt.params)
			require.NoError(t, err)

			gotIDs := make([]string, 0, len(vks))
			for _, vk := range vks {
				gotIDs = append(gotIDs, vk.ID)
			}
			sort.Strings(gotIDs)
			assert.Equal(t, tt.wantIDs, nonEmptyIDs(gotIDs))
			// The count drives pagination, so it must agree with the page contents.
			assert.Equal(t, int64(len(tt.wantIDs)), totalCount)
		})
	}
}

// TestGetVirtualKeysPaginated_Search covers the fields a search term matches. The
// search box is the only free-text affordance on the virtual keys page, so it
// matches everything the "Assigned To" column can display - the key's own name,
// its team, and its customer - rather than the name alone. (The assigned user is
// the enterprise store's addition; the link table does not exist here.)
func TestGetVirtualKeysPaginated_Search(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	createTestEntity(t, store, tables.EntityTypeCustomer, "cust-1", "Acme Corp")
	createTestEntity(t, store, tables.EntityTypeTeam, "team-1", "Platform Squad")

	custType, custID := ownerPair(tables.EntityTypeCustomer, "cust-1")
	teamType, teamID := ownerPair(tables.EntityTypeTeam, "team-1")
	seed := []*tables.TableVirtualKey{
		{ID: "vk-cust", Name: "billing key", Value: *schemas.NewSecretVar("vk-cust-val"), IsActive: schemas.Ptr(true), OwnerType: custType, OwnerID: custID},
		{ID: "vk-team", Name: "ingest key", Value: *schemas.NewSecretVar("vk-team-val"), IsActive: schemas.Ptr(true), OwnerType: teamType, OwnerID: teamID},
		{ID: "vk-none", Name: "Platform scratch", Value: *schemas.NewSecretVar("vk-none-val"), IsActive: schemas.Ptr(true)},
	}
	for _, vk := range seed {
		require.NoError(t, store.CreateVirtualKey(ctx, vk))
	}

	tests := []struct {
		name    string
		search  string
		wantIDs []string
	}{
		{name: "matches the key name", search: "billing", wantIDs: []string{"vk-cust"}},
		{name: "matches the key name case-insensitively", search: "BILLING", wantIDs: []string{"vk-cust"}},
		{name: "matches the customer name", search: "acme", wantIDs: []string{"vk-cust"}},
		{name: "matches the team name", search: "squad", wantIDs: []string{"vk-team"}},
		{
			// One term can hit a key by its own name and another by its team, and
			// both belong in the results.
			name:    "unions matches across fields",
			search:  "platform",
			wantIDs: []string{"vk-none", "vk-team"},
		},
		{name: "matches nothing when no field contains the term", search: "nonexistent", wantIDs: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vks, totalCount, err := store.GetVirtualKeysPaginated(ctx, VirtualKeyQueryParams{Search: tt.search})
			require.NoError(t, err)

			gotIDs := make([]string, 0, len(vks))
			for _, vk := range vks {
				gotIDs = append(gotIDs, vk.ID)
			}
			sort.Strings(gotIDs)
			assert.Equal(t, tt.wantIDs, nonEmptyIDs(gotIDs))
			assert.Equal(t, int64(len(tt.wantIDs)), totalCount)
		})
	}
}

// A search must not widen an assignment filter: the two narrow together.
func TestGetVirtualKeysPaginated_SearchWithAssignmentFilter(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	createTestEntity(t, store, tables.EntityTypeTeam, "team-1", "Platform Squad")
	teamType, teamID := ownerPair(tables.EntityTypeTeam, "team-1")
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
		ID: "vk-team", Name: "ingest key", Value: *schemas.NewSecretVar("vk-team-val"), IsActive: schemas.Ptr(true), OwnerType: teamType, OwnerID: teamID,
	}))
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
		ID: "vk-none", Name: "ingest scratch", Value: *schemas.NewSecretVar("vk-none-val"), IsActive: schemas.Ptr(true),
	}))

	vks, totalCount, err := store.GetVirtualKeysPaginated(ctx, VirtualKeyQueryParams{Search: "ingest", Owners: []OwnerRef{OwnerRef{Type: tables.EntityTypeTeam, ID: "team-1"}}})
	require.NoError(t, err)
	require.Len(t, vks, 1)
	assert.Equal(t, "vk-team", vks[0].ID)
	assert.Equal(t, int64(1), totalCount)
}

// seedBuiltInEntityTypes creates the team and customer entity types the add_entity_tables
// migration seeds, for stores built by AutoMigrate.
func seedBuiltInEntityTypes(t *testing.T, store *RDBConfigStore) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.UpsertEntityType(ctx, &tables.TableEntityType{
		Slug: tables.EntityTypeTeam, Name: "Team", Attachment: tables.EntityAttachmentUsers, BuiltIn: true,
	}))
	require.NoError(t, store.UpsertEntityType(ctx, &tables.TableEntityType{
		Slug: tables.EntityTypeCustomer, Name: "Customer", Attachment: tables.EntityAttachmentEntities,
		ParsedMemberTypes: []string{tables.EntityTypeTeam}, BuiltIn: true, DisplayOrder: 100,
	}))
}

// createTestEntity seeds the built-in entity types and creates one record of entityType.
func createTestEntity(t *testing.T, store *RDBConfigStore, entityType, id, name string) *tables.TableEntity {
	t.Helper()
	seedBuiltInEntityTypes(t, store)
	entity := &tables.TableEntity{EntityType: entityType, ID: id, Name: name}
	require.NoError(t, store.CreateEntity(context.Background(), entity))
	return entity
}

// ownerPair returns an owner pair for a record, as the owner columns store it.
func ownerPair(ownerType, ownerID string) (*string, *string) {
	return &ownerType, &ownerID
}

// nonEmptyIDs normalizes an empty slice to nil so table cases can express
// "matches nothing" as a nil wantIDs.
func nonEmptyIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	return ids
}

func TestCreateVirtualKey(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-test",
		Name:     "Test Virtual Key",
		Value:    *schemas.NewSecretVar("vk-test-value-123"),
		IsActive: schemas.Ptr(true),
	}

	err := store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	result, err := store.GetVirtualKey(ctx, "vk-test")
	require.NoError(t, err)
	assert.Equal(t, "vk-test", result.ID)
	assert.Equal(t, "Test Virtual Key", result.Name)
	assert.Equal(t, "vk-test-value-123", result.Value.Val)
	assert.True(t, result.IsActiveValue())
}

func TestCreateVirtualKey_WithBudgetAndRateLimit(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create budget first
	budget := &tables.TableBudget{
		ID:            "budget-for-vk",
		MaxLimit:      100.0,
		ResetDuration: "1M",
	}
	err := store.CreateBudget(ctx, budget)
	require.NoError(t, err)

	// Create rate limit
	tokenMax := int64(100000)
	tokenDuration := "1h"
	rateLimit := &tables.TableRateLimit{
		ID:                 "rate-limit-for-vk",
		TokenMaxLimit:      &tokenMax,
		TokenResetDuration: &tokenDuration,
	}
	err = store.CreateRateLimit(ctx, rateLimit)
	require.NoError(t, err)

	// Create virtual key with references
	rateLimitID := "rate-limit-for-vk"
	vkID := "vk-with-refs"
	vk := &tables.TableVirtualKey{
		ID:          vkID,
		Name:        "VK With References",
		Value:       *schemas.NewSecretVar("vk-refs-value"),
		IsActive:    schemas.Ptr(true),
		RateLimitID: &rateLimitID,
	}

	err = store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	// Link the existing budget to the VK via FK
	budget.VirtualKeyID = &vkID
	err = store.UpdateBudget(ctx, budget)
	require.NoError(t, err)

	result, err := store.GetVirtualKey(ctx, "vk-with-refs")
	require.NoError(t, err)
	assert.Len(t, result.Budgets, 1)
	assert.Equal(t, "budget-for-vk", result.Budgets[0].ID)
	assert.NotNil(t, result.RateLimitID)
	assert.Equal(t, "rate-limit-for-vk", *result.RateLimitID)
}

func TestCreateVirtualKey_DuplicateName(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk1 := &tables.TableVirtualKey{
		ID:       "vk-1",
		Name:     "Same Name",
		Value:    *schemas.NewSecretVar("vk-value-1"),
		IsActive: schemas.Ptr(true),
	}
	err := store.CreateVirtualKey(ctx, vk1)
	require.NoError(t, err)

	vk2 := &tables.TableVirtualKey{
		ID:       "vk-2",
		Name:     "Same Name", // Duplicate name
		Value:    *schemas.NewSecretVar("vk-value-2"),
		IsActive: schemas.Ptr(true),
	}
	err = store.CreateVirtualKey(ctx, vk2)
	assert.Error(t, err, "Should fail with duplicate name")
}

func TestGetVirtualKeyByValue(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-lookup",
		Name:     "Lookup Key",
		Value:    *schemas.NewSecretVar("vk-unique-value-xyz"),
		IsActive: schemas.Ptr(true),
	}
	err := store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	result, err := store.GetVirtualKeyByValue(ctx, "vk-unique-value-xyz")
	require.NoError(t, err)
	assert.Equal(t, "vk-lookup", result.ID)
}

func TestUpdateVirtualKeyOmittedIsActive(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	vk := &tables.TableVirtualKey{ID: "vk-active", Name: "active", Value: *schemas.NewSecretVar("vk-active-value")}
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	assert.Equal(t, schemas.Ptr(true), vk.IsActive)

	for _, tc := range []struct {
		stored *bool
		want   bool
	}{{schemas.Ptr(false), false}, {nil, true}} {
		require.NoError(t, store.DB().Model(vk).UpdateColumn("is_active", tc.stored).Error)
		existing, err := store.GetVirtualKey(ctx, vk.ID)
		require.NoError(t, err)
		assert.Equal(t, tc.stored, existing.IsActive)
		existing.IsActive = nil
		require.NoError(t, store.UpdateVirtualKey(ctx, existing))
		assert.Equal(t, &tc.want, existing.IsActive)
		persisted, err := store.GetVirtualKey(ctx, vk.ID)
		require.NoError(t, err)
		assert.Equal(t, &tc.want, persisted.IsActive)
	}
}

func TestUpdateVirtualKey(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-update",
		Name:     "Original Name",
		Value:    *schemas.NewSecretVar("vk-update-value"),
		IsActive: schemas.Ptr(true),
	}
	err := store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	// Update
	vk.Name = "Updated Name"
	vk.IsActive = schemas.Ptr(false)
	err = store.UpdateVirtualKey(ctx, vk)
	require.NoError(t, err)

	result, err := store.GetVirtualKey(ctx, "vk-update")
	require.NoError(t, err)
	assert.Equal(t, "Updated Name", result.Name)
	assert.False(t, result.IsActiveValue())

	// Content logging is tri-state and every state must survive an update: the update path names
	// its columns explicitly, so a column left off that list is silently never written.
	vk.DisableContentLogging = new(true)
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	result, err = store.GetVirtualKey(ctx, "vk-update")
	require.NoError(t, err)
	require.NotNil(t, result.DisableContentLogging, "forcing content off must persist")
	assert.True(t, *result.DisableContentLogging)

	vk.DisableContentLogging = new(false)
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	result, err = store.GetVirtualKey(ctx, "vk-update")
	require.NoError(t, err)
	require.NotNil(t, result.DisableContentLogging, "forcing content on must persist")
	assert.False(t, *result.DisableContentLogging)

	vk.DisableContentLogging = nil
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	result, err = store.GetVirtualKey(ctx, "vk-update")
	require.NoError(t, err)
	assert.Nil(t, result.DisableContentLogging, "clearing the override must write NULL, back to inherit")
}

// TestUpdateVirtualKey_PersistsOwnerPair verifies an update writes the owner pair, so assigning an
// existing key to a business unit sticks and moving it elsewhere clears it.
func TestUpdateVirtualKey_PersistsOwnerPair(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-bu-owner",
		Name:     "BU Owner",
		Value:    *schemas.NewSecretVar("vk-bu-owner-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	vk.OwnerType, vk.OwnerID = ownerPair("business_unit", "bu-1")
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	result, err := store.GetVirtualKey(ctx, "vk-bu-owner")
	require.NoError(t, err)
	assert.True(t, result.OwnerIs("business_unit", "bu-1"), "assigning a business unit must persist")

	vk.OwnerType, vk.OwnerID = nil, nil
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	result, err = store.GetVirtualKey(ctx, "vk-bu-owner")
	require.NoError(t, err)
	assert.Nil(t, result.OwnerType, "clearing the owner must write NULL")
	assert.Nil(t, result.OwnerID, "clearing the owner must write NULL")
}

// TestUpdateVirtualKey_KeepsAUserOwnerTheUpdateDoesNotName verifies an update that names no owner leaves a
// key with the user who owns it, and one that names a record moves the key to the record.
func TestUpdateVirtualKey_KeepsAUserOwnerTheUpdateDoesNotName(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	vk := &tables.TableVirtualKey{ID: "vk-user-owner", Name: "User Owner", Value: *schemas.NewSecretVar("vk-user-owner-value"), IsActive: schemas.Ptr(true)}
	vk.OwnerType, vk.OwnerID = ownerPair("user", "user-1")
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	vk.Name, vk.OwnerType, vk.OwnerID = "Renamed", nil, nil
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	result, err := store.GetVirtualKey(ctx, "vk-user-owner")
	require.NoError(t, err)
	assert.Equal(t, "Renamed", result.Name)
	assert.True(t, result.OwnerIs("user", "user-1"), "the key stays the user's")

	vk.OwnerType, vk.OwnerID = ownerPair("business_unit", "bu-1")
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	result, err = store.GetVirtualKey(ctx, "vk-user-owner")
	require.NoError(t, err)
	assert.True(t, result.OwnerIs("business_unit", "bu-1"), "a named owner replaces the user")
}

// TestVirtualKeyMetadata_PersistsThroughCreateAndUpdate pins the metadata round trip: create
// stores it, update replaces it (the update path names its columns, so a missing "metadata" would
// silently drop the change), an empty map clears it to NULL, and invalid metadata is refused.
func TestVirtualKeyMetadata_PersistsThroughCreateAndUpdate(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-metadata",
		Name:     "Metadata",
		Value:    *schemas.NewSecretVar("vk-metadata-value"),
		Metadata: map[string]string{"cost_center": "cc-42", "owner": "team-a@example.com"},
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	result, err := store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"cost_center": "cc-42", "owner": "team-a@example.com"}, result.Metadata)

	vk.Metadata = map[string]string{"cost_center": "cc-7"}
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	result, err = store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"cost_center": "cc-7"}, result.Metadata, "an update must replace the metadata")

	// An update that does not set metadata (nil), such as a config.json sync of an entry without a
	// metadata field, keeps what is stored; only an explicit empty map clears it.
	vk.Metadata = nil
	vk.Description = "edited elsewhere"
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	result, err = store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"cost_center": "cc-7"}, result.Metadata, "a nil metadata must keep the stored value")
	assert.Equal(t, "edited elsewhere", result.Description)

	vk.Metadata = map[string]string{}
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	var raw *string
	require.NoError(t, store.DB().Table("governance_virtual_keys").Select("metadata").Where("id = ?", vk.ID).Scan(&raw).Error)
	assert.Nil(t, raw, "clearing the metadata must write NULL, not an empty object")
	result, err = store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Empty(t, result.Metadata)

	vk.Metadata = map[string]string{"bad key": "x"}
	require.ErrorContains(t, store.UpdateVirtualKey(ctx, vk), "invalid metadata key")
	bad := &tables.TableVirtualKey{ID: "vk-metadata-bad", Name: "Bad", Value: *schemas.NewSecretVar("vk-metadata-bad-value"), Metadata: map[string]string{"bifrost_alb_provider": "x"}}
	require.ErrorContains(t, store.CreateVirtualKey(ctx, bad), "reserved")
}

func TestUpdateVirtualKey_PreservesRotationStateOnPlainUpdate(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-grace",
		Name:     "Grace Key",
		Value:    *schemas.NewSecretVar("vk-old-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	// Rotation: RotatedAt set makes the grace-period fields authoritative.
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	vk.Value = *schemas.NewSecretVar("vk-new-value")
	vk.PreviousValue = *schemas.NewSecretVar("vk-old-value")
	vk.PreviousValueExpiresAt = &exp
	vk.RotatedAt = &now
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))

	stored, err := store.GetVirtualKey(ctx, "vk-grace")
	require.NoError(t, err)
	assert.Equal(t, "vk-new-value", stored.Value.GetValue())
	assert.Equal(t, "vk-old-value", stored.PreviousValue.GetValue())
	assert.NotEmpty(t, stored.PreviousValueHash)
	require.NotNil(t, stored.PreviousValueExpiresAt)
	require.NotNil(t, stored.RotatedAt)
	assert.True(t, stored.HasActivePreviousValue(now))

	// Plain update (RotatedAt nil) must not wipe the in-flight grace window.
	plain := &tables.TableVirtualKey{
		ID:       "vk-grace",
		Name:     "Grace Key Renamed",
		Value:    *schemas.NewSecretVar("vk-new-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.UpdateVirtualKey(ctx, plain))

	stored, err = store.GetVirtualKey(ctx, "vk-grace")
	require.NoError(t, err)
	assert.Equal(t, "Grace Key Renamed", stored.Name)
	assert.Equal(t, "vk-old-value", stored.PreviousValue.GetValue())
	require.NotNil(t, stored.PreviousValueExpiresAt)
	require.NotNil(t, stored.RotatedAt)
}

func TestUpdateVirtualKey_RotationWithoutCooldownClearsPreviousValue(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-nograce",
		Name:     "No Grace Key",
		Value:    *schemas.NewSecretVar("vk-first-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	// First rotation with a grace window.
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	vk.Value = *schemas.NewSecretVar("vk-second-value")
	vk.PreviousValue = *schemas.NewSecretVar("vk-first-value")
	vk.PreviousValueExpiresAt = &exp
	vk.RotatedAt = &now
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))

	// Second rotation with cooldown disabled clears the grace state.
	later := now.Add(time.Minute)
	second := &tables.TableVirtualKey{
		ID:        "vk-nograce",
		Name:      "No Grace Key",
		Value:     *schemas.NewSecretVar("vk-third-value"),
		IsActive:  schemas.Ptr(true),
		RotatedAt: &later,
	}
	second.ClearPreviousValue()
	require.NoError(t, store.UpdateVirtualKey(ctx, second))

	stored, err := store.GetVirtualKey(ctx, "vk-nograce")
	require.NoError(t, err)
	assert.Equal(t, "vk-third-value", stored.Value.GetValue())
	assert.False(t, stored.PreviousValue.IsSet())
	assert.Empty(t, stored.PreviousValueHash)
	assert.Nil(t, stored.PreviousValueExpiresAt)
	assert.False(t, stored.HasActivePreviousValue(later))
}

func TestUpdateVirtualKey_UnresolvablePreviousValueRejected(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-badprev",
		Name:     "Bad Prev Key",
		Value:    *schemas.NewSecretVar("vk-current-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	// A set-but-unresolvable PreviousValue must fail the save, mirroring the
	// Value validation: persisting it would leave an empty hash that
	// grace-period authentication can never match.
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	vk.Value = *schemas.NewSecretVar("vk-rotated-value")
	vk.PreviousValue = *schemas.NewSecretVar("env.BIFROST_TEST_UNSET_PREVIOUS_VALUE")
	vk.PreviousValueExpiresAt = &exp
	vk.RotatedAt = &now
	err := store.UpdateVirtualKey(ctx, vk)
	require.Error(t, err, "unresolvable previous value must not persist")
	assert.Contains(t, err.Error(), "could not be resolved")
}

// TestRotateVirtualKeyValue_WritesOnlyRotationColumns: the rotation write takes the row as
// stored, not a copy the caller read earlier, so fields changed since then are kept; the
// retired value is the stored one, kept for the cooldown or dropped without one.
func TestRotateVirtualKeyValue_WritesOnlyRotationColumns(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
		ID:          "vk-rotate",
		Name:        "Rotate Key",
		Description: "before",
		Value:       *schemas.NewSecretVar("vk-first-value"),
		IsActive:    schemas.Ptr(true),
	}))
	edited, err := store.GetVirtualKey(ctx, "vk-rotate")
	require.NoError(t, err)
	edited.IsActive = schemas.Ptr(false)
	edited.Description = "switched off"
	edited.Metadata = map[string]string{"team": "platform"}
	require.NoError(t, store.UpdateVirtualKey(ctx, edited))

	before := time.Now().UTC()
	rotated, err := store.RotateVirtualKeyValue(ctx, "vk-rotate", "vk-second-value", 5*time.Minute)
	require.NoError(t, err)
	assert.Equal(t, "vk-second-value", rotated.Value.GetValue(), "the returned row carries the plain value")
	assert.Equal(t, "vk-first-value", rotated.PreviousValue.GetValue())

	stored, err := store.GetVirtualKey(ctx, "vk-rotate")
	require.NoError(t, err)
	assert.Equal(t, "vk-second-value", stored.Value.GetValue())
	assert.Equal(t, rotated.ValueHash, stored.ValueHash)
	assert.Equal(t, "vk-first-value", stored.PreviousValue.GetValue())
	assert.NotEmpty(t, stored.PreviousValueHash)
	require.NotNil(t, stored.RotatedAt)
	require.NotNil(t, stored.PreviousValueExpiresAt)
	assert.True(t, stored.HasActivePreviousValue(before))
	assert.False(t, stored.HasActivePreviousValue(before.Add(6*time.Minute)))
	assert.False(t, stored.IsActiveValue(), "rotation must not write is_active")
	assert.Equal(t, "switched off", stored.Description)
	assert.Equal(t, "Rotate Key", stored.Name)
	assert.Equal(t, map[string]string{"team": "platform"}, stored.Metadata)

	// Without a cooldown the grace state is cleared, and nothing else changes.
	_, err = store.RotateVirtualKeyValue(ctx, "vk-rotate", "vk-third-value", 0)
	require.NoError(t, err)
	stored, err = store.GetVirtualKey(ctx, "vk-rotate")
	require.NoError(t, err)
	assert.Equal(t, "vk-third-value", stored.Value.GetValue())
	assert.False(t, stored.PreviousValue.IsSet())
	assert.Empty(t, stored.PreviousValueHash)
	assert.Nil(t, stored.PreviousValueExpiresAt)
	require.NotNil(t, stored.RotatedAt)
	assert.False(t, stored.IsActiveValue())
	assert.Equal(t, map[string]string{"team": "platform"}, stored.Metadata)

	_, err = store.RotateVirtualKeyValue(ctx, "vk-rotate", "vk-third-value", 0)
	require.Error(t, err, "rotating to the current value is refused")
	_, err = store.RotateVirtualKeyValue(ctx, "vk-missing", "vk-any-value", 0)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestVirtualKeyHasActivePreviousValue(t *testing.T) {
	now := time.Now().UTC()
	past := now.Add(-time.Minute)
	future := now.Add(time.Minute)

	vk := &tables.TableVirtualKey{}
	assert.False(t, vk.HasActivePreviousValue(now), "no previous value")

	vk.PreviousValue = *schemas.NewSecretVar("vk-prev")
	assert.False(t, vk.HasActivePreviousValue(now), "no expiry set")

	vk.PreviousValueExpiresAt = &future
	assert.True(t, vk.HasActivePreviousValue(now), "inside grace window")
	assert.False(t, vk.HasActivePreviousValue(future), "now == expiry is expired")

	vk.PreviousValueExpiresAt = &past
	assert.False(t, vk.HasActivePreviousValue(now), "past expiry")
}

// rotateTestVirtualKey simulates a value rotation with a grace window the way
// rotateVirtualKeyByID does: new current value, old value retired with an expiry.
// oldValue must be the plaintext the key was created with: the struct's Value is
// encrypted in place by BeforeSave, so it cannot be read back after create.
func rotateTestVirtualKey(t *testing.T, store *RDBConfigStore, vk *tables.TableVirtualKey, oldValue, newValue string, expiresAt time.Time) {
	t.Helper()
	now := time.Now().UTC()
	vk.Value = *schemas.NewSecretVar(newValue)
	vk.PreviousValue = *schemas.NewSecretVar(oldValue)
	vk.PreviousValueExpiresAt = &expiresAt
	vk.RotatedAt = &now
	require.NoError(t, store.UpdateVirtualKey(context.Background(), vk))
}

func TestGetVirtualKeyByValue_GraceValueWithinWindow(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-grace-lookup",
		Name:     "Grace Lookup Key",
		Value:    *schemas.NewSecretVar("vk-grace-old-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	rotateTestVirtualKey(t, store, vk, "vk-grace-old-value", "vk-grace-new-value", time.Now().UTC().Add(5*time.Minute))

	byOld, err := store.GetVirtualKeyByValue(ctx, "vk-grace-old-value")
	require.NoError(t, err, "grace value inside the window must resolve")
	assert.Equal(t, "vk-grace-lookup", byOld.ID)

	byNew, err := store.GetVirtualKeyByValue(ctx, "vk-grace-new-value")
	require.NoError(t, err, "current value must keep resolving")
	assert.Equal(t, "vk-grace-lookup", byNew.ID)
}

func TestGetVirtualKeyByValue_GraceValueExpired(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-grace-expired",
		Name:     "Expired Grace Key",
		Value:    *schemas.NewSecretVar("vk-expired-old-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	rotateTestVirtualKey(t, store, vk, "vk-expired-old-value", "vk-expired-new-value", time.Now().UTC().Add(-time.Minute))

	_, err := store.GetVirtualKeyByValue(ctx, "vk-expired-old-value")
	require.ErrorIs(t, err, ErrNotFound, "expired grace value must not resolve")

	byNew, err := store.GetVirtualKeyByValue(ctx, "vk-expired-new-value")
	require.NoError(t, err)
	assert.Equal(t, "vk-grace-expired", byNew.ID)
}

func TestGetVirtualKeyByValue_UnknownValueStillNotFound(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-known",
		Name:     "Known Key",
		Value:    *schemas.NewSecretVar("vk-known-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	_, err := store.GetVirtualKeyByValue(ctx, "vk-never-issued")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestGetVirtualKeyByValue_CurrentValueWinsOverOtherVKsGraceValue(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// VK-A rotates away from the shared value; the value stays alive in A's
	// grace window.
	vkA := &tables.TableVirtualKey{
		ID:       "vk-shared-a",
		Name:     "Shared A",
		Value:    *schemas.NewSecretVar("vk-shared-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vkA))
	rotateTestVirtualKey(t, store, vkA, "vk-shared-value", "vk-shared-a-new", time.Now().UTC().Add(5*time.Minute))

	// VK-B claims the same value as its current value (the previous-value hash
	// index is intentionally non-unique, so this is legal).
	vkB := &tables.TableVirtualKey{
		ID:       "vk-shared-b",
		Name:     "Shared B",
		Value:    *schemas.NewSecretVar("vk-shared-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vkB))

	got, err := store.GetVirtualKeyByValue(ctx, "vk-shared-value")
	require.NoError(t, err)
	assert.Equal(t, "vk-shared-b", got.ID, "a live current value must beat another VK's grace value")
}

// TestGetVirtualKeyByValue_ZeroCooldownRotationRevokesActiveGraceValue covers
// the revocation path: a VK carrying a live grace value is rotated again while
// the cooldown is disabled, so both retired values must stop resolving at once.
// Without the clear, the stale previous_value_hash row would keep authenticating
// until its original expiry.
func TestGetVirtualKeyByValue_ZeroCooldownRotationRevokesActiveGraceValue(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-revoke-now",
		Name:     "Revoke Now Key",
		Value:    *schemas.NewSecretVar("vk-revoke-first"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	// First rotation with a long cooldown: the first value is live in its window.
	rotateTestVirtualKey(t, store, vk, "vk-revoke-first", "vk-revoke-second", time.Now().UTC().Add(30*time.Minute))
	found, err := store.GetVirtualKeyByValue(ctx, "vk-revoke-first")
	require.NoError(t, err, "grace value must resolve before the zero-cooldown rotation")
	assert.Equal(t, "vk-revoke-now", found.ID)

	// Second rotation with the cooldown disabled: mirrors rotateVirtualKeyByID's
	// else-branch, which calls ClearPreviousValue instead of retiring the value.
	now := time.Now().UTC()
	second := &tables.TableVirtualKey{
		ID:        "vk-revoke-now",
		Name:      "Revoke Now Key",
		Value:     *schemas.NewSecretVar("vk-revoke-third"),
		IsActive:  schemas.Ptr(true),
		RotatedAt: &now,
	}
	second.ClearPreviousValue()
	require.NoError(t, store.UpdateVirtualKey(ctx, second))

	_, err = store.GetVirtualKeyByValue(ctx, "vk-revoke-first")
	require.ErrorIs(t, err, ErrNotFound, "the older retired value must be revoked immediately")
	_, err = store.GetVirtualKeyByValue(ctx, "vk-revoke-second")
	require.ErrorIs(t, err, ErrNotFound, "the just-retired value must be revoked immediately")

	current, err := store.GetVirtualKeyByValue(ctx, "vk-revoke-third")
	require.NoError(t, err, "the current value must keep working")
	assert.Equal(t, "vk-revoke-now", current.ID)

	stored, err := store.GetVirtualKey(ctx, "vk-revoke-now")
	require.NoError(t, err)
	assert.Empty(t, stored.PreviousValueHash, "the retired hash must not linger in the row")
	assert.Nil(t, stored.PreviousValueExpiresAt)
}

func TestGetVirtualKeyQuotaByValue_GraceValueWithinWindow(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-quota-grace",
		Name:     "Quota Grace Key",
		Value:    *schemas.NewSecretVar("vk-quota-old-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{
		ID:            "budget-quota-grace",
		MaxLimit:      10,
		ResetDuration: "1h",
		VirtualKeyID:  schemas.Ptr("vk-quota-grace"),
	}))
	rotateTestVirtualKey(t, store, vk, "vk-quota-old-value", "vk-quota-new-value", time.Now().UTC().Add(5*time.Minute))

	got, err := store.GetVirtualKeyQuotaByValue(ctx, "vk-quota-old-value")
	require.NoError(t, err, "grace value inside the window must resolve quota")
	assert.Equal(t, "vk-quota-grace", got.ID)
	require.Len(t, got.Budgets, 1, "budgets must be preloaded for grace lookups")
	assert.Equal(t, "budget-quota-grace", got.Budgets[0].ID)
}

func TestGetVirtualKeyQuotaByValue_GraceValueExpired(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-quota-expired",
		Name:     "Quota Expired Key",
		Value:    *schemas.NewSecretVar("vk-quota-exp-old"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	rotateTestVirtualKey(t, store, vk, "vk-quota-exp-old", "vk-quota-exp-new", time.Now().UTC().Add(-time.Minute))

	_, err := store.GetVirtualKeyQuotaByValue(ctx, "vk-quota-exp-old")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestDeleteVirtualKey(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-delete",
		Name:     "Delete Me",
		Value:    *schemas.NewSecretVar("vk-delete-value"),
		IsActive: schemas.Ptr(true),
	}
	err := store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	err = store.DeleteVirtualKey(ctx, "vk-delete")
	require.NoError(t, err)

	_, err = store.GetVirtualKey(ctx, "vk-delete")
	assert.Error(t, err, "Should not find deleted virtual key")
}

// Warp's settings name a virtual key its model calls present for a caller with no
// identity of their own. Like every other reference to a key, it must not outlive
// the key: left behind, every such caller's Warp turn was refused with "Warp's
// virtual key no longer exists" until an administrator noticed and chose another.
// Deleting the key clears it, and leaves a setting naming a different key alone.
func TestDeleteVirtualKey_ClearsWarpVirtualKey(t *testing.T) {
	store := setupRDBTestStore(t)
	require.NoError(t, store.DB().AutoMigrate(&tables.TableWarpConfig{}))
	ctx := context.Background()

	for _, id := range []string{"vk-warp", "vk-other"} {
		require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
			ID: id, Name: id, Value: *schemas.NewSecretVar(id + "-value"), IsActive: schemas.Ptr(true),
		}))
	}
	require.NoError(t, store.UpsertWarpConfig(ctx, &tables.TableWarpConfig{Enabled: true, Provider: "openai", Model: "gpt-4o", VirtualKeyID: "vk-warp"}))

	require.NoError(t, store.DeleteVirtualKey(ctx, "vk-other"))
	config, err := store.GetWarpConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, "vk-warp", config.VirtualKeyID, "deleting another key leaves Warp's alone")

	require.NoError(t, store.DeleteVirtualKey(ctx, "vk-warp"))
	config, err = store.GetWarpConfig(ctx)
	require.NoError(t, err)
	assert.Empty(t, config.VirtualKeyID, "Warp must not keep naming a deleted key")
	assert.Equal(t, "gpt-4o", config.Model, "only the reference is cleared")
}

func TestDeleteVirtualKey_RevokesInboundVKGrants(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-grant",
		Name:     "Grant VK",
		Value:    *schemas.NewSecretVar("vk-grant-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	// An active vk-mode inbound grant bound to this VK (vk-mode rows key bf_sub
	// to the VK id).
	rt := &tables.TableOAuth2RefreshToken{
		ID:        "rt-vk-grant",
		TokenHash: "hash-vk-grant",
		FamilyID:  "fam-vk-grant",
		ClientID:  "client-1",
		BfMode:    string(schemas.MCPAuthModeVK),
		BfSub:     vk.ID,
		Scope:     "mcp",
		Resource:  "https://example.test/mcp",
		CreatedAt: time.Now(),
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(rt).Error)

	require.NoError(t, store.DeleteVirtualKey(ctx, vk.ID))

	var got tables.TableOAuth2RefreshToken
	require.NoError(t, store.DB().WithContext(ctx).First(&got, "id = ?", "rt-vk-grant").Error)
	assert.NotNil(t, got.RevokedAt, "vk-mode grant should be revoked when its VK is deleted")
}

func TestDeleteVirtualKey_LogsGrantRevocationOnlyOnceCommitted(t *testing.T) {
	store := setupRDBTestStore(t)
	ml := newMockLogger()
	store.logger = ml
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-log",
		Name:     "Log VK",
		Value:    *schemas.NewSecretVar("vk-log-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableOAuth2RefreshToken{
		ID: "rt-vk-log", TokenHash: "hash-vk-log", FamilyID: "fam-vk-log", ClientID: "client-1",
		BfMode: string(schemas.MCPAuthModeVK), BfSub: vk.ID, Scope: "mcp", Resource: "https://example.test/mcp", CreatedAt: time.Now(),
	}).Error)
	revocationLogs := func() int {
		ml.mu.Lock()
		defer ml.mu.Unlock()
		n := 0
		for _, msg := range ml.debugMessages {
			if strings.Contains(msg, "reason=virtual_key_deleted") {
				n++
			}
		}
		return n
	}
	tokenRevoked := func() bool {
		var got tables.TableOAuth2RefreshToken
		require.NoError(t, store.DB().WithContext(ctx).First(&got, "id = ?", "rt-vk-log").Error)
		return got.RevokedAt != nil
	}

	// Inside a caller's transaction that rolls back: nothing is revoked and nothing is logged.
	rollback := errors.New("caller rolls back")
	err := store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		require.NoError(t, store.DeleteVirtualKey(ctx, vk.ID, tx))
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	assert.False(t, tokenRevoked(), "the rolled-back delete must leave the grant active")
	assert.Zero(t, revocationLogs(), "a rolled-back revocation must not be logged")

	// On its own transaction the revocation commits and is logged once.
	require.NoError(t, store.DeleteVirtualKey(ctx, vk.ID))
	assert.True(t, tokenRevoked())
	assert.Equal(t, 1, revocationLogs())
}

func TestDeleteVirtualKey_CleansUpScopedModelConfigs(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-scoped",
		Name:     "Scoped VK",
		Value:    *schemas.NewSecretVar("vk-scoped-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	budget := &tables.TableBudget{ID: "b-scoped", MaxLimit: 100, ResetDuration: "1h"}
	require.NoError(t, store.CreateBudget(ctx, budget))
	rateLimit := &tables.TableRateLimit{
		ID:                 "rl-scoped",
		TokenMaxLimit:      schemas.Ptr(int64(1000)),
		TokenResetDuration: schemas.Ptr("1h"),
	}
	require.NoError(t, store.CreateRateLimit(ctx, rateLimit))

	mc := &tables.TableModelConfig{
		ID:          "mc-scoped",
		ModelName:   "gpt-4",
		Scope:       tables.ModelConfigScopeVirtualKey,
		ScopeID:     schemas.Ptr(vk.ID),
		BudgetID:    &budget.ID,
		RateLimitID: &rateLimit.ID,
	}
	require.NoError(t, store.CreateModelConfig(ctx, mc))

	// Sanity: the scoped config exists before deletion.
	_, err := store.GetModelConfigByID(ctx, "mc-scoped")
	require.NoError(t, err)

	// Deleting the VK must cascade-clean its scoped model config and owned budget/rate-limit.
	require.NoError(t, store.DeleteVirtualKey(ctx, vk.ID))

	_, err = store.GetModelConfigByID(ctx, "mc-scoped")
	assert.Error(t, err, "scoped model config should be deleted with the VK")

	var budgetCount int64
	require.NoError(t, store.DB().Model(&tables.TableBudget{}).Where("id = ?", "b-scoped").Count(&budgetCount).Error)
	assert.Equal(t, int64(0), budgetCount, "owned budget should be deleted")

	var rlCount int64
	require.NoError(t, store.DB().Model(&tables.TableRateLimit{}).Where("id = ?", "rl-scoped").Count(&rlCount).Error)
	assert.Equal(t, int64(0), rlCount, "owned rate limit should be deleted")
}

// TestDeleteVirtualKey_CleansUpMultiBudgetScopedModelConfigs is a regression test for a
// leak where DeleteVirtualKey cleaned only the legacy single BudgetID column and ignored
// the modern multi-budget rows owned via TableBudget.ModelConfigID. Those budgets carry no
// virtual_key_id, so the VK's own budget sweep didn't catch them either — they orphaned.
func TestDeleteVirtualKey_CleansUpMultiBudgetScopedModelConfigs(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	vk := &tables.TableVirtualKey{
		ID:       "vk-multibudget",
		Name:     "MultiBudget VK",
		Value:    *schemas.NewSecretVar("vk-multibudget-value"),
		IsActive: schemas.Ptr(true),
	}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	rateLimit := &tables.TableRateLimit{
		ID:                 "rl-mb",
		TokenMaxLimit:      schemas.Ptr(int64(1000)),
		TokenResetDuration: schemas.Ptr("1h"),
	}
	require.NoError(t, store.CreateRateLimit(ctx, rateLimit))

	mc := &tables.TableModelConfig{
		ID:          "mc-multibudget",
		ModelName:   "gpt-4",
		Scope:       tables.ModelConfigScopeVirtualKey,
		ScopeID:     schemas.Ptr(vk.ID),
		RateLimitID: &rateLimit.ID,
	}
	require.NoError(t, store.CreateModelConfig(ctx, mc))

	// Modern budgets are owned via ModelConfigID (no virtual_key_id), mirroring how the
	// governance handler creates them.
	mbBudgetIDs := []string{"b-mb-1", "b-mb-2"}
	for _, id := range mbBudgetIDs {
		require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{
			ID:            id,
			MaxLimit:      100,
			ResetDuration: "1h",
			ModelConfigID: &mc.ID,
		}))
	}

	require.NoError(t, store.DeleteVirtualKey(ctx, vk.ID))

	_, err := store.GetModelConfigByID(ctx, "mc-multibudget")
	assert.Error(t, err, "scoped model config should be deleted with the VK")

	for _, id := range mbBudgetIDs {
		var count int64
		require.NoError(t, store.DB().Model(&tables.TableBudget{}).Where("id = ?", id).Count(&count).Error)
		assert.Equal(t, int64(0), count, "modern model-config budget %s should be deleted, not orphaned", id)
	}

	var rlCount int64
	require.NoError(t, store.DB().Model(&tables.TableRateLimit{}).Where("id = ?", "rl-mb").Count(&rlCount).Error)
	assert.Equal(t, int64(0), rlCount, "owned rate limit should be deleted")
}

// TestCreateModelConfig_RejectsMissingScopeOwner verifies the scope-owner lock in
// CreateModelConfig: a virtual_key-scoped config whose scope_id points at a non-existent
// VK is rejected (ErrNotFound) rather than created as an orphan. This is the guard that
// closes the CreateModelConfig↔DeleteVirtualKey race.
func TestCreateModelConfig_RejectsMissingScopeOwner(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	mc := &tables.TableModelConfig{
		ID:        "mc-orphan",
		ModelName: "gpt-4",
		Scope:     tables.ModelConfigScopeVirtualKey,
		ScopeID:   schemas.Ptr("vk-does-not-exist"),
	}
	err := store.CreateModelConfig(ctx, mc)
	assert.ErrorIs(t, err, ErrNotFound, "creating a VK-scoped config for a missing VK should be rejected")

	_, getErr := store.GetModelConfigByID(ctx, "mc-orphan")
	assert.Error(t, getErr, "rejected config must not have been persisted")
}

func TestDeleteProvider_CleansUpProviderModelConfigs(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	now := time.Now()
	require.NoError(t, store.DB().Create(&tables.TableProvider{Name: "openai", CreatedAt: now, UpdatedAt: now}).Error)
	require.NoError(t, store.DB().Create(&tables.TableBudget{ID: "pb", MaxLimit: 100, ResetDuration: "1M", LastReset: now, CreatedAt: now, UpdatedAt: now}).Error)
	require.NoError(t, store.DB().Create(&tables.TableRateLimit{ID: "prl", TokenMaxLimit: schemas.Ptr(int64(1000)), TokenResetDuration: schemas.Ptr("1h"), TokenLastReset: now, RequestLastReset: now, CreatedAt: now, UpdatedAt: now}).Error)

	providerName := "openai"
	mc := &tables.TableModelConfig{
		ID:          "mc-wildcard",
		ModelName:   tables.ModelConfigAllModels,
		Provider:    &providerName,
		Scope:       tables.ModelConfigScopeGlobal,
		BudgetID:    schemas.Ptr("pb"),
		RateLimitID: schemas.Ptr("prl"),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	require.NoError(t, store.CreateModelConfig(ctx, mc))

	require.NoError(t, store.DeleteProvider(ctx, schemas.ModelProvider("openai")))

	// The provider's wildcard model config and its owned budget/rate-limit are cleaned up.
	_, err := store.GetModelConfigByID(ctx, "mc-wildcard")
	assert.Error(t, err, "provider-scoped model config should be deleted with the provider")
	for _, q := range []struct {
		model any
		id    string
		label string
	}{
		{&tables.TableBudget{}, "pb", "budget"},
		{&tables.TableRateLimit{}, "prl", "rate limit"},
	} {
		var count int64
		require.NoError(t, store.DB().Model(q.model).Where("id = ?", q.id).Count(&count).Error)
		assert.Equal(t, int64(0), count, "owned "+q.label+" should be deleted")
	}
}

// =============================================================================
// Virtual Key Provider Config Tests
// =============================================================================

func TestCreateVirtualKeyProviderConfig(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create virtual key first
	vk := &tables.TableVirtualKey{
		ID:       "vk-for-pc",
		Name:     "VK For Provider Config",
		Value:    *schemas.NewSecretVar("vk-pc-value"),
		IsActive: schemas.Ptr(true),
	}
	err := store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	// Create provider config
	weight := 1.0
	pc := &tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "vk-for-pc",
		Provider:     "openai",
		Weight:       &weight,
	}

	err = store.CreateVirtualKeyProviderConfig(ctx, pc)
	require.NoError(t, err)

	// Verify
	configs, err := store.GetVirtualKeyProviderConfigs(ctx, "vk-for-pc")
	require.NoError(t, err)
	assert.Len(t, configs, 1)
	assert.Equal(t, "openai", configs[0].Provider)
}

func TestCreateVirtualKeyProviderConfig_WithKeys(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create provider with keys first
	providers := map[schemas.ModelProvider]ProviderConfig{"openai": {}}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai": {
			{ID: "key-for-pc", Name: "openai-pc-key", Value: *schemas.NewSecretVar("sk-test"), Weight: 1.0},
		},
	}
	err := store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err)

	// Create virtual key
	vk := &tables.TableVirtualKey{
		ID:       "vk-with-keys",
		Name:     "VK With Keys",
		Value:    *schemas.NewSecretVar("vk-keys-value"),
		IsActive: schemas.Ptr(true),
	}
	err = store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	// Create provider config with key reference
	weight := 1.0
	pc := &tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "vk-with-keys",
		Provider:     "openai",
		Weight:       &weight,
		Keys: []tables.TableKey{
			{Name: "openai-pc-key"}, // Reference by name
		},
	}

	err = store.CreateVirtualKeyProviderConfig(ctx, pc)
	require.NoError(t, err)

	// Verify keys are associated
	configs, err := store.GetVirtualKeyProviderConfigs(ctx, "vk-with-keys")
	require.NoError(t, err)
	assert.Len(t, configs, 1)

	// Load with keys
	var configWithKeys tables.TableVirtualKeyProviderConfig
	err = store.DB().Preload("Keys").First(&configWithKeys, "id = ?", configs[0].ID).Error
	require.NoError(t, err)
	assert.Len(t, configWithKeys.Keys, 1)
}

// TestReplaceVirtualKeyProviderConfigsPreservesParity verifies bulk replacement keeps nested ownership and key associations.
func TestReplaceVirtualKeyProviderConfigsPreservesParity(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		"openai": {},
	}, map[schemas.ModelProvider][]schemas.Key{
		"openai": {{ID: "replacement-key", Name: "replacement-key", Value: *schemas.NewSecretVar("secret"), Weight: 1}},
	}))
	vk := &tables.TableVirtualKey{ID: "vk-replace-pcs", Name: "replace", Value: *schemas.NewSecretVar("vk-replace"), IsActive: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	oldRateLimit := &tables.TableRateLimit{ID: "old-pc-rate-limit"}
	require.NoError(t, store.CreateRateLimit(ctx, oldRateLimit))
	old := &tables.TableVirtualKeyProviderConfig{VirtualKeyID: vk.ID, Provider: "anthropic", RateLimitID: &oldRateLimit.ID, RateLimit: oldRateLimit, Budgets: []tables.TableBudget{{ID: "old-pc-budget", MaxLimit: 1, ResetDuration: "1h"}}}
	require.NoError(t, store.CreateVirtualKeyProviderConfig(ctx, old))

	newRateLimit := &tables.TableRateLimit{ID: "new-pc-rate-limit"}
	tx := store.DB().WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	err := store.ReplaceVirtualKeyProviderConfigs(ctx, vk.ID, []tables.TableVirtualKeyProviderConfig{{
		Provider: "openai", Keys: []tables.TableKey{{KeyID: "replacement-key"}},
		Budgets: []tables.TableBudget{{ID: "new-pc-budget", MaxLimit: 10, ResetDuration: "1d"}}, RateLimitID: &newRateLimit.ID, RateLimit: newRateLimit,
	}}, tx)
	require.NoError(t, err)
	require.NoError(t, tx.Commit().Error)

	var configs []tables.TableVirtualKeyProviderConfig
	require.NoError(t, store.DB().Preload("Keys").Preload("Budgets").Preload("RateLimit").Where("virtual_key_id = ?", vk.ID).Find(&configs).Error)
	require.Len(t, configs, 1)
	require.Equal(t, "openai", configs[0].Provider)
	require.Len(t, configs[0].Keys, 1)
	require.Equal(t, "replacement-key", configs[0].Keys[0].KeyID)
	require.Len(t, configs[0].Budgets, 1)
	require.Equal(t, "new-pc-budget", configs[0].Budgets[0].ID)
	require.NotNil(t, configs[0].RateLimit)
	require.Equal(t, newRateLimit.ID, configs[0].RateLimit.ID)
	for _, id := range []string{"old-pc-budget", "old-pc-rate-limit"} {
		var count int64
		table := (&tables.TableBudget{}).TableName()
		if id == "old-pc-rate-limit" {
			table = (&tables.TableRateLimit{}).TableName()
		}
		require.NoError(t, store.DB().Table(table).Where("id = ?", id).Count(&count).Error)
		require.Zero(t, count)
	}
}

// TestReplaceVirtualKeyProviderConfigsRollsBackOnUnresolvedKey verifies replacement remains atomic on resolution failure.
func TestReplaceVirtualKeyProviderConfigsRollsBackOnUnresolvedKey(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	vk := &tables.TableVirtualKey{ID: "vk-replace-rollback", Name: "rollback", Value: *schemas.NewSecretVar("vk-rollback"), IsActive: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	require.NoError(t, store.CreateVirtualKeyProviderConfig(ctx, &tables.TableVirtualKeyProviderConfig{VirtualKeyID: vk.ID, Provider: "anthropic"}))

	tx := store.DB().WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	err := store.ReplaceVirtualKeyProviderConfigs(ctx, vk.ID, []tables.TableVirtualKeyProviderConfig{{Provider: "openai", Keys: []tables.TableKey{{KeyID: "missing"}}}}, tx)
	require.Error(t, err)
	require.NoError(t, tx.Rollback().Error)
	configs, listErr := store.GetVirtualKeyProviderConfigs(ctx, vk.ID)
	require.NoError(t, listErr)
	require.Len(t, configs, 1)
	require.Equal(t, "anthropic", configs[0].Provider)
}

// TestReplaceVirtualKeyProviderConfigsResolvesKeysByName verifies bulk replacement
// accepts the config-file reference forms that CreateVirtualKeyProviderConfig
// accepts: a name with no KeyID, and a KeyID that misses but carries a usable name.
func TestReplaceVirtualKeyProviderConfigsResolvesKeysByName(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		"openai":    {},
		"anthropic": {},
	}, map[schemas.ModelProvider][]schemas.Key{
		"openai":    {{ID: "openai-key-id", Name: "openai-name", Value: *schemas.NewSecretVar("s1"), Weight: 1}},
		"anthropic": {{ID: "anthropic-key-id", Name: "anthropic-name", Value: *schemas.NewSecretVar("s2"), Weight: 1}},
	}))
	vk := &tables.TableVirtualKey{ID: "vk-replace-by-name", Name: "by-name", Value: *schemas.NewSecretVar("vk-by-name"), IsActive: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	tx := store.DB().WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, store.ReplaceVirtualKeyProviderConfigs(ctx, vk.ID, []tables.TableVirtualKeyProviderConfig{
		// Name only, no KeyID — the config-file form.
		{Provider: "openai", Keys: []tables.TableKey{{Name: "openai-name"}}},
		// KeyID that does not resolve, but the name does — the fallback path.
		{Provider: "anthropic", Keys: []tables.TableKey{{KeyID: "stale-id", Name: "anthropic-name"}}},
	}, tx))
	require.NoError(t, tx.Commit().Error)

	var configs []tables.TableVirtualKeyProviderConfig
	require.NoError(t, store.DB().Preload("Keys").Where("virtual_key_id = ?", vk.ID).Order("provider").Find(&configs).Error)
	require.Len(t, configs, 2)
	// Resolution is scoped per provider, so each config must land on its own
	// provider's key rather than whichever row happened to match the name first.
	require.Equal(t, "anthropic", configs[0].Provider)
	require.Len(t, configs[0].Keys, 1)
	require.Equal(t, "anthropic-key-id", configs[0].Keys[0].KeyID)
	require.Equal(t, "openai", configs[1].Provider)
	require.Len(t, configs[1].Keys, 1)
	require.Equal(t, "openai-key-id", configs[1].Keys[0].KeyID)
}

// TestReplaceVirtualKeyProviderConfigsReportsEveryUnresolvedKey verifies a blank
// reference is aggregated with the others rather than short-circuiting the scan.
func TestReplaceVirtualKeyProviderConfigsReportsEveryUnresolvedKey(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	vk := &tables.TableVirtualKey{ID: "vk-replace-unresolved", Name: "unresolved", Value: *schemas.NewSecretVar("vk-unresolved"), IsActive: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	tx := store.DB().WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	err := store.ReplaceVirtualKeyProviderConfigs(ctx, vk.ID, []tables.TableVirtualKeyProviderConfig{
		{Provider: "openai", Keys: []tables.TableKey{{}, {KeyID: "missing-id"}, {Name: "missing-name"}}},
	}, tx)
	require.NoError(t, tx.Rollback().Error)
	var unresolvedErr *ErrUnresolvedKeys
	require.ErrorAs(t, err, &unresolvedErr)
	require.ElementsMatch(t, []string{"key[0]", "key_id=missing-id", "name=missing-name"}, unresolvedErr.Identifiers)
}

// TestReplaceVirtualKeyProviderConfigsChunksInserts verifies replacement crosses both bounded insert sizes.
func TestReplaceVirtualKeyProviderConfigsChunksInserts(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	vk := &tables.TableVirtualKey{ID: "vk-replace-chunks", Name: "chunks", Value: *schemas.NewSecretVar("vk-chunks"), IsActive: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))
	configs := make([]tables.TableVirtualKeyProviderConfig, 101)
	for i := range configs {
		configs[i] = tables.TableVirtualKeyProviderConfig{Provider: fmt.Sprintf("provider-%03d", i)}
	}
	createStatements := 0
	callbackName := "test:count-provider-config-inserts"
	require.NoError(t, store.DB().Callback().Create().After("gorm:create").Register(callbackName, func(db *gorm.DB) {
		if db.Statement.Table == (&tables.TableVirtualKeyProviderConfig{}).TableName() {
			createStatements++
		}
	}))
	t.Cleanup(func() { _ = store.DB().Callback().Create().Remove(callbackName) })
	tx := store.DB().WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, store.ReplaceVirtualKeyProviderConfigs(ctx, vk.ID, configs, tx))
	require.NoError(t, tx.Commit().Error)
	var count int64
	require.NoError(t, store.DB().Model(&tables.TableVirtualKeyProviderConfig{}).Where("virtual_key_id = ?", vk.ID).Count(&count).Error)
	require.Equal(t, int64(101), count)
	require.Equal(t, 2, createStatements, "101 configs should use two bounded insert statements instead of 101 row inserts")
}

func TestCreateVirtualKeyProviderConfig_UnresolvedKeys(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create virtual key
	vk := &tables.TableVirtualKey{
		ID:       "vk-unresolved",
		Name:     "VK Unresolved",
		Value:    *schemas.NewSecretVar("vk-unresolved-value"),
		IsActive: schemas.Ptr(true),
	}
	err := store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	// Try to create provider config with non-existent key
	weight := 1.0
	pc := &tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "vk-unresolved",
		Provider:     "openai",
		Weight:       &weight,
		Keys: []tables.TableKey{
			{Name: "non-existent-key"},
		},
	}

	err = store.CreateVirtualKeyProviderConfig(ctx, pc)
	assert.Error(t, err, "Should fail with unresolved keys")

	var unresolvedErr *ErrUnresolvedKeys
	assert.ErrorAs(t, err, &unresolvedErr, "Should be ErrUnresolvedKeys")
}

// TestDeleteProviderKey_RemovesVirtualKeyProviderConfigKeyAssociations checks that a key's
// assignments to virtual keys go with the key's own delete, and that a provider settings save
// leaves the key and its assignments alone.
func TestDeleteProviderKey_RemovesVirtualKeyProviderConfigKeyAssociations(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	providers := map[schemas.ModelProvider]ProviderConfig{"openai": {}}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai": {
			{ID: "key-a", Name: "openai-key-a", Value: *schemas.NewSecretVar("sk-a"), Weight: 1.0},
			{ID: "key-b", Name: "openai-key-b", Value: *schemas.NewSecretVar("sk-b"), Weight: 1.0},
		},
	}
	err := store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err)

	vk := &tables.TableVirtualKey{
		ID:       "vk-update-provider-cleanup",
		Name:     "VK Update Provider Cleanup",
		Value:    *schemas.NewSecretVar("vk-update-provider-cleanup-value"),
		IsActive: schemas.Ptr(true),
	}
	err = store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	weight := 1.0
	pc := &tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "vk-update-provider-cleanup",
		Provider:     "openai",
		Weight:       &weight,
		Keys: []tables.TableKey{
			{Name: "openai-key-b"},
		},
	}
	err = store.CreateVirtualKeyProviderConfig(ctx, pc)
	require.NoError(t, err)

	require.NoError(t, store.UpdateProvider(ctx, "openai", ProviderConfig{}))
	result, err := store.GetVirtualKey(ctx, "vk-update-provider-cleanup")
	require.NoError(t, err)
	require.Len(t, result.ProviderConfigs, 1)
	require.Len(t, result.ProviderConfigs[0].Keys, 1, "a settings save leaves the key and its assignment")

	require.NoError(t, store.DeleteProviderKey(ctx, "openai", "key-b"))
	result, err = store.GetVirtualKey(ctx, "vk-update-provider-cleanup")
	require.NoError(t, err)
	require.Len(t, result.ProviderConfigs, 1)
	assert.Equal(t, "openai", result.ProviderConfigs[0].Provider)
	assert.False(t, result.ProviderConfigs[0].AllowAllKeys)
	assert.Empty(t, result.ProviderConfigs[0].Keys)
}

func TestDeleteProvider_RemovesVirtualKeyProviderConfigs(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	providers := map[schemas.ModelProvider]ProviderConfig{"openai": {}}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai": {{ID: "key-delete", Name: "openai-key-delete", Value: *schemas.NewSecretVar("sk-delete"), Weight: 1.0}},
	}
	err := store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err)

	vk := &tables.TableVirtualKey{
		ID:       "vk-delete-provider-cleanup",
		Name:     "VK Delete Provider Cleanup",
		Value:    *schemas.NewSecretVar("vk-delete-provider-cleanup-value"),
		IsActive: schemas.Ptr(true),
	}
	err = store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	weight := 1.0
	pc := &tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "vk-delete-provider-cleanup",
		Provider:     "openai",
		Weight:       &weight,
	}
	err = store.CreateVirtualKeyProviderConfig(ctx, pc)
	require.NoError(t, err)

	err = store.DeleteProvider(ctx, "openai")
	require.NoError(t, err)

	result, err := store.GetVirtualKey(ctx, "vk-delete-provider-cleanup")
	require.NoError(t, err)
	assert.Empty(t, result.ProviderConfigs)
}

// =============================================================================
// Client Config Tests
// =============================================================================

func TestUpdateClientConfig(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	config := &ClientConfig{
		EnableLogging:        new(true),
		InitialPoolSize:      100,
		LogRetentionDays:     30,
		MaxRequestBodySizeMB: 50,
	}

	err := store.UpdateClientConfig(ctx, config)
	require.NoError(t, err)

	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.True(t, result.EnableLogging != nil && *result.EnableLogging)
	assert.Equal(t, 100, result.InitialPoolSize)
}

func TestUpdateClientConfig_VKRotationCooldownRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	err := store.UpdateClientConfig(ctx, &ClientConfig{
		EnableLogging:        new(true),
		InitialPoolSize:      100,
		LogRetentionDays:     30,
		MaxRequestBodySizeMB: 50,
		VKRotationCooldown:   schemas.Duration(5 * time.Minute),
	})
	require.NoError(t, err)

	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, result.VKRotationCooldown.D())
}

func TestUpdateClientConfig_EnforceVKObjectOwnershipRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// config.json without the field enforces ownership.
	var fromJSON ClientConfig
	require.NoError(t, json.Unmarshal([]byte(`{"initial_pool_size":100}`), &fromJSON))
	assert.True(t, fromJSON.EnforceVKObjectOwnership, "an omitted field keeps ownership enforced")
	require.NoError(t, json.Unmarshal([]byte(`{"enforce_vk_object_ownership":false}`), &fromJSON))
	assert.False(t, fromJSON.EnforceVKObjectOwnership, "an explicit false turns it off")

	on := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}
	require.NoError(t, store.UpdateClientConfig(ctx, &on))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.True(t, result.EnforceVKObjectOwnership)

	// The column defaults to true, so the write must force an explicit false through.
	off := on
	off.EnforceVKObjectOwnership = false
	require.NoError(t, store.UpdateClientConfig(ctx, &off))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.False(t, result.EnforceVKObjectOwnership, "an explicit false survives the delete-and-create write")

	// Only the opt-out is hashed, so configs written before the field existed keep their hash.
	onHash, err := on.GenerateClientConfigHash()
	require.NoError(t, err)
	offHash, err := off.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, onHash, offHash)
}

// TestUpdateClientConfig_SkipAccessProfileUserVirtualKeyLifecycleRoundTrip pins that the two
// access-profile user-key settings persist independently, and that only an opt-in is hashed so a
// config written before the fields existed keeps its hash.
func TestUpdateClientConfig_SkipAccessProfileUserVirtualKeyLifecycleRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	off := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}
	require.NoError(t, store.UpdateClientConfig(ctx, &off))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.False(t, result.SkipAccessProfileUserVirtualKeyCreation)
	assert.False(t, result.SkipAccessProfileUserVirtualKeyDeletion)

	creationOnly := off
	creationOnly.SkipAccessProfileUserVirtualKeyCreation = true
	require.NoError(t, store.UpdateClientConfig(ctx, &creationOnly))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.True(t, result.SkipAccessProfileUserVirtualKeyCreation)
	assert.False(t, result.SkipAccessProfileUserVirtualKeyDeletion, "the settings are independent")

	deletionOnly := off
	deletionOnly.SkipAccessProfileUserVirtualKeyDeletion = true
	require.NoError(t, store.UpdateClientConfig(ctx, &deletionOnly))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.False(t, result.SkipAccessProfileUserVirtualKeyCreation, "the settings are independent")
	assert.True(t, result.SkipAccessProfileUserVirtualKeyDeletion)

	offHash, err := off.GenerateClientConfigHash()
	require.NoError(t, err)
	creationHash, err := creationOnly.GenerateClientConfigHash()
	require.NoError(t, err)
	deletionHash, err := deletionOnly.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, offHash, creationHash)
	assert.NotEqual(t, offHash, deletionHash)
	assert.NotEqual(t, creationHash, deletionHash)
}

// TestUpdateClientConfig_MCPClientMetadataURLRoundTrip pins that the hosted Client ID Metadata Document URL
// persists with its env reference, is hashed only when set, and is masked when it comes from env.
func TestUpdateClientConfig_MCPClientMetadataURLRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	t.Setenv("BIFROST_TEST_CIMD_URL", "https://public.example.com/bifrost/client.json")

	unset := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}
	hosted := unset
	hosted.MCPClientMetadataURL = schemas.NewSecretVar("env.BIFROST_TEST_CIMD_URL")
	require.NoError(t, store.UpdateClientConfig(ctx, &hosted))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, result.MCPClientMetadataURL)
	assert.True(t, result.MCPClientMetadataURL.IsFromEnv(), "the env reference is stored, not its value")
	assert.Equal(t, "https://public.example.com/bifrost/client.json", result.MCPClientMetadataURL.GetValue())
	assert.NotEqual(t, "https://public.example.com/bifrost/client.json", result.Redacted().MCPClientMetadataURL.GetValue(), "an env-backed URL is masked")

	unsetHash, err := unset.GenerateClientConfigHash()
	require.NoError(t, err)
	emptyHash, err := (&ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true, MCPClientMetadataURL: schemas.NewSecretVar("")}).GenerateClientConfigHash()
	require.NoError(t, err)
	hostedHash, err := hosted.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.Equal(t, unsetHash, emptyHash, "configs written before the field existed keep their hash")
	assert.NotEqual(t, unsetHash, hostedHash)
}

// TestUpdateClientConfig_MCPOAuthReturnURLAllowlistRoundTrip pins that the return URL allowlist
// persists, is hashed only when present and whatever its order, and that a flow keeps its return URL.
func TestUpdateClientConfig_MCPOAuthReturnURLAllowlistRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	unset := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}
	listed := unset
	listed.MCPOAuthReturnURLAllowlist = []string{"https://app.example.com", "http://localhost:3000"}
	require.NoError(t, store.UpdateClientConfig(ctx, &listed))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, listed.MCPOAuthReturnURLAllowlist, result.MCPOAuthReturnURLAllowlist)

	require.NoError(t, store.UpdateClientConfig(ctx, &unset))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Empty(t, result.MCPOAuthReturnURLAllowlist, "clearing the list is persisted")

	unsetHash, err := unset.GenerateClientConfigHash()
	require.NoError(t, err)
	listedHash, err := listed.GenerateClientConfigHash()
	require.NoError(t, err)
	reordered := unset
	reordered.MCPOAuthReturnURLAllowlist = []string{"http://localhost:3000", "https://app.example.com"}
	reorderedHash, err := reordered.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, unsetHash, listedHash)
	assert.Equal(t, listedHash, reorderedHash)

	require.NoError(t, store.CreateOauthUserSession(ctx, &tables.TableMCPOauthFlow{
		ID: "flow-return", MCPClientID: "mcp-1", OauthConfigID: "cfg-1", State: "state-return", FlowMode: "vk",
		Status: "pending", ExpiresAt: time.Now().Add(time.Minute), ReturnURL: "https://app.example.com/done?tenant=acme",
	}))
	flow, err := store.GetOauthUserSessionByState(ctx, "state-return")
	require.NoError(t, err)
	require.NotNil(t, flow)
	assert.Equal(t, "https://app.example.com/done?tenant=acme", flow.ReturnURL)
}

// TestUpdateClientConfig_MCPOAuthClientIdentityRoundTrip pins that the client_name, client_uri and logo_uri
// overrides persist and are hashed only when set.
func TestUpdateClientConfig_MCPOAuthClientIdentityRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	unset := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}
	branded := unset
	branded.MCPOAuthClientName = "Acme AI Gateway"
	branded.MCPOAuthClientURI = "https://acme.example.com"
	branded.MCPOAuthLogoURI = "https://acme.example.com/logo.png"
	require.NoError(t, store.UpdateClientConfig(ctx, &branded))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, "Acme AI Gateway", result.MCPOAuthClientName)
	assert.Equal(t, "https://acme.example.com", result.MCPOAuthClientURI)
	assert.Equal(t, "https://acme.example.com/logo.png", result.MCPOAuthLogoURI)

	unsetHash, err := unset.GenerateClientConfigHash()
	require.NoError(t, err)
	hashes := map[string]bool{unsetHash: true}
	for _, set := range []func(*ClientConfig){
		func(c *ClientConfig) { c.MCPOAuthClientName = "Acme AI Gateway" },
		func(c *ClientConfig) { c.MCPOAuthClientURI = "https://acme.example.com" },
		func(c *ClientConfig) { c.MCPOAuthLogoURI = "https://acme.example.com" },
	} {
		changed := unset
		set(&changed)
		hash, err := changed.GenerateClientConfigHash()
		require.NoError(t, err)
		assert.False(t, hashes[hash], "each field changes the hash on its own")
		hashes[hash] = true
	}

	// A name that spells out the next field's prefix must not hash like a name plus that field.
	split := unset
	split.MCPOAuthClientName = "Acme"
	split.MCPOAuthClientURI = "https://acme.example.com"
	joined := unset
	joined.MCPOAuthClientName = "AcmemcpOAuthClientURI:https://acme.example.com"
	splitHash, err := split.GenerateClientConfigHash()
	require.NoError(t, err)
	joinedHash, err := joined.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, splitHash, joinedHash)
}

func TestUpdateClientConfig_MCPOpenAPIMaxSpecMBRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	base := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}
	require.NoError(t, store.UpdateClientConfig(ctx, &base))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Zero(t, result.MCPOpenAPIMaxSpecMB, "unset reads back as 0, the built-in limit")

	sized := base
	sized.MCPOpenAPIMaxSpecMB = 64
	require.NoError(t, store.UpdateClientConfig(ctx, &sized))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 64, result.MCPOpenAPIMaxSpecMB)

	// Only a set value is hashed, so configs written before the field existed keep their hash.
	baseHash, err := base.GenerateClientConfigHash()
	require.NoError(t, err)
	sizedHash, err := sized.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, sizedHash)
	unsetHash, err := (&ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}).GenerateClientConfigHash()
	require.NoError(t, err)
	assert.Equal(t, baseHash, unsetHash)
}

func TestUpdateClientConfig_BifrostURLAndBifrostMCPRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	base := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}
	require.NoError(t, store.UpdateClientConfig(ctx, &base))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Empty(t, result.BifrostURL.GetValue())
	assert.Nil(t, result.BifrostMCPAllowWrites, "unset reads back nil: writes on")

	set := base
	set.BifrostURL = schemas.NewSecretVar("https://gateway.example.com")
	set.BifrostMCPAllowWrites = new(false)
	require.NoError(t, store.UpdateClientConfig(ctx, &set))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, "https://gateway.example.com", result.BifrostURL.GetValue())
	require.NotNil(t, result.BifrostMCPAllowWrites)
	assert.False(t, *result.BifrostMCPAllowWrites, "false is stored, not replaced by a default")

	// Only set values are hashed, so configs written before the fields existed keep their hash.
	baseHash, err := base.GenerateClientConfigHash()
	require.NoError(t, err)
	setHash, err := set.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, setHash)
	unsetHash, err := (&ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}).GenerateClientConfigHash()
	require.NoError(t, err)
	assert.Equal(t, baseHash, unsetHash)
}

func TestUpdateClientConfig_ExtraFieldsPlacementRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Unset reads back as the column default, so existing installs keep extra_fields in the body.
	base := ClientConfig{EnableLogging: new(true), InitialPoolSize: 100, LogRetentionDays: 30, MaxRequestBodySizeMB: 50, EnforceVKObjectOwnership: true}
	require.NoError(t, store.UpdateClientConfig(ctx, &base))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, tables.ExtraFieldsPlacementBody, result.ExtraFieldsPlacement)

	headers := base
	headers.ExtraFieldsPlacement = tables.ExtraFieldsPlacementHeaders
	require.NoError(t, store.UpdateClientConfig(ctx, &headers))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, tables.ExtraFieldsPlacementHeaders, result.ExtraFieldsPlacement)

	// Only the non-default value is hashed, so configs written before the field existed keep their hash.
	baseHash, err := base.GenerateClientConfigHash()
	require.NoError(t, err)
	body := base
	body.ExtraFieldsPlacement = tables.ExtraFieldsPlacementBody
	bodyHash, err := body.GenerateClientConfigHash()
	require.NoError(t, err)
	headersHash, err := headers.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.Equal(t, baseHash, bodyHash)
	assert.NotEqual(t, baseHash, headersHash)
}

func TestUpdateClientConfig_MCPCodeModeLimitsRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	base := func(limits *schemas.MCPCodeModeLimits) *ClientConfig {
		return &ClientConfig{
			EnableLogging:        new(true),
			InitialPoolSize:      100,
			LogRetentionDays:     30,
			MaxRequestBodySizeMB: 50,
			MCPCodeModeLimits:    limits,
		}
	}
	limits := &schemas.MCPCodeModeLimits{MaxSteps: 5_000_000, MaxToolCalls: 500, MaxNestingDepth: 128}

	require.NoError(t, store.UpdateClientConfig(ctx, base(limits)))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, limits, result.MCPCodeModeLimits)

	mcpConfig, err := store.GetMCPConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, mcpConfig)
	require.NotNil(t, mcpConfig.ToolManagerConfig)
	assert.Equal(t, limits, mcpConfig.ToolManagerConfig.CodeModeLimits, "the MCP config built from the store must carry the limits")

	require.NoError(t, store.UpdateClientConfig(ctx, base(nil)))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Nil(t, result.MCPCodeModeLimits, "clearing the limits must persist")
}

func TestUpdateClientConfig_UsageEstimationTokenizersRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	err := store.UpdateClientConfig(ctx, &ClientConfig{
		EnableLogging:             new(true),
		InitialPoolSize:           100,
		LogRetentionDays:          30,
		MaxRequestBodySizeMB:      50,
		UsageEstimationTokenizers: []string{"anthropic", "llama3"},
	})
	require.NoError(t, err)

	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"anthropic", "llama3"}, result.UsageEstimationTokenizers)
}

// The upgrade path: a database whose config_client predates usage_estimation_tokenizers_json
// already holds a row. The migration must add the column without touching that row, the row
// must still read (with no tokenizer families), and running the step again must be a no-op.
func TestMigrationAddUsageEstimationTokenizersJSONColumn_ExistingRow(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	db := store.DB()
	const column = "usage_estimation_tokenizers_json"

	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{
		EnableLogging:        new(true),
		InitialPoolSize:      137,
		LogRetentionDays:     45,
		MaxRequestBodySizeMB: 50,
	}))
	// Return the table to its shape before this migration.
	require.NoError(t, db.Exec("ALTER TABLE config_client DROP COLUMN "+column).Error)
	require.False(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, column), "precondition: the old table has no tokenizer column")

	require.NoError(t, migrationAddUsageEstimationTokenizersJSONColumn(ctx, db, testMigrationLogger))
	require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, column))

	existing, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, existing, "the pre-migration row is still readable")
	assert.Equal(t, 137, existing.InitialPoolSize, "the row's other settings survive the migration")
	assert.Equal(t, 45, existing.LogRetentionDays)
	assert.Empty(t, existing.UsageEstimationTokenizers, "an upgraded row estimates with the base encodings")

	existing.UsageEstimationTokenizers = []string{"anthropic", "llama3"}
	require.NoError(t, store.UpdateClientConfig(ctx, existing))
	saved, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"anthropic", "llama3"}, saved.UsageEstimationTokenizers, "the new column stores a list")

	require.NoError(t, migrationAddUsageEstimationTokenizersJSONColumn(ctx, db, testMigrationLogger), "a second run is a no-op")
	again, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"anthropic", "llama3"}, again.UsageEstimationTokenizers, "a second run leaves the stored list")
}

func TestGenerateClientConfigHash_UsageEstimationTokenizers(t *testing.T) {
	hash := func(families []string) string {
		h, err := (&ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30, UsageEstimationTokenizers: families}).GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}
	baseHash, err := (&ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30}).GenerateClientConfigHash()
	require.NoError(t, err)
	assert.Equal(t, baseHash, hash(nil), "unset tokenizers must not change existing hashes")
	assert.NotEqual(t, baseHash, hash([]string{"anthropic"}))
	assert.NotEqual(t, hash([]string{"anthropic"}), hash([]string{"llama3"}))
	assert.Equal(t, hash([]string{"anthropic", "llama3"}), hash([]string{"llama3", "anthropic"}), "order must not change the hash")
}

func TestGenerateClientConfigHash_MCPCodeModeLimits(t *testing.T) {
	hash := func(limits *schemas.MCPCodeModeLimits) string {
		h, err := (&ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30, MCPCodeModeLimits: limits}).GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}
	base := hash(nil)
	baseHash, err := (&ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30}).GenerateClientConfigHash()
	require.NoError(t, err)
	assert.Equal(t, baseHash, base, "unset limits must not change existing hashes")
	assert.NotEqual(t, base, hash(&schemas.MCPCodeModeLimits{MaxSteps: 5}))
	assert.NotEqual(t, hash(&schemas.MCPCodeModeLimits{MaxSteps: 5}), hash(&schemas.MCPCodeModeLimits{MaxSteps: 6}))

	cc := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30}
	withoutLimits, err := cc.GenerateClientConfigHashWithToolManager(&schemas.MCPToolManagerConfig{MaxAgentDepth: 10})
	require.NoError(t, err)
	withLimits, err := cc.GenerateClientConfigHashWithToolManager(&schemas.MCPToolManagerConfig{MaxAgentDepth: 10, CodeModeLimits: &schemas.MCPCodeModeLimits{MaxToolCalls: 5}})
	require.NoError(t, err)
	assert.NotEqual(t, withoutLimits, withLimits, "tool_manager_config.code_mode_limits must take part in the file hash")
}

func TestGenerateClientConfigHash_OAuth2ServerConfigPolicyFields(t *testing.T) {
	hash := func(oc *tables.OAuth2ServerConfig) string {
		h, err := (&ClientConfig{InitialPoolSize: 100, MCPServerAuthMode: tables.MCPServerAuthModeBoth, OAuth2ServerConfig: oc}).GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}
	base := func() *tables.OAuth2ServerConfig {
		return &tables.OAuth2ServerConfig{IssuerURL: schemas.NewSecretVar("https://issuer.example.com"), AuthCodeTTL: 300, AccessTokenTTL: 600}
	}
	baseHash := hash(base())

	empty := base()
	empty.AllowedRedirectURIs = []string{}
	assert.Equal(t, baseHash, hash(empty), "an empty redirect list must not change existing hashes")

	withRedirect := base()
	withRedirect.AllowedRedirectURIs = []string{"https://www.cursor.com/agents/mcp/oauth/callback"}
	assert.NotEqual(t, baseHash, hash(withRedirect), "adding allowed_redirect_uris must change the hash")

	otherRedirect := base()
	otherRedirect.AllowedRedirectURIs = []string{"https://app.example.com/callback"}
	assert.NotEqual(t, hash(withRedirect), hash(otherRedirect), "changing allowed_redirect_uris must change the hash")

	disabledVK := base()
	disabledVK.DisableVKIdentity = true
	assert.NotEqual(t, baseHash, hash(disabledVK), "setting disable_vk_identity must change the hash")
}

func TestUpdateClientConfig_CompatAzureDeepseekRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	base := func(azureDeepseek bool) *ClientConfig {
		return &ClientConfig{
			EnableLogging:        new(true),
			InitialPoolSize:      100,
			LogRetentionDays:     30,
			MaxRequestBodySizeMB: 50,
			Compat:               CompatConfig{AzureDeepseek: azureDeepseek},
		}
	}

	require.NoError(t, store.UpdateClientConfig(ctx, base(false)))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.False(t, result.Compat.AzureDeepseek, "disabling the toggle must persist")

	require.NoError(t, store.UpdateClientConfig(ctx, base(true)))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.True(t, result.Compat.AzureDeepseek, "re-enabling the toggle must persist")
}

func TestUpdateClientConfig_CompatForceReasoningOnlyModelsToResponsesRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	base := func(enabled bool) *ClientConfig {
		return &ClientConfig{
			EnableLogging:        new(true),
			InitialPoolSize:      100,
			LogRetentionDays:     30,
			MaxRequestBodySizeMB: 50,
			Compat:               CompatConfig{ForceReasoningOnlyModelsToResponses: enabled},
		}
	}

	require.NoError(t, store.UpdateClientConfig(ctx, base(false)))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.False(t, result.Compat.ForceReasoningOnlyModelsToResponses, "disabling the toggle must persist")

	require.NoError(t, store.UpdateClientConfig(ctx, base(true)))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.True(t, result.Compat.ForceReasoningOnlyModelsToResponses, "re-enabling the toggle must persist")
}

func TestGenerateClientConfigHash_CompatForceReasoningOnlyModelsToResponses(t *testing.T) {
	on := &ClientConfig{InitialPoolSize: 100, Compat: CompatConfig{ForceReasoningOnlyModelsToResponses: true}}
	off := &ClientConfig{InitialPoolSize: 100}
	onHash, err := on.GenerateClientConfigHash()
	require.NoError(t, err)
	offHash, err := off.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, onHash, offHash, "toggling force_reasoning_only_models_to_responses must change the hash")
}

func TestGenerateClientConfigHash_VKRotationCooldown(t *testing.T) {
	base := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30}
	baseHash, err := base.GenerateClientConfigHash()
	require.NoError(t, err)

	// Zero cooldown must not change the hash: existing deployments see no
	// config drift after upgrade.
	zero := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30, VKRotationCooldown: 0}
	zeroHash, err := zero.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.Equal(t, baseHash, zeroHash)

	// A non-zero cooldown is a meaningful config change.
	withCooldown := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30, VKRotationCooldown: schemas.Duration(5 * time.Minute)}
	cooldownHash, err := withCooldown.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, cooldownHash)
}

func TestGenerateClientConfigHash_A2AExternalClientURL(t *testing.T) {
	base := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30}
	baseHash, err := base.GenerateClientConfigHash()
	require.NoError(t, err)

	// Explicit clearing must change the hash so file reconciliation disables
	// an A2A URL previously configured through the dashboard.
	unset := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30, A2AExternalClientURL: schemas.NewSecretVar("")}
	unsetHash, err := unset.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, unsetHash)

	// A configured URL is a meaningful config change.
	withURL := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30, A2AExternalClientURL: schemas.NewSecretVar("https://bifrost.example.com")}
	urlHash, err := withURL.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, urlHash)
}

func TestGenerateClientConfigHash_ClaudeCodeGateway(t *testing.T) {
	withGateway := func(cc *tables.ClaudeCodeGatewayConfig) *ClientConfig {
		return &ClientConfig{
			InitialPoolSize:    100,
			LogRetentionDays:   30,
			MCPServerAuthMode:  tables.MCPServerAuthModeBoth,
			OAuth2ServerConfig: &tables.OAuth2ServerConfig{IssuerURL: schemas.NewSecretVar("https://bifrost.test"), Gateways: &tables.ClientGatewaysConfig{ClaudeCode: cc}},
		}
	}
	hashOf := func(cc *tables.ClaudeCodeGatewayConfig) string {
		h, err := withGateway(cc).GenerateClientConfigHash()
		require.NoError(t, err)
		return h
	}

	unset := hashOf(nil)
	enabled := hashOf(&tables.ClaudeCodeGatewayConfig{Enabled: true})
	assert.NotEqual(t, unset, enabled, "turning the gateway on is a config change")
	assert.NotEqual(t, enabled, hashOf(&tables.ClaudeCodeGatewayConfig{Enabled: false}))

	policyA := hashOf(&tables.ClaudeCodeGatewayConfig{Enabled: true, ManagedSettings: map[string]any{"env": map[string]any{"A": "1", "B": "2"}}})
	assert.NotEqual(t, enabled, policyA, "managed settings are part of the config")
	assert.Equal(t, policyA, hashOf(&tables.ClaudeCodeGatewayConfig{Enabled: true, ManagedSettings: map[string]any{"env": map[string]any{"B": "2", "A": "1"}}}),
		"the hash does not depend on map ordering")
	assert.NotEqual(t, policyA, hashOf(&tables.ClaudeCodeGatewayConfig{Enabled: true, ManagedSettings: map[string]any{"env": map[string]any{"A": "1"}}}))

	withTelemetry := func(endpoint, header string) *tables.ClaudeCodeGatewayConfig {
		return &tables.ClaudeCodeGatewayConfig{Enabled: true, Telemetry: &tables.ClientGatewayTelemetryConfig{
			Enabled: true,
			Destinations: []tables.ClientGatewayTelemetryDestination{{
				Endpoint: schemas.NewSecretVar(endpoint),
				Headers:  map[string]*schemas.SecretVar{"authorization": schemas.NewSecretVar(header)},
			}},
		}}
	}
	t.Setenv("BIFROST_TEST_HASH_OTEL_TOKEN", "first")
	telemetry := hashOf(withTelemetry("https://otel.example.com", "env.BIFROST_TEST_HASH_OTEL_TOKEN"))
	assert.NotEqual(t, enabled, telemetry, "telemetry is part of the config")
	assert.NotEqual(t, telemetry, hashOf(withTelemetry("https://other.example.com", "env.BIFROST_TEST_HASH_OTEL_TOKEN")), "a changed endpoint is a config change")
	t.Setenv("BIFROST_TEST_HASH_OTEL_TOKEN", "rotated")
	assert.Equal(t, telemetry, hashOf(withTelemetry("https://otel.example.com", "env.BIFROST_TEST_HASH_OTEL_TOKEN")),
		"a header is hashed by its reference, so rotating the secret behind it is not a config change")
}

func TestUpdateClientConfig_ClaudeCodeGatewayRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	cfg := &ClientConfig{
		EnableLogging:        new(true),
		InitialPoolSize:      100,
		LogRetentionDays:     30,
		MaxRequestBodySizeMB: 50,
		MCPServerAuthMode:    tables.MCPServerAuthModeBoth,
		OAuth2ServerConfig: &tables.OAuth2ServerConfig{
			IssuerURL: schemas.NewSecretVar("https://bifrost.test"),
			Gateways: &tables.ClientGatewaysConfig{ClaudeCode: &tables.ClaudeCodeGatewayConfig{
				Enabled:         true,
				ManagedSettings: map[string]any{"permissions": map[string]any{"deny": []any{"WebFetch"}}},
			}},
		},
	}
	require.NoError(t, store.UpdateClientConfig(ctx, cfg))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, result.OAuth2ServerConfig)
	assert.True(t, result.OAuth2ServerConfig.IsClaudeCodeGatewayEnabled())
	assert.Equal(t, map[string]any{"permissions": map[string]any{"deny": []any{"WebFetch"}}}, result.OAuth2ServerConfig.ClaudeCodeGateway().ManagedSettings)

	// An empty policy is a policy: {} must come back as {}, not as "no policy".
	cfg.OAuth2ServerConfig.Gateways.ClaudeCode.ManagedSettings = map[string]any{}
	require.NoError(t, store.UpdateClientConfig(ctx, cfg))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, result.OAuth2ServerConfig.ClaudeCodeGateway())
	assert.NotNil(t, result.OAuth2ServerConfig.ClaudeCodeGateway().ManagedSettings)
	assert.Empty(t, result.OAuth2ServerConfig.ClaudeCodeGateway().ManagedSettings)
}

func TestClientConfigVKRotationCooldown_UnmarshalDurationString(t *testing.T) {
	var cfg ClientConfig
	require.NoError(t, json.Unmarshal([]byte(`{"vk_rotation_cooldown": "5m"}`), &cfg))
	assert.Equal(t, 5*time.Minute, cfg.VKRotationCooldown.D())

	var cfgInt ClientConfig
	require.NoError(t, json.Unmarshal([]byte(`{"vk_rotation_cooldown": 300000000000}`), &cfgInt))
	assert.Equal(t, 5*time.Minute, cfgInt.VKRotationCooldown.D())

	var cfgAbsent ClientConfig
	require.NoError(t, json.Unmarshal([]byte(`{}`), &cfgAbsent))
	assert.Equal(t, time.Duration(0), cfgAbsent.VKRotationCooldown.D())
}

func TestUpdateClientConfig_PreservesMetadataAcrossSync(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{EnableLogging: new(true), LogRetentionDays: 30}))
	require.NoError(t, store.UpdateClientMetadata(ctx, map[string]any{"onboarding_dismissed": true, "onboarding_skipped": []any{"scim"}}))

	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{EnableLogging: new(false), LogRetentionDays: 7}))

	metadata, err := store.GetClientMetadata(ctx)
	require.NoError(t, err)
	assert.Equal(t, true, metadata["onboarding_dismissed"])
	assert.Equal(t, []any{"scim"}, metadata["onboarding_skipped"])
	cfg, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 7, cfg.LogRetentionDays)
}

func TestUpdateClientMetadata(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	err := store.UpdateClientConfig(ctx, &ClientConfig{
		EnableLogging:        new(true),
		InitialPoolSize:      100,
		LogRetentionDays:     30,
		MaxRequestBodySizeMB: 50,
	})
	require.NoError(t, err)

	err = store.UpdateClientMetadata(ctx, map[string]any{
		"onboarding_dismissed": true,
		"theme":                "dark",
	})
	require.NoError(t, err)

	err = store.UpdateClientMetadata(ctx, map[string]any{
		"theme": "light",
		"stale": nil,
	})
	require.NoError(t, err)

	metadata, err := store.GetClientMetadata(ctx)
	require.NoError(t, err)
	assert.Equal(t, true, metadata["onboarding_dismissed"])
	assert.Equal(t, "light", metadata["theme"])
	assert.NotContains(t, metadata, "stale")

	err = store.UpdateClientMetadata(ctx, map[string]any{"theme": nil})
	require.NoError(t, err)

	metadata, err = store.GetClientMetadata(ctx)
	require.NoError(t, err)
	assert.NotContains(t, metadata, "theme")
	assert.Equal(t, true, metadata["onboarding_dismissed"])

	// Nested objects must be merged recursively (RFC 7386), not replaced
	// wholesale, so sibling keys survive a partial nested patch.
	err = store.UpdateClientMetadata(ctx, map[string]any{
		"onboarding": map[string]any{"dismissed": true, "step": "a"},
	})
	require.NoError(t, err)

	err = store.UpdateClientMetadata(ctx, map[string]any{
		"onboarding": map[string]any{"step": "b"},
	})
	require.NoError(t, err)

	metadata, err = store.GetClientMetadata(ctx)
	require.NoError(t, err)
	onboarding, ok := metadata["onboarding"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, onboarding["dismissed"], "sibling key must survive nested patch")
	assert.Equal(t, "b", onboarding["step"])

	// A nil nested value deletes just that nested key.
	err = store.UpdateClientMetadata(ctx, map[string]any{
		"onboarding": map[string]any{"dismissed": nil},
	})
	require.NoError(t, err)

	metadata, err = store.GetClientMetadata(ctx)
	require.NoError(t, err)
	onboarding, ok = metadata["onboarding"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, onboarding, "dismissed")
	assert.Equal(t, "b", onboarding["step"])
}

func TestUpdateClientMetadataRequiresClientConfig(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	err := store.UpdateClientMetadata(ctx, map[string]any{"onboarding_dismissed": true})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNotFound)

	var count int64
	err = store.DB().WithContext(ctx).Model(&tables.TableClientConfig{}).Count(&count).Error
	require.NoError(t, err)
	assert.Zero(t, count)
}

func TestUpdateClientConfigPreservesMetadata(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	err := store.UpdateClientConfig(ctx, &ClientConfig{
		EnableLogging:        new(true),
		InitialPoolSize:      100,
		LogRetentionDays:     30,
		MaxRequestBodySizeMB: 50,
	})
	require.NoError(t, err)

	err = store.UpdateClientMetadata(ctx, map[string]any{"onboarding_dismissed": true})
	require.NoError(t, err)

	err = store.UpdateClientConfig(ctx, &ClientConfig{
		EnableLogging:        new(true),
		InitialPoolSize:      200,
		LogRetentionDays:     60,
		MaxRequestBodySizeMB: 100,
	})
	require.NoError(t, err)

	config, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 200, config.InitialPoolSize)

	metadata, err := store.GetClientMetadata(ctx)
	require.NoError(t, err)
	assert.Equal(t, true, metadata["onboarding_dismissed"])
}

// =============================================================================
// Transaction Tests
// =============================================================================

func TestExecuteTransaction_Success(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	err := store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		// Create budget in transaction
		budget := &tables.TableBudget{
			ID:            "tx-budget",
			MaxLimit:      100.0,
			ResetDuration: "1h",
		}
		return tx.Create(budget).Error
	})
	require.NoError(t, err)

	// Verify budget was created
	result, err := store.GetBudget(ctx, "tx-budget")
	require.NoError(t, err)
	assert.Equal(t, "tx-budget", result.ID)
}

func TestExecuteTransaction_Rollback(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	err := store.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		// Create budget
		budget := &tables.TableBudget{
			ID:            "tx-rollback-budget",
			MaxLimit:      100.0,
			ResetDuration: "1h",
		}
		if err := tx.Create(budget).Error; err != nil {
			return err
		}

		// Force error to trigger rollback
		return assert.AnError
	})
	assert.Error(t, err)

	// Verify budget was NOT created (rolled back)
	_, err = store.GetBudget(ctx, "tx-rollback-budget")
	assert.Error(t, err, "Budget should not exist after rollback")
}

// =============================================================================
// Customer and Team Tests
// =============================================================================

// TestCreateEntity_Customer checks a customer record round-trips through CreateEntity and GetEntity.
func TestCreateEntity_Customer(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	createTestEntity(t, store, tables.EntityTypeCustomer, "customer-test", "Test Customer")

	result, err := store.GetEntity(ctx, tables.EntityTypeCustomer, "customer-test")
	require.NoError(t, err)
	assert.Equal(t, "Test Customer", result.Name)

	_, err = store.GetEntity(ctx, tables.EntityTypeTeam, "customer-test")
	assert.ErrorIs(t, err, ErrNotFound, "ids are scoped to their entity type")
}

// TestUpdateEntityLeavesLinksAlone checks that saving a customer read earlier does not pull a team
// that has since moved to another customer back onto it: links are their own rows.
func TestUpdateEntityLeavesLinksAlone(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	for _, id := range []string{"cust-a", "cust-b"} {
		createTestEntity(t, store, tables.EntityTypeCustomer, id, id)
	}
	createTestEntity(t, store, tables.EntityTypeTeam, "team-1", "team-1")
	require.NoError(t, store.UpsertEntityLink(ctx, &tables.TableEntityLink{
		ChildType: tables.EntityTypeTeam, ChildID: "team-1", ParentType: tables.EntityTypeCustomer, ParentID: "cust-a",
	}))

	customer, err := store.GetEntity(ctx, tables.EntityTypeCustomer, "cust-a")
	require.NoError(t, err)
	children, _, err := store.GetEntities(ctx, EntitiesQueryParams{EntityType: tables.EntityTypeTeam, ParentType: tables.EntityTypeCustomer, ParentID: "cust-a"})
	require.NoError(t, err)
	require.Len(t, children, 1)

	// Move the team to cust-b.
	require.NoError(t, store.DeleteEntityLink(ctx, tables.EntityTypeTeam, "team-1", tables.EntityTypeCustomer, "cust-a"))
	require.NoError(t, store.UpsertEntityLink(ctx, &tables.TableEntityLink{
		ChildType: tables.EntityTypeTeam, ChildID: "team-1", ParentType: tables.EntityTypeCustomer, ParentID: "cust-b",
	}))

	customer.Name = "cust-a renamed"
	require.NoError(t, store.UpdateEntity(ctx, customer))

	links, err := store.GetEntityLinks(ctx, EntityLinksQueryParams{ChildType: tables.EntityTypeTeam, ChildID: "team-1"})
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, "cust-b", links[0].ParentID)

	renamed, err := store.GetEntity(ctx, tables.EntityTypeCustomer, "cust-a")
	require.NoError(t, err)
	assert.Equal(t, "cust-a renamed", renamed.Name)
}

// TestEntityLinkChangesAndClearsParent checks that a team can be moved to another customer and
// detached, as the record update handler does.
func TestEntityLinkChangesAndClearsParent(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	for _, id := range []string{"cust-a", "cust-b"} {
		createTestEntity(t, store, tables.EntityTypeCustomer, id, id)
	}
	createTestEntity(t, store, tables.EntityTypeTeam, "team-1", "team-1")
	link := func(parentID string) *tables.TableEntityLink {
		return &tables.TableEntityLink{ChildType: tables.EntityTypeTeam, ChildID: "team-1", ParentType: tables.EntityTypeCustomer, ParentID: parentID, IsPrimary: true}
	}
	parentOf := func() []tables.TableEntityLink {
		links, err := store.GetEntityLinks(ctx, EntityLinksQueryParams{ChildType: tables.EntityTypeTeam, ChildID: "team-1", ParentType: tables.EntityTypeCustomer})
		require.NoError(t, err)
		return links
	}

	require.NoError(t, store.UpsertEntityLink(ctx, link("cust-a")))
	links := parentOf()
	require.Len(t, links, 1)
	assert.True(t, links[0].IsPrimary, "a link marked primary is stored so")

	// Marking cust-b primary demotes cust-a; dropping cust-a leaves cust-b alone.
	require.NoError(t, store.UpsertEntityLink(ctx, link("cust-b")))
	links = parentOf()
	require.Len(t, links, 2)
	assert.Equal(t, "cust-b", links[0].ParentID)
	assert.True(t, links[0].IsPrimary)
	assert.False(t, links[1].IsPrimary)
	require.NoError(t, store.DeleteEntityLink(ctx, tables.EntityTypeTeam, "team-1", tables.EntityTypeCustomer, "cust-a"))
	links = parentOf()
	require.Len(t, links, 1)
	assert.Equal(t, "cust-b", links[0].ParentID)

	require.NoError(t, store.DeleteEntityLink(ctx, tables.EntityTypeTeam, "team-1", tables.EntityTypeCustomer, "cust-b"))
	assert.Empty(t, parentOf())
}

// TestUpsertEntityLinkMarksNoPrimaryUnasked checks that attaching a parent leaves it an ordinary one, so
// setting or replacing the primary parent never detaches it.
func TestUpsertEntityLinkMarksNoPrimaryUnasked(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"attached", "main"} {
		createTestEntity(t, store, tables.EntityTypeCustomer, id, id)
	}
	createTestEntity(t, store, tables.EntityTypeTeam, "team-1", "team-1")
	for _, l := range []tables.TableEntityLink{{ParentID: "attached"}, {ParentID: "main", IsPrimary: true}} {
		l.ChildType, l.ChildID, l.ParentType = tables.EntityTypeTeam, "team-1", tables.EntityTypeCustomer
		require.NoError(t, store.UpsertEntityLink(ctx, &l))
	}
	links, err := store.GetEntityLinks(ctx, EntityLinksQueryParams{ChildType: tables.EntityTypeTeam, ChildID: "team-1"})
	require.NoError(t, err)
	primary := map[string]bool{}
	for _, l := range links {
		primary[l.ParentID] = l.IsPrimary
	}
	assert.Equal(t, map[string]bool{"attached": false, "main": true}, primary)
}

// TestCreateEntity_Team checks a team record linked into a customer round-trips, and that its
// tri-state content logging decision survives every update.
func TestCreateEntity_Team(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	createTestEntity(t, store, tables.EntityTypeCustomer, "customer-for-team", "Customer For Team")
	team := createTestEntity(t, store, tables.EntityTypeTeam, "team-test", "Test Team")
	require.NoError(t, store.UpsertEntityLink(ctx, &tables.TableEntityLink{
		ChildType: tables.EntityTypeTeam, ChildID: "team-test", ParentType: tables.EntityTypeCustomer, ParentID: "customer-for-team",
	}))

	result, err := store.GetEntity(ctx, tables.EntityTypeTeam, "team-test")
	require.NoError(t, err)
	assert.Equal(t, "Test Team", result.Name)
	assert.Nil(t, result.DisableContentLogging, "a team created without a decision inherits")
	links, err := store.GetEntityLinks(ctx, EntityLinksQueryParams{ChildType: tables.EntityTypeTeam, ChildID: "team-test"})
	require.NoError(t, err)
	require.Len(t, links, 1)
	assert.Equal(t, "customer-for-team", links[0].ParentID)

	// Content logging is tri-state and every state must survive an update, including clearing a
	// decision back to NULL: an update that skipped nil would leave a team stuck on its old choice.
	for _, decision := range []*bool{new(true), new(false), nil} {
		team.DisableContentLogging = decision
		require.NoError(t, store.UpdateEntity(ctx, team))
		result, err = store.GetEntity(ctx, tables.EntityTypeTeam, "team-test")
		require.NoError(t, err)
		assert.Equal(t, decision, result.DisableContentLogging)
	}
}

// =============================================================================
// Ping and Health Tests
// =============================================================================

func TestPing(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	err := store.Ping(ctx)
	assert.NoError(t, err)
}

// =============================================================================
// Error Handling Tests
// =============================================================================

func TestGetBudget_NotFound(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	_, err := store.GetBudget(ctx, "non-existent-budget")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestGetVirtualKey_NotFound(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	_, err := store.GetVirtualKey(ctx, "non-existent-vk")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestGetRateLimit_NotFound(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	_, err := store.GetRateLimit(ctx, "non-existent-rate-limit")
	assert.ErrorIs(t, err, ErrNotFound)
}

// =============================================================================
// Plugin Tests
// =============================================================================

func TestCreateAndGetPlugin(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	plugin := &tables.TablePlugin{
		Name:    "test-plugin",
		Enabled: true,
	}

	err := store.CreatePlugin(ctx, plugin)
	require.NoError(t, err)

	result, err := store.GetPlugin(ctx, "test-plugin")
	require.NoError(t, err)
	assert.Equal(t, "test-plugin", result.Name)
	assert.True(t, result.Enabled)
}

func TestUpsertPlugin(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create plugin
	plugin := &tables.TablePlugin{
		Name:    "upsert-plugin",
		Enabled: true,
	}
	err := store.UpsertPlugin(ctx, plugin)
	require.NoError(t, err)

	// Upsert with update
	plugin.Enabled = false
	err = store.UpsertPlugin(ctx, plugin)
	require.NoError(t, err)

	result, err := store.GetPlugin(ctx, "upsert-plugin")
	require.NoError(t, err)
	assert.False(t, result.Enabled)
}

// TestUpdatePluginPreservesPlacementAndOrder verifies that a UI/API edit, which sends neither
// field because the UI has no control over them, does not clear the stored placement/order.
func TestUpdatePluginPreservesPlacementAndOrder(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	preBuiltin := schemas.PluginPlacementPreBuiltin
	order7 := 7
	require.NoError(t, store.CreatePlugin(ctx, &tables.TablePlugin{
		Name: "ordering-plugin", Enabled: true, Placement: &preBuiltin, Order: &order7,
		Config: map[string]any{"setting": "old"},
	}))

	require.NoError(t, store.UpdatePlugin(ctx, &tables.TablePlugin{
		Name: "ordering-plugin", Enabled: true, Config: map[string]any{"setting": "new"},
	}))

	result, err := store.GetPlugin(ctx, "ordering-plugin")
	require.NoError(t, err)
	require.NotNil(t, result.Placement)
	assert.Equal(t, preBuiltin, *result.Placement)
	require.NotNil(t, result.Order)
	assert.Equal(t, 7, *result.Order)
	assert.Equal(t, map[string]any{"setting": "new"}, result.Config, "the edit itself must still apply")
}

// TestUpdatePluginPreservesSyncState verifies that a UI/API edit, which sets neither field,
// keeps the stored config hash and version. Clearing either makes the next startup read
// config.json as changed and revert the edit.
func TestUpdatePluginPreservesSyncState(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.CreatePlugin(ctx, &tables.TablePlugin{
		Name:       "sync-state-plugin",
		Enabled:    true,
		Version:    3,
		ConfigHash: "hash-from-last-file-sync",
		Config:     map[string]any{"setting": "file-value"},
	}))

	// A UI/API edit: only the fields the form knows about.
	require.NoError(t, store.UpdatePlugin(ctx, &tables.TablePlugin{
		Name:    "sync-state-plugin",
		Enabled: true,
		Config:  map[string]any{"setting": "ui-value"},
	}))

	result, err := store.GetPlugin(ctx, "sync-state-plugin")
	require.NoError(t, err)
	assert.Equal(t, "hash-from-last-file-sync", result.ConfigHash)
	assert.Equal(t, int16(3), result.Version)
	assert.Equal(t, map[string]any{"setting": "ui-value"}, result.Config)
}

// =============================================================================
// Integration Test: Full Virtual Key with Provider Config Flow
// =============================================================================

func TestFullVirtualKeyFlow(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Step 1: Create provider with keys
	providers := map[schemas.ModelProvider]ProviderConfig{"openai": {}}
	keys := map[schemas.ModelProvider][]schemas.Key{
		"openai": {
			{ID: "key-1", Name: "openai-main", Value: *schemas.NewSecretVar("sk-main"), Weight: 1.0},
			{ID: "key-2", Name: "openai-backup", Value: *schemas.NewSecretVar("sk-backup"), Weight: 0.5},
		},
	}
	err := store.UpdateProvidersConfig(ctx, providers, keys)
	require.NoError(t, err)

	// Step 2: Create budget
	budget := &tables.TableBudget{
		ID:            "integration-budget",
		MaxLimit:      500.0,
		ResetDuration: "1M",
	}
	err = store.CreateBudget(ctx, budget)
	require.NoError(t, err)

	// Step 3: Create rate limit
	tokenMax := int64(1000000)
	tokenDuration := "1d"
	rateLimit := &tables.TableRateLimit{
		ID:                 "integration-rate-limit",
		TokenMaxLimit:      &tokenMax,
		TokenResetDuration: &tokenDuration,
	}
	err = store.CreateRateLimit(ctx, rateLimit)
	require.NoError(t, err)

	// Step 4: Create virtual key
	rateLimitID := "integration-rate-limit"
	integrationVKID := "integration-vk"
	vk := &tables.TableVirtualKey{
		ID:          integrationVKID,
		Name:        "Integration Virtual Key",
		Value:       *schemas.NewSecretVar("vk-integration-xyz"),
		IsActive:    schemas.Ptr(true),
		RateLimitID: &rateLimitID,
	}
	err = store.CreateVirtualKey(ctx, vk)
	require.NoError(t, err)

	// Link the existing budget to the VK via FK
	budget.VirtualKeyID = &integrationVKID
	err = store.UpdateBudget(ctx, budget)
	require.NoError(t, err)

	// Step 5: Create provider config with key reference
	weight := 1.0
	pc := &tables.TableVirtualKeyProviderConfig{
		VirtualKeyID: "integration-vk",
		Provider:     "openai",
		Weight:       &weight,
		Keys: []tables.TableKey{
			{Name: "openai-main"},
		},
	}
	err = store.CreateVirtualKeyProviderConfig(ctx, pc)
	require.NoError(t, err)

	// Step 6: Verify complete setup
	result, err := store.GetVirtualKey(ctx, "integration-vk")
	require.NoError(t, err)
	assert.Equal(t, "Integration Virtual Key", result.Name)
	assert.Len(t, result.Budgets, 1)
	assert.NotNil(t, result.RateLimitID)

	configs, err := store.GetVirtualKeyProviderConfigs(ctx, "integration-vk")
	require.NoError(t, err)
	assert.Len(t, configs, 1)
	assert.Equal(t, "openai", configs[0].Provider)
}

// TestGetVirtualKeysUsesInternalPagination verifies that the unpaginated
// virtual-key API still returns every row when the result spans multiple
// internal preload pages.
func TestGetVirtualKeysUsesInternalPagination(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	totalVirtualKeys := virtualKeyInternalPageSize + 5
	createdAt := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < totalVirtualKeys; i++ {
		vk := &tables.TableVirtualKey{
			ID:        fmt.Sprintf("vk-page-%04d", i),
			Name:      fmt.Sprintf("Virtual Key %04d", i),
			Value:     *schemas.NewSecretVar(fmt.Sprintf("vk-value-%04d", i)),
			IsActive:  schemas.Ptr(true),
			CreatedAt: createdAt,
			UpdatedAt: createdAt,
		}
		require.NoError(t, store.CreateVirtualKey(ctx, vk))
	}

	virtualKeys, err := store.GetVirtualKeys(ctx)
	require.NoError(t, err)
	require.Len(t, virtualKeys, totalVirtualKeys)
	require.Equal(t, "vk-page-0000", virtualKeys[0].ID)
	require.Equal(t, fmt.Sprintf("vk-page-%04d", totalVirtualKeys-1), virtualKeys[len(virtualKeys)-1].ID)
}

// =============================================================================
// Helper function tests
// =============================================================================

func TestGetWeight(t *testing.T) {
	// Test nil weight returns default
	assert.Equal(t, 1.0, getWeight(nil))

	// Test explicit weight
	w := 2.5
	assert.Equal(t, 2.5, getWeight(&w))

	// Test zero weight
	zero := 0.0
	assert.Equal(t, 0.0, getWeight(&zero))
}

// =============================================================================
// Concurrent Access Tests
// =============================================================================

func TestMultipleBudgetUpdates(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Create initial budget
	budget := &tables.TableBudget{
		ID:            "multi-update-budget",
		MaxLimit:      100.0,
		ResetDuration: "1h",
		CurrentUsage:  0,
	}
	err := store.CreateBudget(ctx, budget)
	require.NoError(t, err)

	// Simulate multiple sequential updates
	for i := 0; i < 10; i++ {
		b := &tables.TableBudget{
			ID:            "multi-update-budget",
			MaxLimit:      100.0 + float64(i),
			ResetDuration: "1h",
		}
		err := store.UpdateBudget(ctx, b)
		require.NoError(t, err)
	}

	// Verify budget exists and has the last value
	result, err := store.GetBudget(ctx, "multi-update-budget")
	require.NoError(t, err)
	assert.NotNil(t, result)
	assert.Equal(t, 109.0, result.MaxLimit) // 100 + 9
}

// =============================================================================
// Duration Validation Tests (for budgets and rate limits)
// =============================================================================

func TestBudgetDurationFormats(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	validDurations := []string{"30s", "5m", "1h", "1d", "1w", "1M", "1Y"}

	for i, duration := range validDurations {
		budget := &tables.TableBudget{
			ID:            "budget-duration-" + string(rune('a'+i)),
			MaxLimit:      100.0,
			ResetDuration: duration,
		}
		err := store.CreateBudget(ctx, budget)
		assert.NoError(t, err, "Duration %s should be valid", duration)
	}
}

func TestRateLimitDurationFormats(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	validDurations := []string{"30s", "5m", "1h", "1d", "1w", "1M", "1Y"}

	for i, duration := range validDurations {
		tokenMax := int64(1000)
		rateLimit := &tables.TableRateLimit{
			ID:                 "rate-limit-duration-" + string(rune('a'+i)),
			TokenMaxLimit:      &tokenMax,
			TokenResetDuration: &duration,
		}
		err := store.CreateRateLimit(ctx, rateLimit)
		assert.NoError(t, err, "Duration %s should be valid", duration)
	}
}

// =============================================================================
// Prompt Deletion Tests
// =============================================================================

// testPromptTree holds IDs of entities created by createTestPromptTree for verification
type testPromptTree struct {
	FolderID   string
	PromptIDs  []string
	VersionIDs []uint
	SessionIDs []uint
}

// createTestPromptTree creates a folder with 2 prompts, each having 2 versions (with messages) and 1 session (with messages).
func createTestPromptTree(t *testing.T, store *RDBConfigStore, ctx context.Context) testPromptTree {
	t.Helper()

	tree := testPromptTree{}

	// Create folder
	folder := &tables.TableFolder{ID: "folder-1", Name: "Test Folder"}
	require.NoError(t, store.CreateFolder(ctx, folder))
	tree.FolderID = folder.ID

	for i, promptID := range []string{"prompt-1", "prompt-2"} {
		_ = i
		prompt := &tables.TablePrompt{ID: promptID, Name: "Prompt " + promptID, FolderID: &tree.FolderID}
		require.NoError(t, store.CreatePrompt(ctx, prompt))
		tree.PromptIDs = append(tree.PromptIDs, promptID)

		// Create 2 versions with messages
		for v := 0; v < 2; v++ {
			version := &tables.TablePromptVersion{
				PromptID:      promptID,
				CommitMessage: "version commit",
				Messages: []tables.TablePromptVersionMessage{
					{PromptID: promptID, Message: json.RawMessage(`{"role":"user","content":"hello"}`)},
				},
			}
			require.NoError(t, store.CreatePromptVersion(ctx, version))
			tree.VersionIDs = append(tree.VersionIDs, version.ID)
		}

		// Create 1 session with messages
		session := &tables.TablePromptSession{
			PromptID: promptID,
			Name:     "Session " + promptID,
			Messages: []tables.TablePromptSessionMessage{
				{PromptID: promptID, Message: json.RawMessage(`{"role":"user","content":"hi"}`)},
			},
		}
		require.NoError(t, store.CreatePromptSession(ctx, session))
		tree.SessionIDs = append(tree.SessionIDs, session.ID)
	}

	return tree
}

// countRows returns the number of rows in a table
func countRows(t *testing.T, store *RDBConfigStore, model interface{}) int64 {
	t.Helper()
	var count int64
	require.NoError(t, store.DB().Model(model).Count(&count).Error)
	return count
}

func TestDeleteFolder(t *testing.T) {
	t.Run("NotFound", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		err := store.DeleteFolder(ctx, "nonexistent")
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("Empty", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		folder := &tables.TableFolder{ID: "folder-empty", Name: "Empty"}
		require.NoError(t, store.CreateFolder(ctx, folder))

		require.NoError(t, store.DeleteFolder(ctx, "folder-empty"))

		_, err := store.GetFolderByID(ctx, "folder-empty")
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("CascadesAll", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		tree := createTestPromptTree(t, store, ctx)

		// Verify entities exist before deletion
		assert.Greater(t, countRows(t, store, &tables.TablePrompt{}), int64(0))
		assert.Greater(t, countRows(t, store, &tables.TablePromptVersion{}), int64(0))
		assert.Greater(t, countRows(t, store, &tables.TablePromptVersionMessage{}), int64(0))
		assert.Greater(t, countRows(t, store, &tables.TablePromptSession{}), int64(0))
		assert.Greater(t, countRows(t, store, &tables.TablePromptSessionMessage{}), int64(0))

		require.NoError(t, store.DeleteFolder(ctx, tree.FolderID))

		// All child entities should be deleted
		assert.Equal(t, int64(0), countRows(t, store, &tables.TableFolder{}))
		assert.Equal(t, int64(0), countRows(t, store, &tables.TablePrompt{}))
		assert.Equal(t, int64(0), countRows(t, store, &tables.TablePromptVersion{}))
		assert.Equal(t, int64(0), countRows(t, store, &tables.TablePromptVersionMessage{}))
		assert.Equal(t, int64(0), countRows(t, store, &tables.TablePromptSession{}))
		assert.Equal(t, int64(0), countRows(t, store, &tables.TablePromptSessionMessage{}))
	})
}

func TestDeletePrompt(t *testing.T) {
	t.Run("NotFound", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		err := store.DeletePrompt(ctx, "nonexistent")
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("CascadesAll", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		tree := createTestPromptTree(t, store, ctx)

		require.NoError(t, store.DeletePrompt(ctx, tree.PromptIDs[0]))

		// First prompt and its children should be gone
		_, err := store.GetPromptByID(ctx, tree.PromptIDs[0])
		assert.ErrorIs(t, err, ErrNotFound)

		// Second prompt should still exist
		p2, err := store.GetPromptByID(ctx, tree.PromptIDs[1])
		require.NoError(t, err)
		assert.Equal(t, tree.PromptIDs[1], p2.ID)
	})

	t.Run("LeavesFolder", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		tree := createTestPromptTree(t, store, ctx)

		require.NoError(t, store.DeletePrompt(ctx, tree.PromptIDs[0]))

		// Folder should still exist
		folder, err := store.GetFolderByID(ctx, tree.FolderID)
		require.NoError(t, err)
		assert.Equal(t, tree.FolderID, folder.ID)
	})

	t.Run("LeavesSiblings", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		tree := createTestPromptTree(t, store, ctx)

		require.NoError(t, store.DeletePrompt(ctx, tree.PromptIDs[0]))

		// Sibling prompt's versions and sessions should be unaffected
		versions, err := store.GetPromptVersions(ctx, tree.PromptIDs[1])
		require.NoError(t, err)
		assert.Len(t, versions, 2)

		sessions, err := store.GetPromptSessions(ctx, tree.PromptIDs[1])
		require.NoError(t, err)
		assert.Len(t, sessions, 1)
	})
}

func TestDeletePromptVersion(t *testing.T) {
	t.Run("NotFound", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		err := store.DeletePromptVersion(ctx, 99999)
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("NonLatest", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		tree := createTestPromptTree(t, store, ctx)

		// Version at index 0 is v1 (non-latest), index 1 is v2 (latest) for prompt-1
		nonLatestID := tree.VersionIDs[0]
		latestID := tree.VersionIDs[1]

		require.NoError(t, store.DeletePromptVersion(ctx, nonLatestID))

		// Non-latest version should be gone
		_, err := store.GetPromptVersionByID(ctx, nonLatestID)
		assert.ErrorIs(t, err, ErrNotFound)

		// Latest version should still be latest
		latest, err := store.GetPromptVersionByID(ctx, latestID)
		require.NoError(t, err)
		assert.True(t, latest.IsLatest)
	})

	t.Run("LatestPromotesPrevious", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		tree := createTestPromptTree(t, store, ctx)

		// Delete the latest version (index 1 = v2 for prompt-1)
		latestID := tree.VersionIDs[1]
		prevID := tree.VersionIDs[0]

		require.NoError(t, store.DeletePromptVersion(ctx, latestID))

		// Previous version should now be latest
		prev, err := store.GetPromptVersionByID(ctx, prevID)
		require.NoError(t, err)
		assert.True(t, prev.IsLatest)
	})

	t.Run("LeavesPrompt", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		tree := createTestPromptTree(t, store, ctx)

		require.NoError(t, store.DeletePromptVersion(ctx, tree.VersionIDs[0]))

		// Prompt should still exist
		prompt, err := store.GetPromptByID(ctx, tree.PromptIDs[0])
		require.NoError(t, err)
		assert.Equal(t, tree.PromptIDs[0], prompt.ID)
	})
}

func TestDeletePromptSession(t *testing.T) {
	t.Run("NotFound", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		err := store.DeletePromptSession(ctx, 99999)
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("CascadesMessages", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		tree := createTestPromptTree(t, store, ctx)

		sessionID := tree.SessionIDs[0]
		require.NoError(t, store.DeletePromptSession(ctx, sessionID))

		// Session should be gone
		_, err := store.GetPromptSessionByID(ctx, sessionID)
		assert.ErrorIs(t, err, ErrNotFound)

		// Session messages for that session should be gone
		var msgCount int64
		require.NoError(t, store.DB().Model(&tables.TablePromptSessionMessage{}).Where("session_id = ?", sessionID).Count(&msgCount).Error)
		assert.Equal(t, int64(0), msgCount)
	})

	t.Run("LeavesPrompt", func(t *testing.T) {
		store := setupRDBTestStore(t)
		ctx := context.Background()
		tree := createTestPromptTree(t, store, ctx)

		require.NoError(t, store.DeletePromptSession(ctx, tree.SessionIDs[0]))

		// Prompt and versions should still exist
		prompt, err := store.GetPromptByID(ctx, tree.PromptIDs[0])
		require.NoError(t, err)
		assert.Equal(t, tree.PromptIDs[0], prompt.ID)

		versions, err := store.GetPromptVersions(ctx, tree.PromptIDs[0])
		require.NoError(t, err)
		assert.Len(t, versions, 2)
	})
}

// TestUpsertModelPricesBatch_SQLite guards the pricing-sync write path on
// SQLite. Batching these rows into a multi-row INSERT makes GORM emit the
// DEFAULT keyword for the table's many default:null columns, which SQLite
// rejects ("near \"DEFAULT\": syntax error"), so UpsertModelPricesBatch must
// fall back to per-row writes on SQLite. The rows below intentionally leave
// cost columns nil to exercise exactly that case.
func TestUpsertModelPricesBatch_SQLite(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	pricing := []tables.TableModelPricing{
		{Model: "google/gemini-2.5-flash", Provider: "vertex", Mode: "chat", InputCostPerToken: cost(0.000001)},
		{Model: "openai/gpt-4o", Provider: "openai", Mode: "chat"}, // all costs nil
		{Model: "anthropic/claude-3", Provider: "anthropic", Mode: "chat", OutputCostPerToken: cost(0.000015)},
	}

	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 3)

	// Re-upsert with a changed cost to exercise the ON CONFLICT update path.
	pricing[1].InputCostPerToken = cost(0.000005)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err = s.GetModelPrices(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 3) // upsert, not duplicate insert

	var updated *tables.TableModelPricing
	for i := range got {
		if got[i].Model == "openai/gpt-4o" {
			updated = &got[i]
		}
	}
	require.NotNil(t, updated)
	require.NotNil(t, updated.InputCostPerToken)
	assert.InDelta(t, 0.000005, *updated.InputCostPerToken, 1e-9)
}

func TestUpsertModelPricesBatch_WebSearchCostPerRequest_SurvivesResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))
	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	pricing := []tables.TableModelPricing{{Model: "claude-haiku-4-5", Provider: "anthropic", Mode: "chat", WebSearchCostPerRequest: cost(0.01)}}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))
	pricing[0].WebSearchCostPerRequest = cost(0.02)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].WebSearchCostPerRequest)
	assert.InDelta(t, 0.02, *got[0].WebSearchCostPerRequest, 1e-9)
}

func TestUpsertModelPricesBatch_DeferredTierColumns_SurviveResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))
	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	pricing := []tables.TableModelPricing{{Model: "gemini-3.1-pro-preview", Provider: "vertex", Mode: "chat", InputCostPerToken: cost(0.000002)}}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))
	pricing[0].InputCostPerTokenDeferred = cost(0.000001)
	pricing[0].OutputCostPerTokenDeferred = cost(0.000006)
	pricing[0].InputCostPerTokenAbove200kTokensDeferred = cost(0.000002)
	pricing[0].OutputCostPerTokenAbove200kTokensDeferred = cost(0.000009)
	pricing[0].CacheReadInputTokenCostDeferred = cost(0.0000001)
	pricing[0].CacheReadInputTokenCostAbove200kTokensDeferred = cost(0.0000002)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	for name, v := range map[string]*float64{
		"input": got[0].InputCostPerTokenDeferred, "output": got[0].OutputCostPerTokenDeferred,
		"input_above_200k": got[0].InputCostPerTokenAbove200kTokensDeferred, "output_above_200k": got[0].OutputCostPerTokenAbove200kTokensDeferred,
		"cache_read": got[0].CacheReadInputTokenCostDeferred, "cache_read_above_200k": got[0].CacheReadInputTokenCostAbove200kTokensDeferred,
	} {
		require.NotNil(t, v, name)
	}
	assert.InDelta(t, 0.000009, *got[0].OutputCostPerTokenAbove200kTokensDeferred, 1e-12)
}

func TestUpsertModelPricesBatch_MegapixelImageTierColumns_SurviveResync(t *testing.T) {
	// Regression test for pricingSyncUpdateColumns: a column present on
	// TableModelPricing but missing from that explicit update-column list
	// would insert fine on the first sync (Create writes every column) but
	// silently revert to null on the second sync (ON CONFLICT DO UPDATE only
	// touches listed columns).
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	pricing := []tables.TableModelPricing{
		{
			Model:                               "prunaai/p-image-upscale",
			Provider:                            "replicate",
			Mode:                                "image_generation",
			OutputCostPerImage:                  cost(0.005),
			OutputCostPerImageAbove4Megapixels:  cost(0.01),
			OutputCostPerImageAbove8Megapixels:  cost(0.02),
			OutputCostPerImageAbove16Megapixels: cost(0.04),
			OutputCostPerImageAbove32Megapixels: cost(0.06),
			OutputCostPerImageAbove64Megapixels: cost(0.12),
		},
	}

	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	// Re-upsert the same row (simulating the next scheduled datasheet sync)
	// with a changed tier value to exercise the ON CONFLICT update path.
	pricing[0].OutputCostPerImageAbove16Megapixels = cost(0.05)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)

	row := got[0]
	require.NotNil(t, row.OutputCostPerImageAbove4Megapixels)
	require.NotNil(t, row.OutputCostPerImageAbove8Megapixels)
	require.NotNil(t, row.OutputCostPerImageAbove16Megapixels)
	require.NotNil(t, row.OutputCostPerImageAbove32Megapixels)
	require.NotNil(t, row.OutputCostPerImageAbove64Megapixels)
	assert.InDelta(t, 0.01, *row.OutputCostPerImageAbove4Megapixels, 1e-9)
	assert.InDelta(t, 0.02, *row.OutputCostPerImageAbove8Megapixels, 1e-9)
	assert.InDelta(t, 0.05, *row.OutputCostPerImageAbove16Megapixels, 1e-9) // survived resync with the updated value
	assert.InDelta(t, 0.06, *row.OutputCostPerImageAbove32Megapixels, 1e-9)
	assert.InDelta(t, 0.12, *row.OutputCostPerImageAbove64Megapixels, 1e-9)
}

func TestUpsertModelPricesBatch_TimeOfDayColumns_SurviveResync(t *testing.T) {
	// Same pricingSyncUpdateColumns regression as the megapixel test above, for
	// the peak/off-peak columns. peak_hours additionally exercises the
	// serializer:json round-trip, which the plain *float64 columns do not.
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	pricing := []tables.TableModelPricing{
		{
			Model:                 "deepseek-v4-flash",
			Provider:              "deepseek",
			Mode:                  "chat",
			InputCostPerToken:     cost(0.00000044),
			OutputCostPerToken:    cost(0.00000132),
			OffPeakCostMultiplier: cost(0.5),
			PeakHours: &tables.PeakHoursSchedule{
				Timezone: "UTC",
				Windows: []tables.PeakHoursWindow{
					{Days: []int{1, 2, 3, 4, 5}, Start: "01:00", End: "04:00"},
					{Days: []int{1, 2, 3, 4, 5}, Start: "06:00", End: "10:00"},
				},
			},
		},
	}

	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	// Re-upsert the same row (the next scheduled datasheet sync) with BOTH
	// columns changed, to exercise the ON CONFLICT update path. peak_hours has
	// to change too: leaving it identical would let the row keep the value the
	// first insert wrote, so the assertions below would still pass even if
	// peak_hours were missing from pricingSyncUpdateColumns, which is the exact
	// regression this test exists to catch.
	pricing[0].OffPeakCostMultiplier = cost(0.6)
	pricing[0].PeakHours = &tables.PeakHoursSchedule{
		Timezone: "Asia/Shanghai",
		Windows: []tables.PeakHoursWindow{
			{Days: []int{1, 2, 3, 4, 5}, Start: "02:00", End: "05:00"},
		},
	}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)

	row := got[0]
	require.NotNil(t, row.OffPeakCostMultiplier)
	assert.InDelta(t, 0.6, *row.OffPeakCostMultiplier, 1e-9) // survived resync with the updated value

	// Every field below differs from the first insert, so a peak_hours column
	// that never got updated fails here rather than passing by coincidence.
	require.NotNil(t, row.PeakHours)
	assert.Equal(t, "Asia/Shanghai", row.PeakHours.Timezone)
	require.Len(t, row.PeakHours.Windows, 1)
	assert.Equal(t, []int{1, 2, 3, 4, 5}, row.PeakHours.Windows[0].Days)
	assert.Equal(t, "02:00", row.PeakHours.Windows[0].Start)
	assert.Equal(t, "05:00", row.PeakHours.Windows[0].End)
}

// TestUpsertModelPricesBatch_DecisionRateColumns_SurviveResync is the same
// pricingSyncUpdateColumns regression for the decision rate columns: both
// values change on the second upsert so a column missing from the list fails
// here instead of keeping its first value.
// TestUpsertModelPricesBatch_VoiceLiveColumns_SurviveResync pins the Azure Voice Live rates in
// pricingSyncUpdateColumns: the next datasheet sync must update them, not keep the first values.
func TestUpsertModelPricesBatch_VoiceLiveColumns_SurviveResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))
	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	pricing := []tables.TableModelPricing{{
		Model:                            "gpt-realtime",
		Provider:                         "azure",
		Mode:                             "responses",
		InputCostPerTokenVoiceLive:       cost(0.000004),
		OutputCostPerTokenVoiceLive:      cost(0.000016),
		CacheReadInputTokenCostVoiceLive: cost(0.0000004),
		InputCostPerAudioTokenVoiceLive:  cost(0.000032),
		OutputCostPerAudioTokenVoiceLive: cost(0.000064),
		InputCostPerStandardSpeechAudioTokenVoiceLive:  cost(0.000017),
		OutputCostPerStandardSpeechAudioTokenVoiceLive: cost(0.000031),
		InputCostPerCustomSpeechAudioTokenVoiceLive:    cost(0.00004),
		OutputCostPerCustomSpeechAudioTokenVoiceLive:   cost(0.000055),
		OutputCostPerAvatarSecond:                      cost(0.50 / 60),
		OutputCostPerCustomAvatarSecond:                cost(0.60 / 60),
	}}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))
	pricing[0].InputCostPerTokenVoiceLive = cost(0.00000066)
	pricing[0].OutputCostPerTokenVoiceLive = cost(0.00000264)
	pricing[0].CacheReadInputTokenCostVoiceLive = cost(0.00000033)
	pricing[0].InputCostPerAudioTokenVoiceLive = cost(0.000011)
	pricing[0].OutputCostPerAudioTokenVoiceLive = cost(0.000022)
	pricing[0].InputCostPerStandardSpeechAudioTokenVoiceLive = cost(0.000015)
	pricing[0].OutputCostPerStandardSpeechAudioTokenVoiceLive = cost(0.000026)
	pricing[0].InputCostPerCustomSpeechAudioTokenVoiceLive = cost(0.000039)
	pricing[0].OutputCostPerCustomSpeechAudioTokenVoiceLive = cost(0.00005)
	pricing[0].OutputCostPerAvatarSecond = cost(0.70 / 60)
	pricing[0].OutputCostPerCustomAvatarSecond = cost(0.80 / 60)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	row := got[0]
	require.NotNil(t, row.InputCostPerTokenVoiceLive)
	require.NotNil(t, row.OutputCostPerTokenVoiceLive)
	require.NotNil(t, row.CacheReadInputTokenCostVoiceLive)
	require.NotNil(t, row.InputCostPerAudioTokenVoiceLive)
	require.NotNil(t, row.OutputCostPerAudioTokenVoiceLive)
	require.NotNil(t, row.InputCostPerStandardSpeechAudioTokenVoiceLive)
	require.NotNil(t, row.OutputCostPerStandardSpeechAudioTokenVoiceLive)
	require.NotNil(t, row.InputCostPerCustomSpeechAudioTokenVoiceLive)
	require.NotNil(t, row.OutputCostPerCustomSpeechAudioTokenVoiceLive)
	assert.InDelta(t, 0.00000066, *row.InputCostPerTokenVoiceLive, 1e-12)
	assert.InDelta(t, 0.00000264, *row.OutputCostPerTokenVoiceLive, 1e-12)
	assert.InDelta(t, 0.00000033, *row.CacheReadInputTokenCostVoiceLive, 1e-12)
	assert.InDelta(t, 0.000011, *row.InputCostPerAudioTokenVoiceLive, 1e-12)
	assert.InDelta(t, 0.000022, *row.OutputCostPerAudioTokenVoiceLive, 1e-12)
	assert.InDelta(t, 0.000015, *row.InputCostPerStandardSpeechAudioTokenVoiceLive, 1e-12)
	assert.InDelta(t, 0.000026, *row.OutputCostPerStandardSpeechAudioTokenVoiceLive, 1e-12)
	assert.InDelta(t, 0.000039, *row.InputCostPerCustomSpeechAudioTokenVoiceLive, 1e-12)
	assert.InDelta(t, 0.00005, *row.OutputCostPerCustomSpeechAudioTokenVoiceLive, 1e-12)
	require.NotNil(t, row.OutputCostPerAvatarSecond)
	require.NotNil(t, row.OutputCostPerCustomAvatarSecond)
	assert.InDelta(t, 0.70/60, *row.OutputCostPerAvatarSecond, 1e-12)
	assert.InDelta(t, 0.80/60, *row.OutputCostPerCustomAvatarSecond, 1e-12)
}

func TestUpsertModelPricesBatch_DecisionRateColumns_SurviveResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	pricing := []tables.TableModelPricing{{
		Model:                       "gpt-6-luna",
		Provider:                    "openai",
		Mode:                        "chat",
		InputCostPerToken:           cost(0.000002),
		OutputCostPerToken:          cost(0.000008),
		InputCostPerTokenDecisions:  cost(0.0000001),
		OutputCostPerTokenDecisions: cost(0.0000003),
	}}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	pricing[0].InputCostPerTokenDecisions = cost(0.0000002)
	pricing[0].OutputCostPerTokenDecisions = cost(0.0000004)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)

	row := got[0]
	require.NotNil(t, row.InputCostPerTokenDecisions, "input_cost_per_token_decisions missing from pricingSyncUpdateColumns")
	require.NotNil(t, row.OutputCostPerTokenDecisions, "output_cost_per_token_decisions missing from pricingSyncUpdateColumns")
	assert.InDelta(t, 0.0000002, *row.InputCostPerTokenDecisions, 1e-12)
	assert.InDelta(t, 0.0000004, *row.OutputCostPerTokenDecisions, 1e-12)
}

func TestUpsertModelParametersBatch_SQLite(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelParameters{}))

	ctx := context.Background()
	params := []tables.TableModelParameters{
		{Model: "model-a", Data: `{"max_output_tokens":100}`},
		{Model: "model-b", Data: `{"max_output_tokens":200}`},
		{Model: "model-c", Data: `{"max_output_tokens":300}`},
	}

	require.NoError(t, s.UpsertModelParametersBatch(ctx, params))

	got, err := s.GetModelParameters(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 3)

	params[1].Data = `{"max_output_tokens":250}`
	require.NoError(t, s.UpsertModelParametersBatch(ctx, params))

	updated, err := s.GetModelParametersByModel(ctx, "model-b")
	require.NoError(t, err)
	assert.Equal(t, `{"max_output_tokens":250}`, updated.Data)

	require.NoError(t, s.UpsertModelParametersBatch(ctx, []tables.TableModelParameters{
		{Model: "model-b", Data: `{"max_output_tokens":260}`},
		{Model: "model-b", Data: `{"max_output_tokens":270}`},
	}))
	updated, err = s.GetModelParametersByModel(ctx, "model-b")
	require.NoError(t, err)
	assert.Equal(t, `{"max_output_tokens":270}`, updated.Data)

	got, err = s.GetModelParameters(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 3)
}

func testWebhookEndpoint(name string) *tables.TableWebhookEndpoint {
	return &tables.TableWebhookEndpoint{
		Name:   name,
		URL:    "https://93.184.216.34/hook",
		Events: []tables.WebhookEvent{tables.WebhookEventAsyncJobCompleted},
	}
}

func TestWebhookEndpointsPaginated(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	billing := testWebhookEndpoint("billing-hook")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, billing))

	alerts := testWebhookEndpoint("alerts-hook")
	alerts.URL = "https://93.184.216.34/alerts"
	alerts.Events = []tables.WebhookEvent{tables.WebhookEventAsyncJobFailed}
	require.NoError(t, store.CreateWebhookEndpoint(ctx, alerts))

	paused := testWebhookEndpoint("paused-hook")
	paused.Disabled = true
	require.NoError(t, store.CreateWebhookEndpoint(ctx, paused))

	names := func(endpoints []tables.TableWebhookEndpoint) []string {
		out := make([]string, 0, len(endpoints))
		for _, e := range endpoints {
			out = append(out, e.Name)
		}
		return out
	}

	// No filters: everything, creation order, full count.
	all, total, err := store.GetWebhookEndpointsPaginated(ctx, WebhookEndpointsQueryParams{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	assert.Equal(t, []string{"billing-hook", "alerts-hook", "paused-hook"}, names(all))

	// Paging: total stays the full match count.
	page, total, err := store.GetWebhookEndpointsPaginated(ctx, WebhookEndpointsQueryParams{Limit: 1, Offset: 1})
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	assert.Equal(t, []string{"alerts-hook"}, names(page))

	// Search matches name or URL, case-insensitively.
	found, total, err := store.GetWebhookEndpointsPaginated(ctx, WebhookEndpointsQueryParams{Search: "ALERTS", Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	assert.Equal(t, []string{"alerts-hook"}, names(found))

	// Disabled filter is tri-state.
	enabledOnly := false
	found, total, err = store.GetWebhookEndpointsPaginated(ctx, WebhookEndpointsQueryParams{Disabled: &enabledOnly, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Equal(t, []string{"billing-hook", "alerts-hook"}, names(found))

	// Event filter selects subscribers of any requested event.
	found, total, err = store.GetWebhookEndpointsPaginated(ctx, WebhookEndpointsQueryParams{
		Events: []string{string(tables.WebhookEventAsyncJobFailed)},
		Limit:  10,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	assert.Equal(t, []string{"alerts-hook"}, names(found))

	// Filters compose with AND semantics.
	found, total, err = store.GetWebhookEndpointsPaginated(ctx, WebhookEndpointsQueryParams{
		Search:   "hook",
		Disabled: &enabledOnly,
		Events:   []string{string(tables.WebhookEventAsyncJobCompleted)},
		Limit:    10,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	assert.Equal(t, []string{"billing-hook"}, names(found))
}

func TestWebhookEndpointsSearchEscapesLikeWildcards(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.CreateWebhookEndpoint(ctx, testWebhookEndpoint("prod-hook")))
	require.NoError(t, store.CreateWebhookEndpoint(ctx, testWebhookEndpoint("team_hook")))

	names := func(endpoints []tables.TableWebhookEndpoint) []string {
		out := make([]string, 0, len(endpoints))
		for _, e := range endpoints {
			out = append(out, e.Name)
		}
		return out
	}

	// A literal "_" must match only the name that contains one — not act as a
	// single-character LIKE wildcard, which would also match "prod-hook".
	found, total, err := store.GetWebhookEndpointsPaginated(ctx, WebhookEndpointsQueryParams{Search: "_", Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	assert.Equal(t, []string{"team_hook"}, names(found))
}

func TestWebhookEndpointCreate(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoint := testWebhookEndpoint("create-test")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, endpoint))

	// Server generates the ID and a Standard Webhooks style secret, and leaves
	// the plaintext on the struct for one-time display.
	assert.NotEmpty(t, endpoint.ID)
	require.NotNil(t, endpoint.Secret)
	secret := endpoint.Secret.GetValue()
	assert.True(t, strings.HasPrefix(secret, "whsec_"), "secret %q missing whsec_ prefix", secret)
	assert.Len(t, secret, len("whsec_")+44) // base64 of 32 bytes

	fetched, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, "create-test", fetched.Name)
	assert.Equal(t, "https://93.184.216.34/hook", fetched.URL)
	assert.Equal(t, []tables.WebhookEvent{tables.WebhookEventAsyncJobCompleted}, fetched.Events)
	assert.Equal(t, secret, fetched.Secret.GetValue())

	byName, err := store.GetWebhookEndpointByName(ctx, "create-test")
	require.NoError(t, err)
	assert.Equal(t, endpoint.ID, byName.ID)

	// Distinct endpoints get distinct generated secrets.
	second := testWebhookEndpoint("create-test-2")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, second))
	assert.NotEqual(t, secret, second.Secret.GetValue())
}

func TestWebhookEndpointCreateDuplicateName(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.CreateWebhookEndpoint(ctx, testWebhookEndpoint("dup-name")))
	err := store.CreateWebhookEndpoint(ctx, testWebhookEndpoint("dup-name"))
	assert.ErrorIs(t, err, ErrAlreadyExists)
}

func TestWebhookEndpointCreateRejectsUnresolvedSecretRef(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// An env reference that resolves to nothing must never be persisted —
	// deliveries would sign with an empty key. The API never accepts a
	// secret, so a reference can only arrive from config.json.
	endpoint := testWebhookEndpoint("unresolved-ref")
	endpoint.Secret = schemas.NewSecretVar("env.E2E_WEBHOOK_SECRET_THAT_DOES_NOT_EXIST")
	require.True(t, endpoint.Secret.IsFromSecret())

	err := store.CreateWebhookEndpoint(ctx, endpoint)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not resolve")

	// A reference that resolves is kept as the signing key.
	t.Setenv("E2E_WEBHOOK_SECRET_SET", "whsec_from_env")
	resolved := testWebhookEndpoint("resolved-ref")
	resolved.Secret = schemas.NewSecretVar("env.E2E_WEBHOOK_SECRET_SET")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, resolved))
	assert.Equal(t, "whsec_from_env", resolved.Secret.GetValue())
}

func TestWebhookEndpointCreateFailureKeepsCallerPlaintext(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.CreateWebhookEndpoint(ctx, testWebhookEndpoint("plaintext-kept")))

	// A failed create (duplicate name here) must leave the caller's secret
	// as the plaintext it supplied — not the BeforeSave ciphertext — so a
	// retry cannot double-encrypt and persist unusable key material.
	retry := testWebhookEndpoint("plaintext-kept")
	retry.Secret = schemas.NewSecretVar("whsec_caller_supplied")
	err := store.CreateWebhookEndpoint(ctx, retry)
	require.ErrorIs(t, err, ErrAlreadyExists)
	assert.Equal(t, "whsec_caller_supplied", retry.Secret.GetValue())

	// And the retry (under a fresh name) persists a working secret.
	retry.Name = "plaintext-kept-2"
	retry.ID = ""
	require.NoError(t, store.CreateWebhookEndpoint(ctx, retry))
	fetched, err := store.GetWebhookEndpointByID(ctx, retry.ID)
	require.NoError(t, err)
	assert.Equal(t, "whsec_caller_supplied", fetched.Secret.GetValue())
}

func TestWebhookEndpointUpdate(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoint := testWebhookEndpoint("update-test")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, endpoint))
	originalSecret := endpoint.Secret.GetValue()

	// Seed a failure streak without going through hooks.
	require.NoError(t, store.DB().Model(&tables.TableWebhookEndpoint{}).
		Where("id = ?", endpoint.ID).UpdateColumn("consecutive_failures", 7).Error)

	// A non-URL change keeps the failure counter and the stored secret.
	loaded, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	loaded.IncludeResponse = true
	loaded.Events = []tables.WebhookEvent{tables.WebhookEventAsyncJobCompleted, tables.WebhookEventAsyncJobFailed}
	require.NoError(t, store.UpdateWebhookEndpoint(ctx, loaded))

	fetched, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.True(t, fetched.IncludeResponse)
	assert.Len(t, fetched.Events, 2)
	assert.Equal(t, 7, fetched.ConsecutiveFailures)
	assert.Equal(t, originalSecret, fetched.Secret.GetValue(), "update must not touch the signing secret")

	// Changing the URL resets the failure counter.
	fetched.URL = "https://93.184.216.35/hook"
	require.NoError(t, store.UpdateWebhookEndpoint(ctx, fetched))
	fetched, err = store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, "https://93.184.216.35/hook", fetched.URL)
	assert.Equal(t, 0, fetched.ConsecutiveFailures)
}

func TestWebhookEndpointUpdateReenablePreservesFailureCounter(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoint := testWebhookEndpoint("reenable-test")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, endpoint))

	loaded, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	loaded.Disabled = true
	require.NoError(t, store.UpdateWebhookEndpoint(ctx, loaded))
	require.NoError(t, store.DB().Model(&tables.TableWebhookEndpoint{}).
		Where("id = ?", endpoint.ID).UpdateColumn("consecutive_failures", 25).Error)

	disabled, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.True(t, disabled.Disabled)

	disabled.Disabled = false
	require.NoError(t, store.UpdateWebhookEndpoint(ctx, disabled))

	// Re-enabling does not touch the failure counter — only a successful
	// delivery (or a URL change) resets it.
	reenabled, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.False(t, reenabled.Disabled)
	assert.Equal(t, 25, reenabled.ConsecutiveFailures)
}

func TestWebhookEndpointUpdateNotFound(t *testing.T) {
	store := setupRDBTestStore(t)

	endpoint := testWebhookEndpoint("ghost")
	endpoint.ID = "does-not-exist"
	assert.ErrorIs(t, store.UpdateWebhookEndpoint(context.Background(), endpoint), ErrNotFound)
}

func TestWebhookEndpointDelete(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoint := testWebhookEndpoint("delete-test")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, endpoint))

	require.NoError(t, store.DeleteWebhookEndpoint(ctx, endpoint.ID))
	_, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	assert.ErrorIs(t, store.DeleteWebhookEndpoint(ctx, endpoint.ID), ErrNotFound)
}

func TestWebhookEndpointRotateSecret(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoint := testWebhookEndpoint("rotate-test")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, endpoint))
	originalSecret := endpoint.Secret.GetValue()

	rotated, err := store.RotateWebhookEndpointSecret(ctx, endpoint.ID)
	require.NoError(t, err)

	newSecret := rotated.Secret.GetValue()
	assert.True(t, strings.HasPrefix(newSecret, "whsec_"))
	assert.NotEqual(t, originalSecret, newSecret)

	// Rotation is immediate: only the new secret is stored.
	fetched, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, newSecret, fetched.Secret.GetValue())

	_, err = store.RotateWebhookEndpointSecret(ctx, "does-not-exist")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestWebhookEndpointList(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoints, err := store.GetWebhookEndpoints(ctx)
	require.NoError(t, err)
	assert.Empty(t, endpoints)

	require.NoError(t, store.CreateWebhookEndpoint(ctx, testWebhookEndpoint("list-a")))
	require.NoError(t, store.CreateWebhookEndpoint(ctx, testWebhookEndpoint("list-b")))

	endpoints, err = store.GetWebhookEndpoints(ctx)
	require.NoError(t, err)
	assert.Len(t, endpoints, 2)
}

func TestWebhookEndpointUpdatePersistsTuningAndHeaders(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoint := testWebhookEndpoint("update-persist-test")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, endpoint))

	loaded, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	loaded.MaxRetries = 2
	loaded.AttemptTimeoutSeconds = 7
	loaded.MaxConcurrentDeliveries = 3
	loaded.Headers = map[string]schemas.SecretVar{"Authorization": {Val: "Bearer tok"}}
	require.NoError(t, store.UpdateWebhookEndpoint(ctx, loaded))

	fetched, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, fetched.MaxRetries, "updates must persist tuning knobs")
	assert.Equal(t, 7, fetched.AttemptTimeoutSeconds)
	assert.Equal(t, 3, fetched.MaxConcurrentDeliveries)
	require.Len(t, fetched.Headers, 1)
	auth := fetched.Headers["Authorization"]
	assert.Equal(t, "Bearer tok", auth.GetValue())
}

func TestWebhookEndpointRecordFailureAndSuccess(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoint := testWebhookEndpoint("counter-test")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, endpoint))

	failures, err := store.RecordWebhookEndpointFailure(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, failures)
	failures, err = store.RecordWebhookEndpointFailure(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, failures)

	fetched, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, fetched.ConsecutiveFailures)
	assert.NotNil(t, fetched.LastFailureAt)
	assert.Nil(t, fetched.LastSuccessAt)

	require.NoError(t, store.RecordWebhookEndpointSuccess(ctx, endpoint.ID))
	fetched, err = store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, fetched.ConsecutiveFailures)
	assert.NotNil(t, fetched.LastSuccessAt)

	_, err = store.RecordWebhookEndpointFailure(ctx, "does-not-exist")
	assert.ErrorIs(t, err, ErrNotFound)
	assert.ErrorIs(t, store.RecordWebhookEndpointSuccess(ctx, "does-not-exist"), ErrNotFound)
}

func TestWebhookEndpointCounterUpdatesLeaveConfigUntouched(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoint := testWebhookEndpoint("counter-config-test")
	require.NoError(t, store.CreateWebhookEndpoint(ctx, endpoint))
	secret := endpoint.Secret.GetValue()

	before, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)

	_, err = store.RecordWebhookEndpointFailure(ctx, endpoint.ID)
	require.NoError(t, err)
	require.NoError(t, store.RecordWebhookEndpointSuccess(ctx, endpoint.ID))

	after, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, before.UpdatedAt.UnixNano(), after.UpdatedAt.UnixNano(),
		"operational counters must not touch updated_at")
	assert.Equal(t, before.URL, after.URL)
	assert.Equal(t, before.Events, after.Events)
	assert.Equal(t, secret, after.Secret.GetValue(),
		"operational counters must not touch the stored secret")
}

func testWebhookJob(id, endpointID string) *tables.TableWebhookJob {
	return &tables.TableWebhookJob{
		ID:         id,
		EndpointID: endpointID,
		AsyncJobID: "async-job-1",
		Event:      tables.WebhookEventAsyncJobCompleted,
	}
}

// getWebhookJob reads a queue row directly; the store deliberately exposes no
// single-row getter, since workers only ever list-and-claim.
func getWebhookJob(t *testing.T, store *RDBConfigStore, id string) *tables.TableWebhookJob {
	t.Helper()
	var job tables.TableWebhookJob
	require.NoError(t, store.DB().Where("id = ?", id).First(&job).Error)
	return &job
}

// setWebhookJobClaimedUntil forces a job's lease expiry to a fixed time so
// lease expiry can be exercised deterministically without sleeping.
func setWebhookJobClaimedUntil(t *testing.T, store *RDBConfigStore, id string, ts time.Time) {
	t.Helper()
	require.NoError(t, store.DB().Model(&tables.TableWebhookJob{}).
		Where("id = ?", id).UpdateColumn("claimed_until", ts.UTC()).Error)
}

func TestWebhookJobCreateValidation(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	assert.Error(t, store.CreateWebhookJob(ctx, nil))
	assert.Error(t, store.CreateWebhookJob(ctx, &tables.TableWebhookJob{EndpointID: "ep", AsyncJobID: "job", Event: tables.WebhookEventAsyncJobCompleted}))
	assert.Error(t, store.CreateWebhookJob(ctx, &tables.TableWebhookJob{ID: "id", AsyncJobID: "job", Event: tables.WebhookEventAsyncJobCompleted}))
	assert.Error(t, store.CreateWebhookJob(ctx, &tables.TableWebhookJob{ID: "id", EndpointID: "ep", Event: tables.WebhookEventAsyncJobCompleted}))
	assert.Error(t, store.CreateWebhookJob(ctx, &tables.TableWebhookJob{ID: "id", EndpointID: "ep", AsyncJobID: "job", Event: "bogus.event"}))
	// A new job must enter unattempted and unclaimed.
	assert.Error(t, store.CreateWebhookJob(ctx, &tables.TableWebhookJob{ID: "id", EndpointID: "ep", AsyncJobID: "job", Event: tables.WebhookEventAsyncJobCompleted, AttemptCount: 1}))
	assert.Error(t, store.CreateWebhookJob(ctx, &tables.TableWebhookJob{ID: "id", EndpointID: "ep", AsyncJobID: "job", Event: tables.WebhookEventAsyncJobCompleted, ClaimedBy: "node-a"}))
}

func TestWebhookJobCreateDefaultsAndDuplicate(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	job := testWebhookJob("job-1", "ep-1")
	require.NoError(t, store.CreateWebhookJob(ctx, job))
	assert.False(t, job.NextAttemptAt.IsZero(), "zero NextAttemptAt defaults to now (due immediately)")
	assert.False(t, job.CreatedAt.IsZero())

	stored := getWebhookJob(t, store, "job-1")
	assert.Equal(t, 0, stored.AttemptCount)
	assert.Empty(t, stored.ClaimedBy)
	assert.Nil(t, stored.ClaimedUntil)

	// The id doubles as the delivery's wire identifier and must stay unique
	// while a delivery is in flight.
	assert.ErrorIs(t, store.CreateWebhookJob(ctx, testWebhookJob("job-1", "ep-1")), ErrAlreadyExists)
}

func TestWebhookJobClaimRace(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Pin the pool to a single connection so both racers hit the same
	// in-memory database; SQLite serializes writes on that connection, which
	// is precisely the atomicity the conditional UPDATE relies on.
	sqlDB, err := store.DB().DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)

	require.NoError(t, store.CreateWebhookJob(ctx, testWebhookJob("job-1", "ep-1")))

	// Two nodes claim the same job simultaneously: both block on the barrier,
	// then fire together. Exactly one conditional UPDATE may match the still-due
	// row, so exactly one claimer must win.
	nodes := []string{"node-a", "node-b"}
	results := make([]bool, len(nodes))
	errs := make([]error, len(nodes))
	var start sync.WaitGroup
	start.Add(1)
	var done sync.WaitGroup
	for i, node := range nodes {
		done.Add(1)
		go func(i int, node string) {
			defer done.Done()
			start.Wait()
			results[i], errs[i] = store.ClaimWebhookJob(ctx, "job-1", node, time.Now().Add(time.Minute))
		}(i, node)
	}
	start.Done()
	done.Wait()

	for i, node := range nodes {
		require.NoErrorf(t, errs[i], "claim by %s errored", node)
	}
	wins := 0
	for _, won := range results {
		if won {
			wins++
		}
	}
	assert.Equal(t, 1, wins, "exactly one concurrent claimer must win")

	stored := getWebhookJob(t, store, "job-1")
	assert.Contains(t, nodes, stored.ClaimedBy, "the stored claim must belong to a racer")
	require.NotNil(t, stored.ClaimedUntil)
}

func TestWebhookJobClaimLeaseExpiryReclaim(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.CreateWebhookJob(ctx, testWebhookJob("job-1", "ep-1")))
	won, err := store.ClaimWebhookJob(ctx, "job-1", "node-a", time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.True(t, won)

	// The owner dies mid-attempt: its lease lapses and another node reclaims.
	setWebhookJobClaimedUntil(t, store, "job-1", time.Now().Add(-time.Second))
	won, err = store.ClaimWebhookJob(ctx, "job-1", "node-b", time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.True(t, won)
	assert.Equal(t, "node-b", getWebhookJob(t, store, "job-1").ClaimedBy)
}

func TestWebhookJobClaimNotDueRejected(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	job := testWebhookJob("job-1", "ep-1")
	job.NextAttemptAt = time.Now().Add(time.Hour)
	require.NoError(t, store.CreateWebhookJob(ctx, job))

	won, err := store.ClaimWebhookJob(ctx, "job-1", "node-a", time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.False(t, won)

	won, err = store.ClaimWebhookJob(ctx, "missing-job", "node-a", time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.False(t, won)

	// A non-future lease is rejected outright: winning with an already-expired
	// lease would leave the job instantly reclaimable by another worker.
	won, err = store.ClaimWebhookJob(ctx, "job-1", "node-a", time.Now().Add(-time.Second))
	assert.Error(t, err)
	assert.False(t, won)
}

func TestWebhookJobListDue(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Oldest due job, listed first.
	oldest := testWebhookJob("due-oldest", "ep-1")
	oldest.NextAttemptAt = time.Now().Add(-2 * time.Minute)
	require.NoError(t, store.CreateWebhookJob(ctx, oldest))

	newer := testWebhookJob("due-newer", "ep-1")
	newer.NextAttemptAt = time.Now().Add(-time.Minute)
	require.NoError(t, store.CreateWebhookJob(ctx, newer))

	future := testWebhookJob("future", "ep-1")
	future.NextAttemptAt = time.Now().Add(time.Hour)
	require.NoError(t, store.CreateWebhookJob(ctx, future))

	claimed := testWebhookJob("claimed-live", "ep-1")
	claimed.NextAttemptAt = time.Now().Add(-time.Minute)
	require.NoError(t, store.CreateWebhookJob(ctx, claimed))
	won, err := store.ClaimWebhookJob(ctx, "claimed-live", "node-a", time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.True(t, won)

	expired := testWebhookJob("claimed-expired", "ep-1")
	expired.NextAttemptAt = time.Now().Add(-3 * time.Minute)
	require.NoError(t, store.CreateWebhookJob(ctx, expired))
	won, err = store.ClaimWebhookJob(ctx, "claimed-expired", "node-a", time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.True(t, won)
	setWebhookJobClaimedUntil(t, store, "claimed-expired", time.Now().Add(-time.Second))

	due, err := store.ListDueWebhookJobs(ctx, 0)
	require.NoError(t, err)
	ids := make([]string, 0, len(due))
	for _, j := range due {
		ids = append(ids, j.ID)
	}
	assert.Equal(t, []string{"claimed-expired", "due-oldest", "due-newer"}, ids)

	due, err = store.ListDueWebhookJobs(ctx, 1)
	require.NoError(t, err)
	require.Len(t, due, 1)
	assert.Equal(t, "claimed-expired", due[0].ID)
}

// TestWebhookJobUTCDueComparison guards the queue's time handling with the
// UTC timestamps the dispatcher actually writes: SQLite compares datetimes
// as strings, so a due check made with a local-zone now sees a future UTC
// next_attempt_at as already due on any machine east of UTC — which made
// retries fire on the next poll tick instead of after their backoff.
func TestWebhookJobUTCDueComparison(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	future := testWebhookJob("utc-future", "ep-1")
	future.NextAttemptAt = time.Now().UTC().Add(time.Hour)
	require.NoError(t, store.CreateWebhookJob(ctx, future))

	due, err := store.ListDueWebhookJobs(ctx, 0)
	require.NoError(t, err)
	assert.Empty(t, due, "a job due an hour from now must not be listed")

	won, err := store.ClaimWebhookJob(ctx, "utc-future", "node-a", time.Now().UTC().Add(time.Minute))
	require.NoError(t, err)
	assert.False(t, won, "a job due an hour from now must not be claimable")
}

func TestWebhookJobReschedule(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.CreateWebhookJob(ctx, testWebhookJob("job-1", "ep-1")))
	lease := time.Now().Add(time.Minute)
	won, err := store.ClaimWebhookJob(ctx, "job-1", "node-a", lease)
	require.NoError(t, err)
	require.True(t, won)

	// A non-owner cannot reschedule someone else's claim.
	assert.Error(t, store.RescheduleWebhookJob(ctx, "job-1", "node-b", lease, time.Now().Add(5*time.Minute)))

	next := time.Now().Add(5 * time.Minute)
	require.NoError(t, store.RescheduleWebhookJob(ctx, "job-1", "node-a", lease, next))

	stored := getWebhookJob(t, store, "job-1")
	assert.Equal(t, 1, stored.AttemptCount)
	assert.Empty(t, stored.ClaimedBy)
	assert.Nil(t, stored.ClaimedUntil)
	assert.WithinDuration(t, next, stored.NextAttemptAt, time.Second)

	// The claim was released, so a second reschedule has nothing to fence on.
	assert.Error(t, store.RescheduleWebhookJob(ctx, "job-1", "node-a", lease, next))
}

func TestWebhookJobDelete(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.CreateWebhookJob(ctx, testWebhookJob("job-1", "ep-1")))

	// Only the current claim holder can retire a job.
	assert.Error(t, store.DeleteWebhookJob(ctx, "job-1", "node-a", time.Now().Add(time.Minute)))

	lease := time.Now().Add(time.Minute)
	won, err := store.ClaimWebhookJob(ctx, "job-1", "node-a", lease)
	require.NoError(t, err)
	require.True(t, won)
	assert.Error(t, store.DeleteWebhookJob(ctx, "job-1", "node-b", lease))
	require.NoError(t, store.DeleteWebhookJob(ctx, "job-1", "node-a", lease))

	var count int64
	require.NoError(t, store.DB().Model(&tables.TableWebhookJob{}).Where("id = ?", "job-1").Count(&count).Error)
	assert.Zero(t, count)
}

func TestWebhookJobClaimCycleWithEmptyRunnerID(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Single-node mode claims with an empty runner id; the lease alone
	// fences, and fenced writes still match the empty claimed_by.
	require.NoError(t, store.CreateWebhookJob(ctx, testWebhookJob("job-1", "ep-1")))
	lease := time.Now().Add(time.Minute)
	won, err := store.ClaimWebhookJob(ctx, "job-1", "", lease)
	require.NoError(t, err)
	require.True(t, won)

	won, err = store.ClaimWebhookJob(ctx, "job-1", "", time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.False(t, won, "live lease must fence even without runner ids")

	require.NoError(t, store.RescheduleWebhookJob(ctx, "job-1", "", lease, time.Now().Add(time.Minute)))
	assert.Equal(t, 1, getWebhookJob(t, store, "job-1").AttemptCount)
}

func TestWebhookJobStaleOwnerAfterReclaimIsFenced(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	// Same runner reclaims a job after its first lease expired — the stale
	// attempt still holds the OLD lease value, and runner identity alone
	// cannot tell the two claims apart (the single-node runner id is empty).
	require.NoError(t, store.CreateWebhookJob(ctx, testWebhookJob("job-1", "ep-1")))
	staleLease := time.Now().Add(time.Minute)
	won, err := store.ClaimWebhookJob(ctx, "job-1", "", staleLease)
	require.NoError(t, err)
	require.True(t, won)
	setWebhookJobClaimedUntil(t, store, "job-1", time.Now().Add(-time.Second))

	// The expired-lease value in the DB, exactly as the reclaim will see it.
	expiredLease := *getWebhookJob(t, store, "job-1").ClaimedUntil

	newLease := time.Now().Add(time.Minute)
	won, err = store.ClaimWebhookJob(ctx, "job-1", "", newLease)
	require.NoError(t, err)
	require.True(t, won, "expired lease must be reclaimable")

	// The stale owner's terminal mutations must match nothing.
	assert.Error(t, store.RescheduleWebhookJob(ctx, "job-1", "", staleLease, time.Now().Add(time.Minute)))
	assert.Error(t, store.RescheduleWebhookJob(ctx, "job-1", "", expiredLease, time.Now().Add(time.Minute)))
	assert.Error(t, store.DeleteWebhookJob(ctx, "job-1", "", staleLease))
	assert.Error(t, store.DeleteWebhookJob(ctx, "job-1", "", expiredLease))

	stored := getWebhookJob(t, store, "job-1")
	assert.Zero(t, stored.AttemptCount, "stale reschedule must not move the attempt counter")
	require.NotNil(t, stored.ClaimedUntil, "stale delete must not release the live claim")

	// The live claim holder still owns the job.
	require.NoError(t, store.DeleteWebhookJob(ctx, "job-1", "", newLease))
}

func TestClientConfigWebhookConfigRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{
		WebhookConfig: &tables.WebhookConfig{DeliveryHistoryRetentionDays: 90},
	}))
	loaded, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, loaded.WebhookConfig, "webhook settings must survive the database round-trip")
	assert.Equal(t, 90, loaded.WebhookConfig.DeliveryHistoryRetentionDays)

	// Absent settings stay absent rather than becoming a zero-value struct.
	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{}))
	loaded, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.Nil(t, loaded.WebhookConfig)
}

func TestWebhookEndpointTuningRoundTripAndHash(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	endpoint := testWebhookEndpoint("tuning-test")
	endpoint.MaxRetries = 2
	endpoint.RetryBackoffInitialSeconds = 5
	endpoint.AttemptTimeoutSeconds = 3
	require.NoError(t, endpoint.Validate())
	require.NoError(t, store.CreateWebhookEndpoint(ctx, endpoint))

	fetched, err := store.GetWebhookEndpointByID(ctx, endpoint.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, fetched.MaxRetries)
	assert.Equal(t, 5, fetched.RetryBackoffInitialSeconds)
	assert.Equal(t, 3, fetched.AttemptTimeoutSeconds)
	assert.Zero(t, fetched.MaxConcurrentDeliveries, "unset knobs stay zero (worker default)")

	// Tuning participates in change detection for config.json sync.
	baseHash, err := GenerateWebhookEndpointHash(fetched)
	require.NoError(t, err)
	fetched.MaxRetries = 7
	changedHash, err := GenerateWebhookEndpointHash(fetched)
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, changedHash)

	// Negative knobs are rejected at validation.
	invalid := testWebhookEndpoint("tuning-invalid")
	invalid.MaxRetries = -1
	assert.Error(t, invalid.Validate())
}

// TestUpsertModelPricesBatch_InputCostPerQuerySurvivesResync guards the ON CONFLICT DO UPDATE
// column list. Create() writes every column, so a first sync looks correct even when a field is
// missing from pricingSyncUpdateColumns - the value only disappears on the next resync of an
// existing row, which is 24h later in production.
func TestUpsertModelPricesBatch_InputCostPerQuerySurvivesResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	row := tables.TableModelPricing{Model: "rerank-v3.5", Provider: "cohere", Mode: "rerank"}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	row.InputCostPerQuery = cost(0.002)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	var found *tables.TableModelPricing
	for i := range got {
		if got[i].Model == "rerank-v3.5" {
			found = &got[i]
			break
		}
	}
	require.NotNil(t, found)
	require.NotNil(t, found.InputCostPerQuery, "input_cost_per_query missing from pricingSyncUpdateColumns")
	assert.Equal(t, 0.002, *found.InputCostPerQuery)
}

// TestUpsertModelPricesBatch_SizeQualityImageColumnsSurviveResync pins the
// ON CONFLICT DO UPDATE path: a column missing from pricingSyncUpdateColumns is
// written on the initial Create but silently dropped on every later sync of an
// existing row.
func TestUpsertModelPricesBatch_SizeQualityImageColumnsSurviveResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	// First sync: the row exists with none of the new rates set.
	row := tables.TableModelPricing{Model: "gpt-image-1", Provider: "openai", Mode: "image_generation"}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	// Second sync of the same row now carries them, exercising the update path.
	row.OutputCostPerImageAbove1024x1536Pixels = cost(0.001)
	row.OutputCostPerImageAbove1536x1024Pixels = cost(0.002)
	row.OutputCostPerImageAbove1024x1024PixelsLowQuality = cost(0.003)
	row.OutputCostPerImageAbove1024x1536PixelsLowQuality = cost(0.004)
	row.OutputCostPerImageAbove1536x1024PixelsLowQuality = cost(0.005)
	row.OutputCostPerImageAbove1024x1024PixelsMediumQuality = cost(0.006)
	row.OutputCostPerImageAbove1024x1536PixelsMediumQuality = cost(0.007)
	row.OutputCostPerImageAbove1536x1024PixelsMediumQuality = cost(0.008)
	row.OutputCostPerImageAbove1024x1024PixelsHighQuality = cost(0.009)
	row.OutputCostPerImageAbove1024x1536PixelsHighQuality = cost(0.010)
	row.OutputCostPerImageAbove1536x1024PixelsHighQuality = cost(0.011)
	row.OutputCostPerImageAbove1024x1024PixelsStandardQuality = cost(0.012)
	row.OutputCostPerImageAbove1024x1536PixelsStandardQuality = cost(0.013)
	row.OutputCostPerImageAbove1536x1024PixelsStandardQuality = cost(0.014)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	updated := got[0]

	require.NotNil(t, updated.OutputCostPerImageAbove1024x1536Pixels, "OutputCostPerImageAbove1024x1536Pixels was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.001, *updated.OutputCostPerImageAbove1024x1536Pixels, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1536x1024Pixels, "OutputCostPerImageAbove1536x1024Pixels was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.002, *updated.OutputCostPerImageAbove1536x1024Pixels, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1024x1024PixelsLowQuality, "OutputCostPerImageAbove1024x1024PixelsLowQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.003, *updated.OutputCostPerImageAbove1024x1024PixelsLowQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1024x1536PixelsLowQuality, "OutputCostPerImageAbove1024x1536PixelsLowQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.004, *updated.OutputCostPerImageAbove1024x1536PixelsLowQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1536x1024PixelsLowQuality, "OutputCostPerImageAbove1536x1024PixelsLowQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.005, *updated.OutputCostPerImageAbove1536x1024PixelsLowQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1024x1024PixelsMediumQuality, "OutputCostPerImageAbove1024x1024PixelsMediumQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.006, *updated.OutputCostPerImageAbove1024x1024PixelsMediumQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1024x1536PixelsMediumQuality, "OutputCostPerImageAbove1024x1536PixelsMediumQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.007, *updated.OutputCostPerImageAbove1024x1536PixelsMediumQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1536x1024PixelsMediumQuality, "OutputCostPerImageAbove1536x1024PixelsMediumQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.008, *updated.OutputCostPerImageAbove1536x1024PixelsMediumQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1024x1024PixelsHighQuality, "OutputCostPerImageAbove1024x1024PixelsHighQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.009, *updated.OutputCostPerImageAbove1024x1024PixelsHighQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1024x1536PixelsHighQuality, "OutputCostPerImageAbove1024x1536PixelsHighQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.010, *updated.OutputCostPerImageAbove1024x1536PixelsHighQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1536x1024PixelsHighQuality, "OutputCostPerImageAbove1536x1024PixelsHighQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.011, *updated.OutputCostPerImageAbove1536x1024PixelsHighQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1024x1024PixelsStandardQuality, "OutputCostPerImageAbove1024x1024PixelsStandardQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.012, *updated.OutputCostPerImageAbove1024x1024PixelsStandardQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1024x1536PixelsStandardQuality, "OutputCostPerImageAbove1024x1536PixelsStandardQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.013, *updated.OutputCostPerImageAbove1024x1536PixelsStandardQuality, 1e-9)
	require.NotNil(t, updated.OutputCostPerImageAbove1536x1024PixelsStandardQuality, "OutputCostPerImageAbove1536x1024PixelsStandardQuality was dropped by the ON CONFLICT update (missing from pricingSyncUpdateColumns)")
	assert.InDelta(t, 0.014, *updated.OutputCostPerImageAbove1536x1024PixelsStandardQuality, 1e-9)
}

// routingRuleFixture builds a routing rule with one deterministic target.
func routingRuleFixture(id string, priority int, provider string) *tables.TableRoutingRule {
	enabled := true
	model := "gpt-test"
	return &tables.TableRoutingRule{
		ID:            id,
		Name:          id,
		Enabled:       &enabled,
		CelExpression: "true",
		Scope:         "global",
		Priority:      priority,
		Targets: []tables.TableRoutingTarget{
			{Provider: &provider, Model: &model, Weight: 1.0},
		},
	}
}

// TestGenerateRoutingRuleHash_TargetTTFTTimeout: a rule whose targets carry no
// deadline keeps the hash it had before the field existed, and setting one
// changes the hash.
func TestGenerateRoutingRuleHash_TargetTTFTTimeout(t *testing.T) {
	// Hash of this fixture from the implementation before ttft_timeout_ms
	// existed. Comparing two current hashes would not catch a change to it.
	const preTTFTHash = "f9808962adb5bd07a2da3521037890b40ebafbafc61881986c3830f6d362e053"

	rule := *routingRuleFixture("rule-hash", 0, "openai")
	require.NotEmpty(t, rule.Targets)
	rule.Targets = append([]tables.TableRoutingTarget(nil), rule.Targets...)
	unset, err := GenerateRoutingRuleHash(rule)
	require.NoError(t, err)
	require.Equal(t, preTTFTHash, unset, "a target without ttft_timeout_ms must keep its pre-upgrade hash")

	rule.Targets[0].TTFTTimeoutMs = new(1500)
	set, err := GenerateRoutingRuleHash(rule)
	require.NoError(t, err)
	require.NotEqual(t, unset, set, "setting ttft_timeout_ms must change the config hash")

	rule.Targets[0].TTFTTimeoutMs = new(2000)
	changed, err := GenerateRoutingRuleHash(rule)
	require.NoError(t, err)
	require.NotEqual(t, set, changed, "changing ttft_timeout_ms must change the config hash")

	rule.Targets[0].TTFTTimeoutMs = nil
	cleared, err := GenerateRoutingRuleHash(rule)
	require.NoError(t, err)
	require.Equal(t, unset, cleared, "a target without ttft_timeout_ms must keep its pre-upgrade hash")
}

// TestUpsertModelPricesBatch_VideoResolutionColumnsSurviveResync pins the
// ON CONFLICT DO UPDATE path: a column missing from pricingSyncUpdateColumns is
// written on the initial Create but silently dropped on every later sync of an
// existing row.
func TestUpsertModelPricesBatch_VideoResolutionColumnsSurviveResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	row := tables.TableModelPricing{Model: "sora-2-pro", Provider: "openai", Mode: "video_generation"}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	row.OutputCostPerVideoPerSecond480p = cost(0.10)
	row.OutputCostPerVideoPerSecond720p = cost(0.30)
	row.OutputCostPerVideoPerSecond1024p = cost(0.50)
	row.OutputCostPerVideoPerSecond1080p = cost(0.70)
	row.OutputCostPerVideoPerSecond4k = cost(0.60)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	var found *tables.TableModelPricing
	for i := range got {
		if got[i].Model == "sora-2-pro" {
			found = &got[i]
			break
		}
	}
	require.NotNil(t, found)
	require.NotNil(t, found.OutputCostPerVideoPerSecond480p, "output_cost_per_video_per_second_480p missing from pricingSyncUpdateColumns")
	require.NotNil(t, found.OutputCostPerVideoPerSecond720p, "output_cost_per_video_per_second_720p missing from pricingSyncUpdateColumns")
	require.NotNil(t, found.OutputCostPerVideoPerSecond1024p, "output_cost_per_video_per_second_1024p missing from pricingSyncUpdateColumns")
	require.NotNil(t, found.OutputCostPerVideoPerSecond1080p, "output_cost_per_video_per_second_1080p missing from pricingSyncUpdateColumns")
	require.NotNil(t, found.OutputCostPerVideoPerSecond4k, "output_cost_per_video_per_second_4k missing from pricingSyncUpdateColumns")
	assert.Equal(t, 0.10, *found.OutputCostPerVideoPerSecond480p)
	assert.Equal(t, 0.30, *found.OutputCostPerVideoPerSecond720p)
	assert.Equal(t, 0.50, *found.OutputCostPerVideoPerSecond1024p)
	assert.Equal(t, 0.70, *found.OutputCostPerVideoPerSecond1080p)
	assert.Equal(t, 0.60, *found.OutputCostPerVideoPerSecond4k)
}

func TestUpsertModelPricesBatch_VideoTokenColumnSurvivesResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	rate := 0.000007

	row := tables.TableModelPricing{Model: "dreamina-seedance-2-0-260128", Provider: "byteplus", Mode: "video_generation"}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	row.OutputCostPerVideoToken = &rate
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	var found *tables.TableModelPricing
	for i := range got {
		if got[i].Model == "dreamina-seedance-2-0-260128" {
			found = &got[i]
			break
		}
	}
	require.NotNil(t, found)
	require.NotNil(t, found.OutputCostPerVideoToken, "output_cost_per_video_token missing from pricingSyncUpdateColumns")
	assert.Equal(t, rate, *found.OutputCostPerVideoToken)
}

func TestUpsertModelPricesBatch_CacheCreationAbove12hrColumnsSurviveResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))
	ctx := context.Background()

	row := tables.TableModelPricing{Model: "gpt-5.6-sol", Provider: "openai", Mode: "chat"}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	row.CacheCreationInputTokenCostAbove12hr = schemas.Ptr(0.00001)
	row.CacheCreationInputTokenCostAbove12hrAbove272kTokens = schemas.Ptr(0.00002)
	row.CacheCreationInputTokenCostAbove12hrPriority = schemas.Ptr(0.00002)
	row.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority = schemas.Ptr(0.00004)
	row.CacheCreationInputTokenCostAbove12hrFlex = schemas.Ptr(0.000005)
	row.CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex = schemas.Ptr(0.00001)
	row.CacheCreationInputTokenCostAbove12hrUltrafast = schemas.Ptr(0.00015)
	row.CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast = schemas.Ptr(0.0003)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, []tables.TableModelPricing{row}))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	var found *tables.TableModelPricing
	for i := range got {
		if got[i].Model == "gpt-5.6-sol" {
			found = &got[i]
			break
		}
	}
	require.NotNil(t, found)
	for name, v := range map[string]*float64{
		"cache_creation_input_token_cost_above_12hr":                      found.CacheCreationInputTokenCostAbove12hr,
		"cache_creation_input_token_cost_above_12hr_above_272k_tokens":    found.CacheCreationInputTokenCostAbove12hrAbove272kTokens,
		"cache_creation_input_token_cost_above_12hr_priority":             found.CacheCreationInputTokenCostAbove12hrPriority,
		"cache_creation_input_token_cost_above_12hr_above_272k_priority":  found.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority,
		"cache_creation_input_token_cost_above_12hr_flex":                 found.CacheCreationInputTokenCostAbove12hrFlex,
		"cache_creation_input_token_cost_above_12hr_above_272k_flex":      found.CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex,
		"cache_creation_input_token_cost_above_12hr_ultrafast":            found.CacheCreationInputTokenCostAbove12hrUltrafast,
		"cache_creation_input_token_cost_above_12hr_above_272k_ultrafast": found.CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast,
	} {
		assert.NotNil(t, v, "%s missing from pricingSyncUpdateColumns", name)
	}
}

// TestRDBConfigStore_CreatedAtSurvivesConfigSync is the general form of
// TestRDBConfigStore_RoutingRuleCreatedAtSurvivesUpdate. GORM's Save selects every
// column, so any entity rebuilt from config.json — which carries no created_at —
// has its original insert timestamp overwritten with the zero time unless the
// store carries the persisted value forward.
func TestRDBConfigStore_CreatedAtSurvivesConfigSync(t *testing.T) {
	ctx := context.Background()

	// seed inserts the entity and returns its persisted created_at. sync re-saves it
	// shaped exactly the way the config.json reconciler builds one: same ID, changed
	// payload, zero CreatedAt. verify asserts the changed payload actually landed
	// before returning the created_at that survived, so an Update that quietly did
	// nothing cannot pass a case just by leaving the row alone.
	tests := []struct {
		name   string
		seed   func(t *testing.T, store *RDBConfigStore) time.Time
		sync   func(t *testing.T, store *RDBConfigStore)
		verify func(t *testing.T, store *RDBConfigStore) time.Time
	}{
		{
			name: "RateLimit",
			seed: func(t *testing.T, store *RDBConfigStore) time.Time {
				max := int64(1000)
				require.NoError(t, store.CreateRateLimit(ctx, &tables.TableRateLimit{
					ID: "rl-a", TokenMaxLimit: &max, TokenResetDuration: strPtr("1h"),
				}))
				created, err := store.GetRateLimit(ctx, "rl-a")
				require.NoError(t, err)
				return created.CreatedAt
			},
			sync: func(t *testing.T, store *RDBConfigStore) {
				newMax := int64(2000)
				require.NoError(t, store.UpdateRateLimit(ctx, &tables.TableRateLimit{
					ID: "rl-a", TokenMaxLimit: &newMax, TokenResetDuration: strPtr("1h"),
				}))
			},
			verify: func(t *testing.T, store *RDBConfigStore) time.Time {
				got, err := store.GetRateLimit(ctx, "rl-a")
				require.NoError(t, err)
				require.Equal(t, int64(2000), *got.TokenMaxLimit)
				return got.CreatedAt
			},
		},
		// Teams and customers are entity records now; the config sync carries their created_at
		// forward itself (saveRecord in the transport), so UpdateEntity has no case here.
		{
			name: "ModelConfig",
			seed: func(t *testing.T, store *RDBConfigStore) time.Time {
				require.NoError(t, store.CreateModelConfig(ctx, &tables.TableModelConfig{
					ID: "mc-a", ModelName: "gpt-4o", Scope: "global",
				}))
				created, err := store.GetModelConfig(ctx, "global", nil, "gpt-4o", nil)
				require.NoError(t, err)
				return created.CreatedAt
			},
			sync: func(t *testing.T, store *RDBConfigStore) {
				require.NoError(t, store.UpdateModelConfig(ctx, &tables.TableModelConfig{
					ID: "mc-a", ModelName: "gpt-4o", Scope: "global", CalendarAligned: true,
				}))
			},
			verify: func(t *testing.T, store *RDBConfigStore) time.Time {
				got, err := store.GetModelConfig(ctx, "global", nil, "gpt-4o", nil)
				require.NoError(t, err)
				require.True(t, got.CalendarAligned)
				return got.CreatedAt
			},
		},
		{
			name: "PricingOverride",
			seed: func(t *testing.T, store *RDBConfigStore) time.Time {
				require.NoError(t, store.CreatePricingOverride(ctx, &tables.TablePricingOverride{
					ID: "po-a", Name: "Override A", ScopeKind: "global", MatchType: "exact", Pattern: "gpt-4o",
				}))
				created, err := store.GetPricingOverrideByID(ctx, "po-a")
				require.NoError(t, err)
				return created.CreatedAt
			},
			sync: func(t *testing.T, store *RDBConfigStore) {
				require.NoError(t, store.UpdatePricingOverride(ctx, &tables.TablePricingOverride{
					ID: "po-a", Name: "Override A renamed", ScopeKind: "global", MatchType: "exact", Pattern: "gpt-4o",
				}))
			},
			verify: func(t *testing.T, store *RDBConfigStore) time.Time {
				got, err := store.GetPricingOverrideByID(ctx, "po-a")
				require.NoError(t, err)
				require.Equal(t, "Override A renamed", got.Name)
				return got.CreatedAt
			},
		},
		{
			// UpdatePlugin is a delete-and-reinsert, so without a carry-forward
			// created_at is re-stamped to now() rather than zeroed.
			name: "Plugin",
			seed: func(t *testing.T, store *RDBConfigStore) time.Time {
				require.NoError(t, store.CreatePlugin(ctx, &tables.TablePlugin{Name: "plug-a", Enabled: true}))
				created, err := store.GetPlugin(ctx, "plug-a")
				require.NoError(t, err)
				return created.CreatedAt
			},
			sync: func(t *testing.T, store *RDBConfigStore) {
				require.NoError(t, store.UpdatePlugin(ctx, &tables.TablePlugin{Name: "plug-a", Enabled: false}))
			},
			verify: func(t *testing.T, store *RDBConfigStore) time.Time {
				got, err := store.GetPlugin(ctx, "plug-a")
				require.NoError(t, err)
				require.False(t, got.Enabled)
				return got.CreatedAt
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := setupRDBTestStore(t)

			createdAt := tt.seed(t, store)
			require.False(t, createdAt.IsZero())

			tt.sync(t, store)

			syncedAt := tt.verify(t, store)
			require.False(t, syncedAt.IsZero())
			require.Equal(t, createdAt, syncedAt, "created_at must survive a config sync")
		})
	}
}

func TestListExpiredVirtualKeysForDeletion(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	keys := []*tables.TableVirtualKey{
		{ID: "vk-expired-flagged", Name: "expired flagged", Value: *schemas.NewSecretVar("v1"), ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
		{ID: "vk-expired-inactive-flagged", Name: "expired inactive flagged", Value: *schemas.NewSecretVar("v2"), ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true), IsActive: schemas.Ptr(false)},
		{ID: "vk-expired-unset", Name: "expired unset", Value: *schemas.NewSecretVar("v3"), ExpiresAt: &past},
		{ID: "vk-expired-opt-out", Name: "expired opt out", Value: *schemas.NewSecretVar("v7"), ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(false)},
		{ID: "vk-future-flagged", Name: "future flagged", Value: *schemas.NewSecretVar("v4"), ExpiresAt: &future, DeleteAfterExpire: schemas.Ptr(true)},
		{ID: "vk-never-flagged", Name: "never flagged", Value: *schemas.NewSecretVar("v5"), DeleteAfterExpire: schemas.Ptr(true)},
	}
	for _, vk := range keys {
		require.NoError(t, store.CreateVirtualKey(ctx, vk))
	}
	// An omitted flag must round-trip as NULL, not the column default.
	unset, err := store.GetVirtualKey(ctx, "vk-expired-unset")
	require.NoError(t, err)
	assert.Nil(t, unset.DeleteAfterExpire)

	listIDs := func(includeUnset bool) []string {
		got, err := store.ListExpiredVirtualKeysForDeletion(ctx, now, includeUnset)
		require.NoError(t, err)
		var ids []string
		for _, vk := range got {
			ids = append(ids, vk.ID)
			assert.NotEmpty(t, vk.Name)
		}
		sort.Strings(ids)
		return ids
	}

	// Client default off: only explicitly flagged keys.
	assert.Equal(t, []string{"vk-expired-flagged", "vk-expired-inactive-flagged"}, listIDs(false))
	// Client default on: unset keys join, explicit false stays out.
	assert.Equal(t, []string{"vk-expired-flagged", "vk-expired-inactive-flagged", "vk-expired-unset"}, listIDs(true))

	// A key whose expiry is exactly now counts as expired, matching IsExpiredAt.
	boundary := &tables.TableVirtualKey{ID: "vk-boundary", Name: "boundary", Value: *schemas.NewSecretVar("v6"), ExpiresAt: &now, DeleteAfterExpire: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, boundary))
	assert.Len(t, listIDs(false), 3)
}

func TestVirtualKeyDeleteAfterExpireUpdateRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	future := time.Now().UTC().Add(time.Hour)
	vk := &tables.TableVirtualKey{ID: "vk-rt", Name: "rt", Value: *schemas.NewSecretVar("rt"), ExpiresAt: &future, DeleteAfterExpire: schemas.Ptr(true)}
	require.NoError(t, store.CreateVirtualKey(ctx, vk))

	// UpdateVirtualKey uses an explicit column list; NULL must persist through it.
	vk.DeleteAfterExpire = nil
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	got, err := store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Nil(t, got.DeleteAfterExpire)

	vk.DeleteAfterExpire = schemas.Ptr(false)
	require.NoError(t, store.UpdateVirtualKey(ctx, vk))
	got, err = store.GetVirtualKey(ctx, vk.ID)
	require.NoError(t, err)
	require.NotNil(t, got.DeleteAfterExpire)
	assert.False(t, *got.DeleteAfterExpire)
}

func TestDeleteExpiredVirtualKey_RechecksEligibility(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	keys := []*tables.TableVirtualKey{
		{ID: "vk-eligible", Name: "eligible", Value: *schemas.NewSecretVar("e1"), ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(true)},
		// Updated after the scan: the operator cleared the flag or extended the expiry.
		{ID: "vk-opted-out", Name: "opted out", Value: *schemas.NewSecretVar("e2"), ExpiresAt: &past, DeleteAfterExpire: schemas.Ptr(false)},
		{ID: "vk-extended", Name: "extended", Value: *schemas.NewSecretVar("e3"), ExpiresAt: &future, DeleteAfterExpire: schemas.Ptr(true)},
		{ID: "vk-unset", Name: "unset", Value: *schemas.NewSecretVar("e4"), ExpiresAt: &past},
	}
	for _, vk := range keys {
		require.NoError(t, store.CreateVirtualKey(ctx, vk))
	}

	for _, id := range []string{"vk-opted-out", "vk-extended", "vk-unset"} {
		deleted, err := store.DeleteExpiredVirtualKey(ctx, id, now, false)
		require.NoError(t, err)
		assert.Nil(t, deleted, "%s no longer qualifies and must survive", id)
		_, err = store.GetVirtualKey(ctx, id)
		assert.NoError(t, err, "%s was deleted despite being ineligible", id)
	}

	deleted, err := store.DeleteExpiredVirtualKey(ctx, "vk-eligible", now, false)
	require.NoError(t, err)
	require.NotNil(t, deleted)
	assert.Equal(t, "eligible", deleted.Name)
	_, err = store.GetVirtualKey(ctx, "vk-eligible")
	assert.ErrorIs(t, err, ErrNotFound)

	// The job scanned with the default on, but an admin turned it off before the delete:
	// the unset key must follow the current default and survive.
	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{DeleteExpiredVirtualKeys: false}))
	deleted, err = store.DeleteExpiredVirtualKey(ctx, "vk-unset", now, true)
	require.NoError(t, err)
	assert.Nil(t, deleted, "unset key was deleted after the client default was turned off")
	_, err = store.GetVirtualKey(ctx, "vk-unset")
	require.NoError(t, err)

	// An unset flag follows the client default when it is on.
	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{DeleteExpiredVirtualKeys: true}))
	deleted, err = store.DeleteExpiredVirtualKey(ctx, "vk-unset", now, true)
	require.NoError(t, err)
	require.NotNil(t, deleted)

	_, err = store.DeleteExpiredVirtualKey(ctx, "vk-missing", now, true)
	assert.ErrorIs(t, err, ErrNotFound)
}

// TestUpsertModelPricesBatch_PriorityAbove272kCacheCreation_SurvivesResync guards
// the pricingSyncUpdateColumns entry for the priority >272k cache-write column:
// the first sync writes every column, only the ON CONFLICT DO UPDATE of the
// second sync reveals a column missing from the explicit update list.
func TestUpsertModelPricesBatch_PriorityAbove272kCacheCreation_SurvivesResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	pricing := []tables.TableModelPricing{{
		Model: "gpt-6-astra", Provider: "openai", Mode: "responses",
		CacheCreationInputTokenCostPriority:                cost(0.000025),
		CacheCreationInputTokenCostAbove272kTokensPriority: cost(0.00005),
	}}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	pricing[0].CacheCreationInputTokenCostAbove272kTokensPriority = cost(0.00006)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].CacheCreationInputTokenCostAbove272kTokensPriority)
	assert.InDelta(t, 0.00006, *got[0].CacheCreationInputTokenCostAbove272kTokensPriority, 1e-12)
}

// TestUpsertModelPricesBatch_Above100kColumns_SurviveResync guards the
// pricingSyncUpdateColumns entries for the >100k tier columns.
func TestUpsertModelPricesBatch_Above100kColumns_SurviveResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))

	ctx := context.Background()
	pricing := []tables.TableModelPricing{{
		Model: "claude-haiku-5-5", Provider: "anthropic", Mode: "chat",
		InputCostPerToken:                                  new(1e-07),
		InputCostPerTokenAbove100kTokens:                   new(4e-07),
		OutputCostPerTokenAbove100kTokens:                  new(2e-06),
		CacheCreationInputTokenCostAbove100kTokens:         new(5e-07),
		CacheReadInputTokenCostAbove100kTokens:             new(4e-08),
		CacheCreationInputTokenCostAbove1hrAbove100kTokens: new(8e-07),
	}}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	pricing[0].InputCostPerTokenAbove100kTokens = new(5e-07)
	pricing[0].OutputCostPerTokenAbove100kTokens = new(2.5e-06)
	pricing[0].CacheCreationInputTokenCostAbove100kTokens = new(6.25e-07)
	pricing[0].CacheReadInputTokenCostAbove100kTokens = new(5e-08)
	pricing[0].CacheCreationInputTokenCostAbove1hrAbove100kTokens = new(1e-06)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].InputCostPerTokenAbove100kTokens)
	assert.InDelta(t, 5e-07, *got[0].InputCostPerTokenAbove100kTokens, 1e-15)
	require.NotNil(t, got[0].OutputCostPerTokenAbove100kTokens)
	assert.InDelta(t, 2.5e-06, *got[0].OutputCostPerTokenAbove100kTokens, 1e-15)
	require.NotNil(t, got[0].CacheCreationInputTokenCostAbove100kTokens)
	assert.InDelta(t, 6.25e-07, *got[0].CacheCreationInputTokenCostAbove100kTokens, 1e-15)
	require.NotNil(t, got[0].CacheReadInputTokenCostAbove100kTokens)
	assert.InDelta(t, 5e-08, *got[0].CacheReadInputTokenCostAbove100kTokens, 1e-15)
	require.NotNil(t, got[0].CacheCreationInputTokenCostAbove1hrAbove100kTokens)
	assert.InDelta(t, 1e-06, *got[0].CacheCreationInputTokenCostAbove1hrAbove100kTokens, 1e-15)
}

// TestProviderInjectedToolsRoundTrip pins injected_tools through every provider write
// path (bulk upsert, add, update) and both read paths, including clearing it.
func TestProviderInjectedToolsRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	webSearch := []schemas.InjectedTool{
		{Name: "web_search", MCPClientName: "tavily", ToolName: "search"},
		{Name: "read_page", MCPClientName: "fetcher", ToolName: "fetch"},
	}

	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		schemas.OpenAI: {InjectedTools: webSearch},
	}, nil))
	all, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, webSearch, all[schemas.OpenAI].InjectedTools)

	require.NoError(t, store.AddProvider(ctx, schemas.Anthropic, ProviderConfig{InjectedTools: webSearch}))
	got, err := store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	assert.Equal(t, webSearch, got.InjectedTools)

	require.NoError(t, store.UpdateProvider(ctx, schemas.Anthropic, ProviderConfig{}))
	got, err = store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	assert.Nil(t, got.InjectedTools, "updating with a nil block must clear the stored column")

	require.NoError(t, store.UpdateProvider(ctx, schemas.Anthropic, ProviderConfig{InjectedTools: webSearch}))
	require.NoError(t, store.UpdateProvider(ctx, schemas.Anthropic, ProviderConfig{InjectedTools: []schemas.InjectedTool{}}))
	got, err = store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	assert.Empty(t, got.InjectedTools, "an empty list clears the stored column too")
}

// TestProviderPassthroughRoundTrip pins passthrough through every provider write path and
// both read paths. An empty allowlist must come back as a policy: it forwards nothing,
// which is not the same as no policy, which forwards every route.
func TestProviderPassthroughRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	policy := &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{
		{Methods: []string{"POST"}, Path: "/v1/chat/completions"},
		{Methods: []string{"GET", "DELETE"}, Path: "/v1/files/*"},
	}}

	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		schemas.OpenAI: {Passthrough: policy},
	}, nil))
	all, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, policy, all[schemas.OpenAI].Passthrough)

	require.NoError(t, store.AddProvider(ctx, schemas.Anthropic, ProviderConfig{Passthrough: policy}))
	got, err := store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	assert.Equal(t, policy, got.Passthrough)

	require.NoError(t, store.UpdateProvider(ctx, schemas.Anthropic, ProviderConfig{Passthrough: &schemas.PassthroughPolicy{AllowedRoutes: []schemas.PassthroughRouteRule{}}}))
	got, err = store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	require.NotNil(t, got.Passthrough, "an empty allowlist must survive the round trip as a policy")
	assert.Empty(t, got.Passthrough.AllowedRoutes)

	require.NoError(t, store.UpdateProvider(ctx, schemas.Anthropic, ProviderConfig{}))
	got, err = store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	assert.Nil(t, got.Passthrough, "updating with a nil policy must clear the stored column")
}

func TestProviderOnClientDisconnectRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	policy := &schemas.ClientDisconnectPolicy{Unary: schemas.ClientDisconnectCompleteIfBilled, Stream: schemas.ClientDisconnectComplete}

	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{
		schemas.Vertex: {OnClientDisconnect: policy},
	}, nil))
	all, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, policy, all[schemas.Vertex].OnClientDisconnect)

	require.NoError(t, store.AddProvider(ctx, schemas.Anthropic, ProviderConfig{OnClientDisconnect: policy}))
	got, err := store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	assert.Equal(t, policy, got.OnClientDisconnect)

	require.NoError(t, store.UpdateProvider(ctx, schemas.Anthropic, ProviderConfig{}))
	got, err = store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	assert.Nil(t, got.OnClientDisconnect, "updating with a nil policy must clear the stored column")
}

func TestUpdateClientConfig_CompatConvertDecisionToResponsesRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	base := func(enabled bool) *ClientConfig {
		return &ClientConfig{
			EnableLogging:        new(true),
			InitialPoolSize:      100,
			LogRetentionDays:     30,
			MaxRequestBodySizeMB: 50,
			Compat:               CompatConfig{ConvertDecisionToResponses: enabled},
		}
	}

	require.NoError(t, store.UpdateClientConfig(ctx, base(true)))
	result, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.True(t, result.Compat.ConvertDecisionToResponses, "enabling the toggle must persist")

	require.NoError(t, store.UpdateClientConfig(ctx, base(false)))
	result, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.False(t, result.Compat.ConvertDecisionToResponses, "disabling the toggle must persist")
}

func TestGenerateClientConfigHash_CompatConvertDecisionToResponses(t *testing.T) {
	on := &ClientConfig{InitialPoolSize: 100, Compat: CompatConfig{ConvertDecisionToResponses: true}}
	off := &ClientConfig{InitialPoolSize: 100}
	onHash, err := on.GenerateClientConfigHash()
	require.NoError(t, err)
	offHash, err := off.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, onHash, offHash, "toggling convert_decision_to_responses must change the hash")
}

// TestClientConfigUnmarshal_CompatConvertDecisionToResponsesDefaultsOff pins that,
// unlike the other compat toggles, decision emulation stays off when config.json
// omits it - both when compat is absent and when it is present without the field.
func TestClientConfigUnmarshal_CompatConvertDecisionToResponsesDefaultsOff(t *testing.T) {
	for name, raw := range map[string]string{
		"compat absent":      `{}`,
		"field absent":       `{"compat": {"convert_text_to_chat": true}}`,
		"explicitly enabled": `{"compat": {"convert_decision_to_responses": true}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var c ClientConfig
			require.NoError(t, json.Unmarshal([]byte(raw), &c))
			assert.Equal(t, name == "explicitly enabled", c.Compat.ConvertDecisionToResponses)
		})
	}
}

// TestA2ARawCaptureConfigRoundTrip verifies persistence and hash parity for raw capture.
func TestA2ARawCaptureConfigRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	config := &ClientConfig{}
	require.NoError(t, store.UpdateClientConfig(ctx, config))
	config, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	config.A2AStoreRawRequestResponse = true
	require.NoError(t, store.UpdateClientConfig(ctx, config))
	found, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.True(t, found.A2AStoreRawRequestResponse)
	want, err := config.GenerateClientConfigHash()
	require.NoError(t, err)
	got, err := found.GenerateClientConfigHash()
	require.NoError(t, err)
	require.Equal(t, want, got)
	config.A2AStoreRawRequestResponse = false
	other, err := config.GenerateClientConfigHash()
	require.NoError(t, err)
	require.NotEqual(t, want, other)
}

// TestGenerateClientConfigHash_SkillsExternalClientURL keeps unset hashes stable and distinguishes configured URLs.
func TestGenerateClientConfigHash_SkillsExternalClientURL(t *testing.T) {
	base := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30}
	baseHash, err := base.GenerateClientConfigHash()
	require.NoError(t, err)

	// An explicit empty URL must differ from omission so file reconciliation
	// can disable a URL previously configured through the dashboard or migration.
	unset := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30, SkillsExternalClientURL: schemas.NewSecretVar("")}
	unsetHash, err := unset.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, unsetHash)

	// A configured URL is a meaningful config change.
	withURL := &ClientConfig{InitialPoolSize: 100, LogRetentionDays: 30, SkillsExternalClientURL: schemas.NewSecretVar("https://bifrost.example.com")}
	urlHash, err := withURL.GenerateClientConfigHash()
	require.NoError(t, err)
	assert.NotEqual(t, baseHash, urlHash)
	t.Setenv("BIFROST_SKILLS_URL_TEST", "https://skills.example")
	store := setupRDBTestStore(t)
	require.NoError(t, store.UpdateClientConfig(context.Background(), base))
	withEnv, err := store.GetClientConfig(context.Background())
	require.NoError(t, err)
	withEnv.SkillsExternalClientURL = schemas.NewSecretVar("env.BIFROST_SKILLS_URL_TEST")
	require.NoError(t, store.UpdateClientConfig(context.Background(), withEnv))
	stored, err := store.GetClientConfig(context.Background())
	require.NoError(t, err)
	require.Equal(t, "env.BIFROST_SKILLS_URL_TEST", stored.SkillsExternalClientURL.GetRawRef())
	require.Equal(t, "https://skills.example", stored.SkillsExternalClientURL.GetValue())
	wantHash, err := withEnv.GenerateClientConfigHash()
	require.NoError(t, err)
	gotHash, err := stored.GenerateClientConfigHash()
	require.NoError(t, err)
	require.Equal(t, wantHash, gotHash)
	redacted := stored.Redacted()
	require.NotEqual(t, "https://skills.example", redacted.SkillsExternalClientURL.GetValue())
	require.Equal(t, "env.BIFROST_SKILLS_URL_TEST", redacted.SkillsExternalClientURL.GetRawRef())
}

// TestValidateOpenAPIURL accepts the default (empty), an http(s) URL, or a path
// that stays inside the app directory, and refuses everything else.
func TestValidateOpenAPIURL(t *testing.T) {
	for _, value := range []string{"", "  ", "https://raw.githubusercontent.com/maximhq/bifrost/refs/heads/dev/docs/openapi/openapi.json", "http://mirror.internal:8080/openapi.json", "openapi.json", "specs/openapi.yaml", "./specs/../openapi.json"} {
		require.NoError(t, ValidateOpenAPIURL(value), value)
	}
	for _, value := range []string{"/etc/bifrost/openapi.json", "../openapi.json", "specs/../../openapi.json", "ftp://example.com/spec", "file:///etc/passwd", "https://", strings.Repeat("a", MaxOpenAPIURLLength+1)} {
		require.Error(t, ValidateOpenAPIURL(value), value)
	}
}

// TestValidatePublicBaseURL permits public base paths and rejects credential-bearing components without echoing input.
func TestValidatePublicBaseURL(t *testing.T) {
	for _, value := range []string{"", "https://skills.example/path", "http://localhost:8080", "https://example.com/path%23section", "http://[::1]:8080"} {
		require.NoError(t, ValidatePublicBaseURL(value))
	}
	for _, value := range []string{"https://user:password@example.com", "https://example.com?token=private", "https://example.com?", "https://example.com#private", "ftp://example.com", "not a URL", "https://:8080", "https://example.com#"} {
		err := ValidatePublicBaseURL(value)
		require.Error(t, err, value)
		require.NotContains(t, err.Error(), value)
	}
}

// The public URL settings accept exactly what their varchar columns store: a URL
// of MaxPublicURLLength characters is accepted, one longer is refused before it
// reaches UpdateClientConfig, and every column holding one is that wide.
func TestValidatePublicBaseURLLengthMatchesColumns(t *testing.T) {
	prefix := "https://example.com/"
	require.NoError(t, ValidatePublicBaseURL(prefix+strings.Repeat("a", MaxPublicURLLength-len(prefix))))
	err := ValidatePublicBaseURL(prefix + strings.Repeat("a", MaxPublicURLLength-len(prefix)+1))
	require.ErrorContains(t, err, "at most 512 characters")

	columns := map[string]string{"BifrostURL": "", "MCPExternalClientURL": "", "SkillsExternalClientURL": "", "A2AExternalClientURL": ""}
	typ := reflect.TypeOf(tables.TableClientConfig{})
	for name := range columns {
		field, ok := typ.FieldByName(name)
		require.True(t, ok, name)
		require.Contains(t, field.Tag.Get("gorm"), fmt.Sprintf("varchar(%d)", MaxPublicURLLength), "%s's column width must match the limit validation applies", name)
	}
}

// vkMetadataPGSchema keeps these tests' tables apart from the shared test schema, so the whole
// schema can be dropped afterwards.
const vkMetadataPGSchema = "configstore_vk_metadata_test"

// vkMetadataStoreBackends returns the SQLite store and, when the local test Postgres is reachable,
// a Postgres store with the virtual key tables. The metadata filter is dialect-specific SQL, so
// both must agree.
func vkMetadataStoreBackends(t *testing.T) map[string]*RDBConfigStore {
	t.Helper()
	backends := map[string]*RDBConfigStore{"sqlite": setupRDBTestStore(t)}
	if pg := trySetupPostgresVKMetadataStore(t); pg != nil {
		backends["postgres"] = pg
	}
	return backends
}

// trySetupPostgresVKMetadataStore returns a Postgres store in its own schema, or nil when the
// local test Postgres is not reachable. Once the server answers, any setup error (schema
// creation, migration) fails the test instead of quietly dropping the Postgres backend, so the
// dialect-specific metadata filter cannot go untested while the run still passes on SQLite.
func trySetupPostgresVKMetadataStore(t *testing.T) *RDBConfigStore {
	t.Helper()
	s := trySetupPostgresSchemaStore(t, vkMetadataPGSchema,
		&tables.TableRateLimit{},
		&tables.TableProvider{},
		&tables.TableKey{},
		&tables.TableMCPClient{},
		&tables.TableVirtualKey{},
		&tables.TableVirtualKeyProviderConfig{},
		&tables.TableVirtualKeyProviderConfigKey{},
		// Budgets reference keys and provider configs, so they come after both.
		&tables.TableBudget{},
		&tables.TableVirtualKeyMCPConfig{},
		&tables.TableAgentRegistration{},
		&tables.TableVirtualKeyAgentGrant{},
		&tables.TableRelay{},
		&tables.TableRelayRoute{},
		&tables.TableVirtualKeyRelayGrant{},
		&tables.TableEntityType{},
		&tables.TableEntity{},
		&tables.TableEntityLink{},
	)
	if s == nil {
		return nil
	}
	require.NoError(t, s.DB().SetupJoinTable(&tables.TableVirtualKeyProviderConfig{}, "Keys", &tables.TableVirtualKeyProviderConfigKey{}))
	return s
}

// trySetupPostgresSchemaStore returns a Postgres store whose tables for models live in their own
// schema, dropped on cleanup, or nil when the local test Postgres is not reachable.
func trySetupPostgresSchemaStore(t *testing.T, schema string, models ...interface{}) *RDBConfigStore {
	t.Helper()
	db, err := gorm.Open(postgres.Open(strings.Replace(postgresDSN, pgTestSchema, schema, 1)), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil
	}
	if sqlDB.Ping() != nil {
		_ = sqlDB.Close()
		return nil
	}
	// Registered before the schema statements so the connection is closed even if they fail.
	t.Cleanup(func() {
		_ = db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE").Error
		_ = sqlDB.Close()
	})
	require.NoError(t, db.Exec("DROP SCHEMA IF EXISTS "+schema+" CASCADE").Error)
	require.NoError(t, db.Exec("CREATE SCHEMA "+schema).Error)
	require.NoError(t, db.AutoMigrate(models...))
	s := &RDBConfigStore{logger: nil}
	s.db.Store(db)
	s.migrateOnFreshFn = func(ctx context.Context, fn func(context.Context, *gorm.DB) error) error {
		return fn(ctx, s.DB())
	}
	s.refreshPoolFn = func(ctx context.Context) error { return nil }
	return s
}

func TestGetVirtualKeysPaginated_MetadataFiltersAndSearch(t *testing.T) {
	for name, store := range vkMetadataStoreBackends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			seed := []*tables.TableVirtualKey{
				{ID: "vk-md-a", Name: "alpha", Value: *schemas.NewSecretVar("vk-md-a-val"), Metadata: map[string]string{"cost_center": "cc-42", "env": "prod"}},
				{ID: "vk-md-b", Name: "bravo", Value: *schemas.NewSecretVar("vk-md-b-val"), Metadata: map[string]string{"cost_center": "cc-42", "env": "dev"}},
				{ID: "vk-md-c", Name: "charlie", Value: *schemas.NewSecretVar("vk-md-c-val"), Metadata: map[string]string{"cost_center": "cc-7", "owner.email": "Ops@Example.com", "quote": `say "hi"`}},
				{ID: "vk-md-none", Name: "delta", Value: *schemas.NewSecretVar("vk-md-none-val")},
				{ID: "vk-md-amp", Name: "echo", Value: *schemas.NewSecretVar("vk-md-amp-val"), Metadata: map[string]string{"vendor": "AT&T <us>"}},
			}
			for _, vk := range seed {
				require.NoError(t, store.CreateVirtualKey(ctx, vk))
			}

			tests := []struct {
				name    string
				params  VirtualKeyQueryParams
				wantIDs []string
			}{
				{name: "one pair", params: VirtualKeyQueryParams{MetadataFilters: map[string]string{"cost_center": "cc-42"}}, wantIDs: []string{"vk-md-a", "vk-md-b"}},
				{name: "pairs AND together", params: VirtualKeyQueryParams{MetadataFilters: map[string]string{"cost_center": "cc-42", "env": "prod"}}, wantIDs: []string{"vk-md-a"}},
				{name: "dotted key", params: VirtualKeyQueryParams{MetadataFilters: map[string]string{"owner.email": "Ops@Example.com"}}, wantIDs: []string{"vk-md-c"}},
				{name: "value with quotes", params: VirtualKeyQueryParams{MetadataFilters: map[string]string{"quote": `say "hi"`}}, wantIDs: []string{"vk-md-c"}},
				{name: "value match is exact", params: VirtualKeyQueryParams{MetadataFilters: map[string]string{"cost_center": "cc-4"}}, wantIDs: nil},
				{name: "unknown key", params: VirtualKeyQueryParams{MetadataFilters: map[string]string{"team": "x"}}, wantIDs: nil},
				{name: "invalid key matches nothing", params: VirtualKeyQueryParams{MetadataFilters: map[string]string{`a" OR 1=1 --`: "x"}}, wantIDs: nil},
				{name: "filter narrows search", params: VirtualKeyQueryParams{Search: "a", MetadataFilters: map[string]string{"env": "dev"}}, wantIDs: []string{"vk-md-b"}},
				{name: "search matches metadata value", params: VirtualKeyQueryParams{Search: "cc-7"}, wantIDs: []string{"vk-md-c"}},
				{name: "search on metadata is case-insensitive", params: VirtualKeyQueryParams{Search: "ops@example"}, wantIDs: []string{"vk-md-c"}},
				// The stored JSON escapes &, < and >, so the search term must be matched in that encoding.
				{name: "search matches metadata values with & and <", params: VirtualKeyQueryParams{Search: "at&t <us"}, wantIDs: []string{"vk-md-amp"}},
				// LIKE metacharacters in the term match literally: "cc_7" must not match "cc-7".
				{name: "search treats _ literally in metadata", params: VirtualKeyQueryParams{Search: "cc_7"}, wantIDs: nil},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					vks, total, err := store.GetVirtualKeysPaginated(ctx, tt.params)
					require.NoError(t, err)
					var got []string
					for _, vk := range vks {
						got = append(got, vk.ID)
					}
					sort.Strings(got)
					assert.Equal(t, tt.wantIDs, got)
					assert.Equal(t, int64(len(tt.wantIDs)), total)
				})
			}
		})
	}
}

// TestDeleteAbandonedOauthConfigs pins which oauth_configs rows the sweep may
// remove: only 'pending'/'failed' rows past the grace period with no MCP
// client, live flow, or token pointing at them.
func TestDeleteAbandonedOauthConfigs(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	db := store.DB().WithContext(ctx)
	require.NoError(t, db.AutoMigrate(&tables.TableOauthConfig{}))

	old := time.Now().Add(-2 * time.Hour)
	seedConfig := func(id, status string, createdAt time.Time) {
		require.NoError(t, db.Create(&tables.TableOauthConfig{
			ID: id, Status: status, RedirectURI: "http://localhost/api/oauth/callback", CreatedAt: createdAt,
		}).Error)
	}
	seedFlow := func(id, configID string, expiresAt time.Time) {
		require.NoError(t, db.Create(&tables.TableMCPOauthFlow{
			ID: id, State: "state-" + id, OauthConfigID: configID, FlowMode: "admin", Status: "pending", ExpiresAt: expiresAt,
		}).Error)
	}

	seedConfig("abandoned-pending", "pending", old)
	seedConfig("abandoned-failed", "failed", old)
	seedConfig("expired-flow", "pending", old)
	seedFlow("flow-expired", "expired-flow", old)
	seedConfig("young-pending", "pending", time.Now())
	seedConfig("live-flow", "pending", old)
	seedFlow("flow-live", "live-flow", time.Now().Add(10*time.Minute))
	seedConfig("authorized", "authorized", old)
	seedConfig("has-token", "failed", old)
	require.NoError(t, db.Create(&tables.TableMCPOauthToken{
		ID: "tok-1", AuthMode: "shared", OauthConfigID: "has-token", Status: "active", AccessToken: "x", TokenType: "Bearer",
	}).Error)
	seedConfig("linked", "pending", old)
	linkedID := "linked"
	require.NoError(t, db.Create(&tables.TableMCPClient{
		ClientID: "linked-client", Name: "linked", ConnectionType: "http", AuthType: "oauth", OauthConfigID: &linkedID,
	}).Error)

	n, err := store.DeleteAbandonedOauthConfigs(ctx, 0)
	require.NoError(t, err)
	assert.Zero(t, n, "non-positive grace must be a no-op")

	n, err = store.DeleteAbandonedOauthConfigs(ctx, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, int64(3), n)

	var remaining []string
	require.NoError(t, db.Model(&tables.TableOauthConfig{}).Order("id").Pluck("id", &remaining).Error)
	assert.Equal(t, []string{"authorized", "has-token", "linked", "live-flow", "young-pending"}, remaining)
}

// TestDeleteAbandonedOauthConfigs_BoundedBatch pins that one call removes at
// most one batch, so a backlog larger than the database's bound-parameter
// limit cannot wedge the sweep; later ticks drain the rest.
func TestDeleteAbandonedOauthConfigs_BoundedBatch(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	db := store.DB().WithContext(ctx)
	require.NoError(t, db.AutoMigrate(&tables.TableOauthConfig{}))

	old := time.Now().Add(-2 * time.Hour)
	configs := make([]tables.TableOauthConfig, abandonedOauthConfigSweepBatch+1)
	for i := range configs {
		configs[i] = tables.TableOauthConfig{
			ID: fmt.Sprintf("abandoned-%04d", i), Status: "pending", RedirectURI: "http://localhost/api/oauth/callback", CreatedAt: old,
		}
	}
	require.NoError(t, db.CreateInBatches(configs, 100).Error)

	n, err := store.DeleteAbandonedOauthConfigs(ctx, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, int64(abandonedOauthConfigSweepBatch), n, "one call must delete at most one batch")

	n, err = store.DeleteAbandonedOauthConfigs(ctx, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n, "the next call drains the remainder")
}

// oauthSweepPGSchema keeps the abandoned-config race test's tables apart from
// the shared test schema.
const oauthSweepPGSchema = "configstore_oauth_sweep_test"

// TestDeleteAbandonedOauthConfigs_ConcurrentClientLinkSurvives reproduces the
// Postgres READ COMMITTED race: an MCP client linking an abandoned config is
// inserted but not yet committed when the sweep starts, so the sweep's
// NOT EXISTS check cannot see it and the sweep blocks on the row lock the
// client's foreign key holds. Once the client commits, the sweep must re-check
// and keep the row; deleting it would cascade and delete the new client.
func TestDeleteAbandonedOauthConfigs_ConcurrentClientLinkSurvives(t *testing.T) {
	store := trySetupPostgresSchemaStore(t, oauthSweepPGSchema,
		&tables.TableOauthConfig{}, &tables.TableMCPClient{}, &tables.TableMCPOauthFlow{}, &tables.TableMCPOauthToken{})
	if store == nil {
		t.Skip("test Postgres not reachable")
	}
	ctx := context.Background()
	db := store.DB().WithContext(ctx)
	require.NoError(t, db.Create(&tables.TableOauthConfig{
		ID: "racing", Status: "pending", RedirectURI: "http://localhost/api/oauth/callback", CreatedAt: time.Now().Add(-2 * time.Hour),
	}).Error)

	linker := db.Begin()
	require.NoError(t, linker.Error)
	defer linker.Rollback()
	racingID := "racing"
	require.NoError(t, linker.Create(&tables.TableMCPClient{
		ClientID: "racing-client", Name: "racing", ConnectionType: "http", AuthType: "oauth", OauthConfigID: &racingID,
	}).Error)

	type sweepResult struct {
		n   int64
		err error
	}
	done := make(chan sweepResult, 1)
	go func() {
		n, err := store.DeleteAbandonedOauthConfigs(ctx, time.Hour)
		done <- sweepResult{n, err}
	}()

	require.Eventually(t, func() bool {
		var waiting int64
		_ = db.Raw("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting).Error
		return waiting > 0
	}, 5*time.Second, 20*time.Millisecond, "sweep must block on the linking client's row lock")
	require.NoError(t, linker.Commit().Error)

	res := <-done
	require.NoError(t, res.err)
	assert.Zero(t, res.n, "a config linked while the sweep waited must not be deleted")
	var clients int64
	require.NoError(t, db.Model(&tables.TableMCPClient{}).Where("client_id = ?", "racing-client").Count(&clients).Error)
	assert.Equal(t, int64(1), clients, "the sweep must never cascade-delete a just-linked MCP client")
}

// samplePerUserDiscovery builds a row with bare tool names: rows store the
// upstream names without the client prefix, which is added from the client's
// current name when a discovery is read, so a rename rewrites no row.
func samplePerUserDiscovery(mode schemas.MCPAuthMode, identity, clientID string, toolNames ...string) *tables.TableMCPPerUserDiscovery {
	tools := make(map[string]schemas.ChatTool, len(toolNames))
	for _, name := range toolNames {
		tools[name] = schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: name}}
	}
	discovery := &tables.TableMCPPerUserDiscovery{
		MCPClientID:   clientID,
		AuthMode:      string(mode),
		Tools:         tools,
		Instructions:  "Rules for " + identity + ".",
		DiscoveryHash: "hash-" + identity,
		DiscoveredAt:  time.Now().Add(-time.Minute),
	}
	switch mode {
	case schemas.MCPAuthModeUser:
		id := identity
		discovery.UserID = &id
	case schemas.MCPAuthModeVK:
		id := identity
		discovery.VirtualKeyID = &id
	}
	return discovery
}

func TestPerUserDiscovery_UpsertGetDelete(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	discovery := samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "notes", "list", "admin")
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, discovery))

	got, err := store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeUser, "alice", "notes")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "alice", got.Identity())
	assert.Equal(t, string(schemas.MCPAuthModeUser), got.AuthMode)
	assert.Len(t, got.Tools, 2)
	assert.Equal(t, "admin", got.Tools["admin"].Function.Name)
	assert.Equal(t, "Rules for alice.", got.Instructions, "the instructions travel with the tools they were discovered with")
	assert.Equal(t, "hash-alice", got.DiscoveryHash)

	// Same identity string in another mode is a different binding.
	other, err := store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeVK, "alice", "notes")
	require.NoError(t, err)
	assert.Nil(t, other)

	// Re-upsert replaces wholesale and keeps one row.
	rediscovered := samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "notes", "list")
	rediscovered.Instructions = ""
	rediscovered.DiscoveryHash = "hash-2"
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, rediscovered))
	got, err = store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeUser, "alice", "notes")
	require.NoError(t, err)
	assert.Len(t, got.Tools, 1)
	assert.Empty(t, got.Instructions, "an upstream that stopped advertising instructions drops them, like a withdrawn tool")
	assert.Equal(t, "hash-2", got.DiscoveryHash)
	var count int64
	require.NoError(t, store.DB().Model(&tables.TableMCPPerUserDiscovery{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)

	// A discovery with no tools is a real discovery, not an absence.
	empty := samplePerUserDiscovery(schemas.MCPAuthModeVK, "vk-1", "notes")
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, empty))
	got, err = store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeVK, "vk-1", "notes")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Empty(t, got.Tools)

	require.NoError(t, store.DeleteMCPPerUserDiscovery(ctx, schemas.MCPAuthModeUser, "alice", "notes"))
	got, err = store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeUser, "alice", "notes")
	require.NoError(t, err)
	assert.Nil(t, got)
	// Deleting again is not an error.
	require.NoError(t, store.DeleteMCPPerUserDiscovery(ctx, schemas.MCPAuthModeUser, "alice", "notes"))

	// Only users and virtual keys keep a discovery, so every other mode is
	// refused: a per-user-discovery client stores no admin credential and does
	// no admin discovery, and a session-bound caller keeps no discovery.
	for _, mode := range []schemas.MCPAuthMode{schemas.MCPAuthModeAdmin, schemas.MCPAuthModeSession} {
		_, err = store.GetMCPPerUserDiscoveryByMode(ctx, mode, "x", "notes")
		require.Error(t, err, "get, mode %s", mode)
		require.Error(t, store.DeleteMCPPerUserDiscovery(ctx, mode, "x", "notes"), "delete, mode %s", mode)
		require.Error(t, store.UpsertMCPPerUserDiscovery(ctx, &tables.TableMCPPerUserDiscovery{MCPClientID: "notes", AuthMode: string(mode), DiscoveryHash: "h"}), "upsert, mode %s", mode)
	}
	require.Error(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeAdmin, "x", "notes")))
}

// A caller's discovery keeps everything its upstream answered with: the tools'
// annotations, titles, icons and output schemas (which ChatTool's JSON leaves
// out), and the server's resources, resource templates and prompts.
func TestPerUserDiscovery_KeepsToolDetailsResourcesAndPrompts(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	discovery := samplePerUserDiscovery(schemas.MCPAuthModeVK, "vk-1", "notes", "search")
	search := discovery.Tools["search"]
	search.Annotations = &schemas.MCPToolAnnotations{Title: "Search", ReadOnlyHint: schemas.Ptr(true)}
	search.MCP = &schemas.MCPToolMetadata{
		Title:        "Search notes",
		Icons:        []mcpgo.Icon{{Src: "https://example.com/search.png"}},
		OutputSchema: json.RawMessage(`{"type":"object"}`),
	}
	discovery.Tools["search"] = search
	discovery.Resources = []mcpgo.Resource{mcpgo.NewResource("file:///handbook.md", "handbook")}
	discovery.ResourceTemplates = []mcpgo.ResourceTemplate{mcpgo.NewResourceTemplate("repo://{name}", "repo")}
	discovery.Prompts = []mcpgo.Prompt{mcpgo.NewPrompt("review")}
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, discovery))

	got, err := store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeVK, "vk-1", "notes")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, search.Annotations, got.Tools["search"].Annotations)
	expectedMetadata := *search.MCP
	expectedMetadata.HasParamHeaders = schemas.Ptr(false)
	assert.Equal(t, &expectedMetadata, got.Tools["search"].MCP)
	require.Len(t, got.Resources, 1)
	assert.Equal(t, "file:///handbook.md", got.Resources[0].URI)
	require.Len(t, got.ResourceTemplates, 1)
	assert.Equal(t, "repo://{name}", got.ResourceTemplates[0].URITemplate.Raw())
	require.Len(t, got.Prompts, 1)
	assert.Equal(t, "review", got.Prompts[0].Name)

	// A server that offers none keeps none, rather than an empty list.
	plain := samplePerUserDiscovery(schemas.MCPAuthModeVK, "vk-2", "notes", "search")
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, plain))
	got, err = store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeVK, "vk-2", "notes")
	require.NoError(t, err)
	assert.Nil(t, got.Resources)
	assert.Nil(t, got.ResourceTemplates)
	assert.Nil(t, got.Prompts)
	assert.Nil(t, got.Tools["search"].Annotations)
}

func TestPerUserDiscovery_CascadesWithClientAndVirtualKey(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	require.NoError(t, store.DB().AutoMigrate(&tables.TableMCPPerUserDiscovery{}))
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()

	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeVK, "vk-alpha", "github-prod", "t")))
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeUser, "user-42", "github-prod", "t")))

	// Deleting the virtual key removes the discoveries made with it and no other.
	require.NoError(t, store.DeleteVirtualKey(ctx, "vk-alpha"))
	got, err := store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeVK, "vk-alpha", "github-prod")
	require.NoError(t, err)
	assert.Nil(t, got)
	got, err = store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeUser, "user-42", "github-prod")
	require.NoError(t, err)
	require.NotNil(t, got)

	// Deleting the client removes the rest.
	require.NoError(t, store.DeleteMCPClientConfig(ctx, "github-prod"))
	got, err = store.GetMCPPerUserDiscoveryByMode(ctx, schemas.MCPAuthModeUser, "user-42", "github-prod")
	require.NoError(t, err)
	assert.Nil(t, got)
}

// TestDeleteMCPClientConfigRunsInTheCallersTransaction checks that a client delete given a
// transaction is undone with it.
func TestDeleteMCPClientConfigRunsInTheCallersTransaction(t *testing.T) {
	store := setupMCPSessionsTestStore(t)
	require.NoError(t, store.DB().AutoMigrate(&tables.TableMCPPerUserDiscovery{}))
	seedMCPSessionsFixture(t, store)
	ctx := context.Background()
	undo := errors.New("the caller's own write failed")
	require.ErrorIs(t, store.DB().Transaction(func(tx *gorm.DB) error {
		require.NoError(t, store.DeleteMCPClientConfig(ctx, "github-prod", tx))
		return undo
	}), undo)
	_, err := store.GetMCPClientByID(ctx, "github-prod")
	require.NoError(t, err, "the client is back with the caller's rollback")
}

// seedCredentialDiscoveries stores clients "notes" (OAuth config "cfg-notes")
// and "wiki" (OAuth config "cfg-wiki"), the virtual key vk-1, OAuth tokens and
// header credentials for alice and vk-1 on notes and for alice on wiki, and a
// discovery for each of those bindings.
func seedCredentialDiscoveries(t *testing.T) *RDBConfigStore {
	t.Helper()
	store := setupMCPSessionsTestStore(t)
	require.NoError(t, store.DB().AutoMigrate(&tables.TableMCPPerUserDiscovery{}))
	ctx := context.Background()
	for _, name := range []string{"notes", "wiki"} {
		require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableOauthConfig{
			ID: "cfg-" + name, ClientID: schemas.NewSecretVar("bifrost"), TokenURL: "https://idp.invalid/token",
			AuthorizeURL: "https://idp.invalid/authorize", RedirectURI: "http://localhost/api/oauth/callback", Status: "authorized",
		}).Error)
		require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableMCPClient{
			ClientID: name, Name: name, EndpointSlug: name, ConnectionType: "http", OauthConfigID: schemas.Ptr("cfg-" + name),
		}).Error)
	}
	require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableVirtualKey{ID: "vk-1", Name: "vk-1", Value: *schemas.NewSecretVar("sk-bf-vk-1")}).Error)
	alice, vk := "alice", "vk-1"
	for _, token := range []*tables.TableMCPOauthToken{
		{ID: "tok-alice", MCPClientID: "notes", UserID: &alice, AuthMode: "user", Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-notes"},
		{ID: "tok-vk", MCPClientID: "notes", VirtualKeyID: &vk, AuthMode: "vk", Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-notes"},
		{ID: "tok-wiki", MCPClientID: "wiki", UserID: &alice, AuthMode: "user", Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-wiki"},
	} {
		require.NoError(t, store.DB().WithContext(ctx).Create(token).Error)
	}
	for _, cred := range []*tables.TableMCPPerUserHeaderCredential{
		{ID: "cred-alice", MCPClientID: "notes", UserID: &alice, AuthMode: "user", Status: "active", HeadersJSON: "{}"},
		{ID: "cred-vk", MCPClientID: "notes", VirtualKeyID: &vk, AuthMode: "vk", Status: "active", HeadersJSON: "{}"},
		{ID: "cred-wiki", MCPClientID: "wiki", UserID: &alice, AuthMode: "user", Status: "active", HeadersJSON: "{}"},
	} {
		require.NoError(t, store.DB().WithContext(ctx).Create(cred).Error)
	}
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "notes", "search")))
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeVK, "vk-1", "notes", "search")))
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "wiki", "read")))
	return store
}

// storedDiscoveries lists the bindings holding a discovery, as mode/identity/client.
func storedDiscoveries(t *testing.T, store *RDBConfigStore) []string {
	t.Helper()
	var rows []tables.TableMCPPerUserDiscovery
	require.NoError(t, store.DB().Find(&rows).Error)
	bindings := make([]string, 0, len(rows))
	for _, row := range rows {
		bindings = append(bindings, row.AuthMode+"/"+row.Identity()+"/"+row.MCPClientID)
	}
	return bindings
}

// orphanSince marks a credential row orphaned since age ago, without the update
// moving updated_at to now.
func orphanSince(t *testing.T, store *RDBConfigStore, model any, id string, age time.Duration) {
	t.Helper()
	require.NoError(t, store.DB().Model(model).Where("id = ?", id).UpdateColumns(map[string]any{"status": "orphaned", "updated_at": time.Now().Add(-age)}).Error)
}

// TestPerUserDiscovery_GoesWithItsCredential deletes a caller's discovery in the
// same write that deletes or invalidates the credential it was made with, and no
// other caller's.
func TestPerUserDiscovery_GoesWithItsCredential(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, store *RDBConfigStore)
		kept   []string
	}{
		{
			name: "oauth token revoked",
			change: func(t *testing.T, store *RDBConfigStore) {
				require.NoError(t, store.DeleteOauthUserToken(ctx, "tok-alice"))
			},
			kept: []string{"vk/vk-1/notes", "user/alice/wiki"},
		},
		{
			name: "header credential revoked",
			change: func(t *testing.T, store *RDBConfigStore) {
				require.NoError(t, store.DeleteMCPPerUserHeaderCredential(ctx, "cred-vk"))
			},
			kept: []string{"user/alice/notes", "user/alice/wiki"},
		},
		{
			name: "token refresh rejected",
			change: func(t *testing.T, store *RDBConfigStore) {
				require.NoError(t, store.MarkOauthUserTokenNeedsReauthByID(ctx, "tok-alice", "invalid_grant"))
			},
			kept: []string{"vk/vk-1/notes", "user/alice/wiki"},
		},
		{
			name: "oauth client credentials rotated",
			change: func(t *testing.T, store *RDBConfigStore) {
				require.NoError(t, store.MarkTokensNeedsReauthByConfigID(ctx, "cfg-notes", "rotated"))
			},
			kept: []string{"user/alice/wiki"},
		},
		{
			name: "token exchange settings changed",
			change: func(t *testing.T, store *RDBConfigStore) {
				require.NoError(t, store.MarkAdminExchangeTokenNeedsReauthByMCPClientID(ctx, "notes", "audience changed"))
			},
			kept: []string{"user/alice/wiki"},
		},
		{
			name: "required header keys added",
			change: func(t *testing.T, store *RDBConfigStore) {
				require.NoError(t, store.MarkMCPPerUserHeaderCredentialsNeedsUpdate(ctx, "notes"))
			},
			kept: []string{"user/alice/wiki"},
		},
		{
			name: "orphaned token swept",
			change: func(t *testing.T, store *RDBConfigStore) {
				orphanSince(t, store, &tables.TableMCPOauthToken{}, "tok-vk", 48*time.Hour)
				_, err := store.DeleteOrphanedOauthUserTokens(ctx, 24*time.Hour)
				require.NoError(t, err)
			},
			kept: []string{"user/alice/notes", "user/alice/wiki"},
		},
		{
			name: "orphaned header credential swept",
			change: func(t *testing.T, store *RDBConfigStore) {
				orphanSince(t, store, &tables.TableMCPPerUserHeaderCredential{}, "cred-alice", 48*time.Hour)
				_, err := store.DeleteOrphanedMCPPerUserHeaderCredentials(ctx, 24*time.Hour)
				require.NoError(t, err)
			},
			kept: []string{"vk/vk-1/notes", "user/alice/wiki"},
		},
		{
			name: "orphaned too recently to sweep",
			change: func(t *testing.T, store *RDBConfigStore) {
				orphanSince(t, store, &tables.TableMCPOauthToken{}, "tok-vk", time.Hour)
				orphanSince(t, store, &tables.TableMCPPerUserHeaderCredential{}, "cred-vk", time.Hour)
				_, err := store.DeleteOrphanedOauthUserTokens(ctx, 24*time.Hour)
				require.NoError(t, err)
				_, err = store.DeleteOrphanedMCPPerUserHeaderCredentials(ctx, 24*time.Hour)
				require.NoError(t, err)
			},
			kept: []string{"user/alice/notes", "vk/vk-1/notes", "user/alice/wiki"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := seedCredentialDiscoveries(t)
			tc.change(t, store)
			assert.ElementsMatch(t, tc.kept, storedDiscoveries(t, store))
		})
	}
}

func TestPerUserDiscovery_BindingsListsUserAndVirtualKeyHoldersOfOneClient(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "notes", "search")))
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeVK, "vk-1", "notes", "search")))
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeUser, "bob", "wiki", "read")))

	rows, err := store.GetMCPPerUserDiscoveryBindings(ctx, "notes")
	require.NoError(t, err)
	got := map[string]string{}
	for _, row := range rows {
		got[row.AuthMode+"/"+row.Identity()] = row.DiscoveryHash
		assert.Empty(t, row.Tools, "listing bindings must not load the tool schemas")
	}
	assert.Equal(t, map[string]string{"user/alice": "hash-alice", "vk/vk-1": "hash-vk-1"}, got, "another client's rows are left out")

	rows, err = store.GetMCPPerUserDiscoveryBindings(ctx, "missing")
	require.NoError(t, err)
	assert.Empty(t, rows)
}

// TestPerUserDiscovery_SummariesOfBindings reads the counts and discovery time
// of exactly the bindings asked for, the way the sessions listing reads the
// discoveries behind a page of credential rows.
func TestPerUserDiscovery_SummariesOfBindings(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	alice := samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "notes", "search", "read")
	alice.Resources = []mcpgo.Resource{mcpgo.NewResource("file:///handbook.md", "handbook")}
	alice.ResourceTemplates = []mcpgo.ResourceTemplate{mcpgo.NewResourceTemplate("notes://note/{id}", "note")}
	alice.Prompts = []mcpgo.Prompt{mcpgo.NewPrompt("review")}
	for _, discovery := range []*tables.TableMCPPerUserDiscovery{
		alice,
		samplePerUserDiscovery(schemas.MCPAuthModeVK, "vk-1", "notes"),
		// Same user and client ids as two asked bindings, but not a binding asked for.
		samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "wiki", "read"),
		samplePerUserDiscovery(schemas.MCPAuthModeUser, "bob", "wiki", "read"),
	} {
		require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, discovery))
	}

	aliceNotes := MCPPerUserDiscoveryBinding{Mode: schemas.MCPAuthModeUser, Identity: "alice", MCPClientID: "notes"}
	vkNotes := MCPPerUserDiscoveryBinding{Mode: schemas.MCPAuthModeVK, Identity: "vk-1", MCPClientID: "notes"}
	bobWiki := MCPPerUserDiscoveryBinding{Mode: schemas.MCPAuthModeUser, Identity: "bob", MCPClientID: "wiki"}
	sessionNotes := MCPPerUserDiscoveryBinding{Mode: schemas.MCPAuthModeSession, Identity: "sess-1", MCPClientID: "notes"}
	carolNotes := MCPPerUserDiscoveryBinding{Mode: schemas.MCPAuthModeUser, Identity: "carol", MCPClientID: "notes"}

	got, err := store.GetMCPPerUserDiscoverySummaries(ctx, []MCPPerUserDiscoveryBinding{aliceNotes, vkNotes, bobWiki, sessionNotes, carolNotes})
	require.NoError(t, err)
	held := make([]MCPPerUserDiscoveryBinding, 0, len(got))
	for binding := range got {
		held = append(held, binding)
	}
	require.ElementsMatch(t, []MCPPerUserDiscoveryBinding{aliceNotes, vkNotes, bobWiki}, held,
		"alice on wiki was not asked for, a session binding keeps no discovery, and carol holds none")

	assert.Equal(t, 2, got[aliceNotes].ToolCount)
	assert.Equal(t, 1, got[aliceNotes].PromptCount)
	assert.Equal(t, 2, got[aliceNotes].ResourceCount, "resource templates count as resources")
	assert.WithinDuration(t, alice.DiscoveredAt, got[aliceNotes].DiscoveredAt, time.Second)
	assert.Empty(t, got[aliceNotes].Tools, "a summary must not load the tool schemas")
	assert.Zero(t, got[vkNotes].ToolCount, "a discovery with no tools still counts as held")

	// A re-discovery replaces the counts and the time.
	rediscovered := samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "notes", "search")
	rediscovered.DiscoveredAt = time.Now()
	require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, rediscovered))
	got, err = store.GetMCPPerUserDiscoverySummaries(ctx, []MCPPerUserDiscoveryBinding{aliceNotes})
	require.NoError(t, err)
	assert.Equal(t, 1, got[aliceNotes].ToolCount)
	assert.Zero(t, got[aliceNotes].PromptCount)
	assert.Zero(t, got[aliceNotes].ResourceCount)
	assert.WithinDuration(t, rediscovered.DiscoveredAt, got[aliceNotes].DiscoveredAt, time.Second)

	got, err = store.GetMCPPerUserDiscoverySummaries(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestPerUserDiscovery_ToolCallerCountsOfEachClient counts, for each client, how
// many user and virtual-key callers' discoveries include each tool. Callers
// holding the same discovery are each counted, though only one of their rows is
// read.
func TestPerUserDiscovery_ToolCallerCountsOfEachClient(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	shared := func(discovery *tables.TableMCPPerUserDiscovery) *tables.TableMCPPerUserDiscovery {
		discovery.DiscoveryHash = "hash-shared"
		return discovery
	}
	for _, discovery := range []*tables.TableMCPPerUserDiscovery{
		shared(samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "notes", "search", "read")),
		shared(samplePerUserDiscovery(schemas.MCPAuthModeUser, "bob", "notes", "search", "read")),
		samplePerUserDiscovery(schemas.MCPAuthModeUser, "carol", "notes", "search", "write"),
		samplePerUserDiscovery(schemas.MCPAuthModeVK, "vk-1", "notes", "search"),
		samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "wiki", "read"),
		samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "jira", "issues"),
	} {
		require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, discovery))
	}

	counts, err := store.GetMCPPerUserDiscoveryToolCallerCounts(ctx, []string{"notes", "wiki", "missing"})
	require.NoError(t, err)
	assert.Equal(t, map[string]map[string]int{
		"notes": {"search": 4, "read": 2, "write": 1},
		"wiki":  {"read": 1},
	}, counts, "clients not asked for and clients with no discoveries are left out")

	counts, err = store.GetMCPPerUserDiscoveryToolCallerCounts(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, counts)
}

// TestPerUserDiscovery_NamesOfEachClient: the union of what user and virtual-key
// callers' discoveries of a client hold, sorted: tool and prompt names bare,
// resource and template URIs as listed. Session rows and clients not asked for
// are left out.
func TestPerUserDiscovery_NamesOfEachClient(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	alice := samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "notes", "search", "read")
	alice.Prompts = []mcpgo.Prompt{mcpgo.NewPrompt("review")}
	alice.Resources = []mcpgo.Resource{mcpgo.NewResource("file:///alice.md", "alice")}
	alice.ResourceTemplates = []mcpgo.ResourceTemplate{mcpgo.NewResourceTemplate("notes://{id}", "note")}
	key := samplePerUserDiscovery(schemas.MCPAuthModeVK, "vk-1", "notes", "search", "export")
	key.Prompts = []mcpgo.Prompt{mcpgo.NewPrompt("review"), mcpgo.NewPrompt("summarize")}
	for _, discovery := range []*tables.TableMCPPerUserDiscovery{
		alice,
		key,
		samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "wiki", "read"),
	} {
		require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, discovery))
	}

	names, err := store.GetMCPPerUserDiscoveryNames(ctx, []string{"notes", "missing"})
	require.NoError(t, err)
	assert.Equal(t, map[string]MCPPerUserDiscoveryNames{
		"notes": {
			Tools:             []string{"export", "read", "search"},
			Prompts:           []string{"review", "summarize"},
			Resources:         []string{"file:///alice.md"},
			ResourceTemplates: []string{"notes://{id}"},
		},
	}, names)

	names, err = store.GetMCPPerUserDiscoveryNames(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, names)
}

// TestMCPClientPendingVerification_OnlyItsSetterClearsIt: for a client read
// from the record (one with per_user_discovery on), the record is stored at
// create and read back on every load, an ordinary update leaves it as it is
// whatever the row it is handed says, and ClearMCPClientPendingVerification
// clears it together with the OAuth bootstrap stash.
func TestMCPClientPendingVerification_OnlyItsSetterClearsIt(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:                  "pending-client",
		Name:                "pending_client",
		ConnectionType:      schemas.MCPConnectionTypeHTTP,
		ConnectionString:    schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:            schemas.MCPAuthTypePerUserOauth,
		PendingOAuthConfig:  &schemas.OAuth2Config{},
		PendingVerification: true,
		PerUserDiscovery:    schemas.Ptr(true),
	}, nil))
	loaded := func() *schemas.MCPClientConfig {
		config, err := storedMCPClient(ctx, store, "pending-client")
		require.NoError(t, err)
		return config
	}
	require.True(t, loaded().PendingVerification, "stored at create")
	// Read back on load, both before and after the deployment has a client
	// config row, which the load reads through separately.
	for _, withClientConfig := range []bool{false, true} {
		if withClientConfig {
			require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{}))
		}
		clients, err := storedMCPClients(ctx, store)
		require.NoError(t, err)
		require.Len(t, clients, 1)
		assert.True(t, clients[0].PendingVerification, "read back on load (client config row: %v)", withClientConfig)
	}

	row, err := store.GetMCPClientByID(ctx, "pending-client")
	require.NoError(t, err)
	row.PendingVerification = false
	require.NoError(t, store.UpdateMCPClientConfig(ctx, "pending-client", row))
	assert.True(t, loaded().PendingVerification, "an update is not the admin step")

	require.NoError(t, store.ClearMCPClientPendingVerification(ctx, "pending-client"))
	cleared := loaded()
	assert.False(t, cleared.PendingVerification)
	assert.Nil(t, cleared.PendingOAuthConfig, "the bootstrap stash goes with the record")

	row, err = store.GetMCPClientByID(ctx, "pending-client")
	require.NoError(t, err)
	row.PendingVerification = true
	require.NoError(t, store.UpdateMCPClientConfig(ctx, "pending-client", row))
	assert.False(t, loaded().PendingVerification, "nor does an update set it again")

	assert.ErrorIs(t, store.ClearMCPClientPendingVerification(ctx, "missing"), ErrNotFound)
}

// TestMCPClientPendingVerification_ReadFromTheOldSignalsWithoutTheFlag: a client
// without per_user_discovery is read from the signals its admin step changes,
// not the record, so a row a node from before the record changed reads right:
// a step it completed (stash cleared, or tools stored) leaves no client parked,
// and a client it created pending (stash kept, or no tools) stays parked.
func TestMCPClientPendingVerification_ReadFromTheOldSignalsWithoutTheFlag(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	create := func(id string, authType schemas.MCPAuthType, perUser bool) {
		config := &schemas.MCPClientConfig{
			ID: id, Name: id, ConnectionType: schemas.MCPConnectionTypeHTTP,
			ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"), AuthType: authType,
			PendingVerification: true, PerUserDiscovery: schemas.Ptr(perUser),
		}
		switch authType {
		case schemas.MCPAuthTypePerUserOauth:
			config.PendingOAuthConfig = &schemas.OAuth2Config{}
		case schemas.MCPAuthTypePerUserHeaders:
			config.PerUserHeaderKeys = []string{"x-api-key"}
		}
		require.NoError(t, store.CreateMCPClientConfig(ctx, config, nil))
	}
	pending := func(id string) bool {
		config, err := storedMCPClient(ctx, store, id)
		require.NoError(t, err)
		return config.PendingVerification
	}
	setColumns := func(id string, columns map[string]any) {
		require.NoError(t, store.DB().Model(&tables.TableMCPClient{}).Where("client_id = ?", id).Updates(columns).Error)
	}

	// Completing the sign-in stores the tools it discovered and clears the stash.
	create("oauth_done_elsewhere", schemas.MCPAuthTypePerUserOauth, false)
	require.NoError(t, store.UpdateMCPClientDiscovery(ctx, "oauth_done_elsewhere", &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}}))
	setColumns("oauth_done_elsewhere", map[string]any{"pending_oauth_config_json": nil})
	assert.False(t, pending("oauth_done_elsewhere"), "the stash cleared and tools stored without the record: verified")

	// Registered but holding no admin discovery, as turning per_user_discovery off leaves it.
	create("oauth_turned_off", schemas.MCPAuthTypePerUserOauth, false)
	setColumns("oauth_turned_off", map[string]any{"pending_oauth_config_json": nil, "pending_verification": true})
	assert.True(t, pending("oauth_turned_off"), "no stash and no tools, recorded: pending")

	// The same without the record, as a row from before it can be: read as it always was.
	create("oauth_without_tools", schemas.MCPAuthTypePerUserOauth, false)
	setColumns("oauth_without_tools", map[string]any{"pending_oauth_config_json": nil, "pending_verification": false})
	assert.False(t, pending("oauth_without_tools"), "no stash and no tools, not recorded: verified")

	create("oauth_created_elsewhere", schemas.MCPAuthTypePerUserOauth, false)
	setColumns("oauth_created_elsewhere", map[string]any{"pending_verification": false})
	assert.True(t, pending("oauth_created_elsewhere"), "a stash without the record: still pending")

	create("headers_done_elsewhere", schemas.MCPAuthTypePerUserHeaders, false)
	require.NoError(t, store.UpdateMCPClientDiscovery(ctx, "headers_done_elsewhere", &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}}))
	assert.False(t, pending("headers_done_elsewhere"), "tools stored without the record: verified")

	create("headers_created_elsewhere", schemas.MCPAuthTypePerUserHeaders, false)
	setColumns("headers_created_elsewhere", map[string]any{"pending_verification": false})
	assert.True(t, pending("headers_created_elsewhere"), "no tools and no record: still pending")

	// A client with per_user_discovery on keeps no tools, so only the record can tell.
	create("per_user", schemas.MCPAuthTypePerUserHeaders, true)
	assert.True(t, pending("per_user"))
	require.NoError(t, store.ClearMCPClientPendingVerification(ctx, "per_user"))
	assert.False(t, pending("per_user"), "verified with no tools stored")
}

// TestUpdateMCPClientConfig_TurningPerUserDiscoveryOnOrOff: turning the flag on
// deletes the client's admin credential and its stored tools and keeps its
// callers' credentials; turning it off deletes its callers' discoveries and its
// stored tools. Either way the record of the admin step is taken from what that
// step leaves behind, and an update that keeps the flag changes none of it.
func TestUpdateMCPClientConfig_TurningPerUserDiscoveryOnOrOff(t *testing.T) {
	ctx := context.Background()
	alice := "alice"
	for _, tc := range []struct {
		name            string
		authType        schemas.MCPAuthType
		from, to        bool
		tools, record   bool
		wantCredentials []string
		wantDiscoveries []string
		wantPending     bool
		wantTools       bool
	}{
		{
			name: "on, a verified per_user_oauth client", authType: schemas.MCPAuthTypePerUserOauth, from: false, to: true, tools: true,
			wantCredentials: []string{"tok-alice", "cred-alice"}, wantDiscoveries: []string{"user/alice/notes", "user/alice/wiki"},
		},
		{
			// Verified by a node that does not keep the record, which is still set.
			name: "on, a per_user_headers client verified elsewhere", authType: schemas.MCPAuthTypePerUserHeaders, from: false, to: true, tools: true, record: true,
			wantCredentials: []string{"tok-alice", "cred-alice"}, wantDiscoveries: []string{"user/alice/notes", "user/alice/wiki"},
		},
		{
			name: "on, a client still pending", authType: schemas.MCPAuthTypePerUserHeaders, from: false, to: true, record: true,
			wantCredentials: []string{"tok-alice", "cred-alice"}, wantDiscoveries: []string{"user/alice/notes", "user/alice/wiki"}, wantPending: true,
		},
		{
			// One from before the record, with no tool list: verified, as it always read.
			name: "on, a per_user_oauth client with no tools and no record", authType: schemas.MCPAuthTypePerUserOauth, from: false, to: true,
			wantCredentials: []string{"tok-alice", "cred-alice"}, wantDiscoveries: []string{"user/alice/notes", "user/alice/wiki"},
		},
		{
			name: "on, a per_user_oauth client turned off and not verified since", authType: schemas.MCPAuthTypePerUserOauth, from: false, to: true, record: true,
			wantCredentials: []string{"tok-alice", "cred-alice"}, wantDiscoveries: []string{"user/alice/notes", "user/alice/wiki"}, wantPending: true,
		},
		{
			name: "off, a per_user_headers client goes back to its admin step", authType: schemas.MCPAuthTypePerUserHeaders, from: true, to: false,
			wantCredentials: []string{"tok-admin", "tok-alice", "cred-admin", "cred-alice"}, wantDiscoveries: []string{"user/alice/wiki"}, wantPending: true,
		},
		{
			name: "off, a per_user_oauth client goes back to its admin step", authType: schemas.MCPAuthTypePerUserOauth, from: true, to: false,
			wantCredentials: []string{"tok-admin", "tok-alice", "cred-admin", "cred-alice"}, wantDiscoveries: []string{"user/alice/wiki"}, wantPending: true,
		},
		{
			name: "kept, an ordinary edit", authType: schemas.MCPAuthTypePerUserHeaders, from: false, to: false, tools: true,
			wantCredentials: []string{"tok-admin", "tok-alice", "cred-admin", "cred-alice"}, wantDiscoveries: []string{"user/alice/notes", "user/alice/wiki"}, wantTools: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := setupMCPSessionsTestStore(t)
			require.NoError(t, store.DB().AutoMigrate(&tables.TableMCPPerUserDiscovery{}))
			for _, client := range []*schemas.MCPClientConfig{
				{ID: "notes", Name: "notes", AuthType: tc.authType, PerUserDiscovery: schemas.Ptr(tc.from), PendingVerification: tc.record},
				{ID: "wiki", Name: "wiki", AuthType: schemas.MCPAuthTypePerUserOauth, PerUserDiscovery: schemas.Ptr(true)},
			} {
				client.ConnectionType = schemas.MCPConnectionTypeHTTP
				client.ConnectionString = schemas.NewSecretVar("https://example.invalid/mcp")
				if client.AuthType == schemas.MCPAuthTypePerUserHeaders {
					client.PerUserHeaderKeys = []string{"x-api-key"}
				}
				require.NoError(t, store.CreateMCPClientConfig(ctx, client, nil))
			}
			if tc.tools {
				tools := map[string]schemas.ChatTool{"notes-search": {
					Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "notes-search"},
					Annotations: &schemas.MCPToolAnnotations{Title: "Search"},
				}}
				require.NoError(t, store.UpdateMCPClientDiscovery(ctx, "notes", &schemas.MCPDiscovery{
					Tools: tools, Instructions: "Rules.",
					Resources:         []mcpgo.Resource{mcpgo.NewResource("file:///handbook.md", "handbook")},
					ResourceTemplates: []mcpgo.ResourceTemplate{mcpgo.NewResourceTemplate("notes://{id}", "note")},
					Prompts:           []mcpgo.Prompt{mcpgo.NewPrompt("notes-review")},
				}))
			}
			for _, token := range []*tables.TableMCPOauthToken{
				{ID: "tok-admin", MCPClientID: "notes", AuthMode: "admin", Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-notes"},
				{ID: "tok-alice", MCPClientID: "notes", UserID: &alice, AuthMode: "user", Status: "active", AccessToken: "x", TokenType: "Bearer", OauthConfigID: "cfg-notes"},
			} {
				require.NoError(t, store.DB().WithContext(ctx).Create(token).Error)
			}
			for _, cred := range []*tables.TableMCPPerUserHeaderCredential{
				{ID: "cred-admin", MCPClientID: "notes", AuthMode: "admin", Status: "active", HeadersJSON: "{}"},
				{ID: "cred-alice", MCPClientID: "notes", UserID: &alice, AuthMode: "user", Status: "active", HeadersJSON: "{}"},
			} {
				require.NoError(t, store.DB().WithContext(ctx).Create(cred).Error)
			}
			require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "notes", "search")))
			require.NoError(t, store.UpsertMCPPerUserDiscovery(ctx, samplePerUserDiscovery(schemas.MCPAuthModeUser, "alice", "wiki", "read")))

			// The row as read, tools included, the way an edit hands it back.
			row, err := store.GetMCPClientByID(ctx, "notes")
			require.NoError(t, err)
			row.PerUserDiscovery = schemas.Ptr(tc.to)
			require.NoError(t, store.UpdateMCPClientConfig(ctx, "notes", row))

			var tokens []tables.TableMCPOauthToken
			require.NoError(t, store.DB().Find(&tokens).Error)
			var creds []tables.TableMCPPerUserHeaderCredential
			require.NoError(t, store.DB().Find(&creds).Error)
			credentials := make([]string, 0, len(tokens)+len(creds))
			for _, token := range tokens {
				credentials = append(credentials, token.ID)
			}
			for _, cred := range creds {
				credentials = append(credentials, cred.ID)
			}
			assert.ElementsMatch(t, tc.wantCredentials, credentials)
			assert.ElementsMatch(t, tc.wantDiscoveries, storedDiscoveries(t, store))
			config, err := storedMCPClient(ctx, store, "notes")
			require.NoError(t, err)
			assert.Equal(t, schemas.Ptr(tc.to), config.PerUserDiscovery)
			assert.Equal(t, tc.wantPending, config.PendingVerification, "record of the admin step")
			stored, err := store.GetMCPClientByID(ctx, "notes")
			require.NoError(t, err)
			assert.Equal(t, tc.wantTools, stored.DiscoveredTools != nil, "stored tools")
			// The resources, templates and prompts came from the same discovery and go with it.
			assert.Equal(t, tc.wantTools, stored.DiscoveredResources != nil, "stored resources")
			assert.Equal(t, tc.wantTools, stored.DiscoveredResourceTemplates != nil, "stored resource templates")
			assert.Equal(t, tc.wantTools, stored.DiscoveredPrompts != nil, "stored prompts")
			if !tc.wantTools {
				assert.Empty(t, stored.DiscoveredInstructions)
				var details string
				require.NoError(t, store.DB().Model(&tables.TableMCPClient{}).Where("client_id = ?", "notes").Pluck("discovered_tool_details_json", &details).Error)
				assert.Empty(t, details, "stored tool details")
			}
		})
	}
}

// TestUpdateMCPClientConfig_KeepsPerUserDiscoveryWhenUnset: the update writes
// per_user_discovery only when the row it is handed sets it, the same rule as
// needs_session_stickiness, so a row that leaves it unset (a config.json
// entry that omits it, a caller that does not carry it) keeps the stored value.
func TestUpdateMCPClientConfig_KeepsPerUserDiscoveryWhenUnset(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:                "pud-client",
		Name:              "pud_client",
		ConnectionType:    schemas.MCPConnectionTypeHTTP,
		ConnectionString:  schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:          schemas.MCPAuthTypePerUserHeaders,
		PerUserHeaderKeys: []string{"x-api-key"},
		PerUserDiscovery:  schemas.Ptr(true),
	}, nil))
	stored := func() *bool {
		row, err := store.GetMCPClientByID(ctx, "pud-client")
		require.NoError(t, err)
		return row.PerUserDiscovery
	}
	require.Equal(t, schemas.Ptr(true), stored(), "fixture check: created with the flag on")

	row, err := store.GetMCPClientByID(ctx, "pud-client")
	require.NoError(t, err)
	row.PerUserDiscovery = nil
	require.NoError(t, store.UpdateMCPClientConfig(ctx, "pud-client", row))
	assert.Equal(t, schemas.Ptr(true), stored(), "an update that leaves the flag unset keeps the stored value")

	row.PerUserDiscovery = schemas.Ptr(false)
	require.NoError(t, store.UpdateMCPClientConfig(ctx, "pud-client", row))
	assert.Equal(t, schemas.Ptr(false), stored(), "an update can turn the flag off")
}

// TestCreateMCPClientConfigStoresToolPricing pins that creating a client stores its tool prices, so a
// client created from config.json is priced from its first boot.
func TestCreateMCPClientConfigStoresToolPricing(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:               "priced-client",
		Name:             "priced_client",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:         schemas.MCPAuthTypeHeaders,
		ToolsToExecute:   []string{"*"},
		ToolPricing:      map[string]float64{"search": 0.25},
	}, nil))
	row, err := store.GetMCPClientByID(ctx, "priced-client")
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"search": 0.25}, row.ToolPricing)
}

// TestUpdateMCPClientConfig_LastUserCredential: the setting is stored on create
// and replaced by an update, inherit included; the global one round-trips too.
func TestUpdateMCPClientConfig_LastUserCredential(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:                 "luc-client",
		Name:               "luc_client",
		ConnectionType:     schemas.MCPConnectionTypeHTTP,
		ConnectionString:   schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:           schemas.MCPAuthTypePerUserOauth,
		LastUserCredential: schemas.MCPLastUserCredentialEnabled,
	}, nil))
	stored := func() schemas.MCPLastUserCredential {
		row, err := store.GetMCPClientByID(ctx, "luc-client")
		require.NoError(t, err)
		return row.LastUserCredential
	}
	require.Equal(t, schemas.MCPLastUserCredentialEnabled, stored(), "fixture check: created enabled")
	row, err := store.GetMCPClientByID(ctx, "luc-client")
	require.NoError(t, err)
	assert.Equal(t, schemas.MCPLastUserCredentialEnabled, MCPClientConfigFromTable(row).LastUserCredential, "the setting reads back on the client config")
	for _, mode := range []schemas.MCPLastUserCredential{schemas.MCPLastUserCredentialDisabled, schemas.MCPLastUserCredentialInherit, schemas.MCPLastUserCredentialEnabled} {
		row.LastUserCredential = mode
		require.NoError(t, store.UpdateMCPClientConfig(ctx, "luc-client", row))
		assert.Equal(t, mode, stored())
	}

	clientConfig, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	if clientConfig == nil {
		clientConfig = &ClientConfig{}
	}
	require.False(t, clientConfig.MCPLastUserCredential, "fixture check: the global setting starts off")
	clientConfig.MCPLastUserCredential = true
	require.NoError(t, store.UpdateClientConfig(ctx, clientConfig))
	clientConfig, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	assert.True(t, clientConfig.MCPLastUserCredential)
}

// TestMCPClientConfig_PerUserHeaderKeysAreLowercased: per-user header keys are
// lowercased on create and update, and a row stored with mixed case reads back
// lowercase, so a submitted credential always matches the key it was asked for.
func TestMCPClientConfig_PerUserHeaderKeysAreLowercased(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:                "case-client",
		Name:              "case_client",
		ConnectionType:    schemas.MCPConnectionTypeHTTP,
		ConnectionString:  schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:          schemas.MCPAuthTypePerUserHeaders,
		PerUserHeaderKeys: []string{"Authorization", " X-Api-Key "},
	}, nil))
	storedColumn := func() string {
		var raw string
		require.NoError(t, store.DB().Table("config_mcp_clients").Where("client_id = ?", "case-client").Select("per_user_header_keys_json").Scan(&raw).Error)
		return raw
	}
	assert.JSONEq(t, `["authorization","x-api-key"]`, storedColumn(), "create")

	row, err := store.GetMCPClientByID(ctx, "case-client")
	require.NoError(t, err)
	row.PerUserHeaderKeys = []string{"Authorization"}
	require.NoError(t, store.UpdateMCPClientConfig(ctx, "case-client", row))
	assert.JSONEq(t, `["authorization"]`, storedColumn(), "update")

	require.NoError(t, store.DB().Table("config_mcp_clients").Where("client_id = ?", "case-client").Update("per_user_header_keys_json", `["Authorization"]`).Error)
	stored, err := store.GetMCPClientByID(ctx, "case-client")
	require.NoError(t, err)
	config := MCPClientConfigFromTable(stored)
	assert.Equal(t, []string{"authorization"}, config.PerUserHeaderKeys, "a row stored with mixed case")
}

// TestUpdateMCPClientConfigHash pins that the hash upgrade writes config_hash alone, and only from the
// expected old value, so a concurrent edit or an earlier upgrade by another node is never overwritten.
func TestUpdateMCPClientConfigHash(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:               "hash-client",
		Name:             "hash_client",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:         schemas.MCPAuthTypeHeaders,
		ToolsToExecute:   []string{"*"},
		ConfigHash:       "legacy",
	}, nil))
	// Another node edits the client after this node read it.
	edited, err := store.GetMCPClientByID(ctx, "hash-client")
	require.NoError(t, err)
	edited.ToolsToExecute = []string{"echo"}
	require.NoError(t, store.UpdateMCPClientConfig(ctx, "hash-client", edited))

	moved, err := store.UpdateMCPClientConfigHash(ctx, "hash-client", "stale", "current")
	require.NoError(t, err)
	assert.False(t, moved, "a hash that is no longer the expected old value is left alone")

	moved, err = store.UpdateMCPClientConfigHash(ctx, "hash-client", "legacy", "current")
	require.NoError(t, err)
	assert.True(t, moved)
	row, err := store.GetMCPClientByID(ctx, "hash-client")
	require.NoError(t, err)
	assert.Equal(t, "current", row.ConfigHash)
	assert.Equal(t, []string{"echo"}, []string(row.ToolsToExecute), "the concurrent edit survives the hash upgrade")
}

// TestMCPClientServerTypeOnSlugRoundTrip pins that the slug override is stored as given, including
// clearing it back to inherit, unlike the keep-when-unset flags above.
func TestMCPClientServerTypeOnSlugRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:               "scm-client",
		Name:             "scm_client",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:         schemas.MCPAuthTypeHeaders,
		IsCodeModeClient: true,
		ServerTypeOnSlug: schemas.MCPServerTypeOnSlugDisabled,
	}, nil))
	stored := func() schemas.MCPServerTypeOnSlug {
		row, err := store.GetMCPClientByID(ctx, "scm-client")
		require.NoError(t, err)
		return row.ServerTypeOnSlug
	}
	require.Equal(t, schemas.MCPServerTypeOnSlugDisabled, stored(), "created with the override")

	clients, err := storedMCPClients(ctx, store)
	require.NoError(t, err)
	require.NotNil(t, clients)
	var loaded *schemas.MCPClientConfig
	for _, client := range clients {
		if client.ID == "scm-client" {
			loaded = client
		}
	}
	require.NotNil(t, loaded)
	assert.Equal(t, schemas.MCPServerTypeOnSlugDisabled, loaded.ServerTypeOnSlug, "the loaded client config carries the override")

	row, err := store.GetMCPClientByID(ctx, "scm-client")
	require.NoError(t, err)
	row.ServerTypeOnSlug = schemas.MCPServerTypeOnSlugEnabled
	require.NoError(t, store.UpdateMCPClientConfig(ctx, "scm-client", row))
	assert.Equal(t, schemas.MCPServerTypeOnSlugEnabled, stored(), "an update can change the override")

	row.ServerTypeOnSlug = schemas.MCPServerTypeOnSlugInherit
	require.NoError(t, store.UpdateMCPClientConfig(ctx, "scm-client", row))
	assert.Equal(t, schemas.MCPServerTypeOnSlugInherit, stored(), "an update can clear the override back to inherit")
}

// TestMCPClientDescriptionRoundTrip pins that the description is stored and read back by id and by the
// boot-time GetMCPClients load. Changing and clearing it through an update is pinned by the handler test.
func TestMCPClientDescriptionRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateMCPClientConfig(ctx, &schemas.MCPClientConfig{
		ID:               "desc-client",
		Name:             "desc_client",
		Description:      "Dashboards, alerts, Prometheus and Loki queries",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:         schemas.MCPAuthTypeHeaders,
	}, nil))
	row, err := store.GetMCPClientByID(ctx, "desc-client")
	require.NoError(t, err)
	byID := MCPClientConfigFromTable(row)
	assert.Equal(t, "Dashboards, alerts, Prometheus and Loki queries", byID.Description, "the client config read by id carries the description")

	rows, err := store.GetMCPClients(ctx)
	require.NoError(t, err)
	var loaded *schemas.MCPClientConfig
	for i := range rows {
		if rows[i].ClientID == "desc-client" {
			config := MCPClientConfigFromTable(&rows[i])
			loaded = &config
		}
	}
	require.NotNil(t, loaded)
	assert.Equal(t, "Dashboards, alerts, Prometheus and Loki queries", loaded.Description, "the loaded client config carries the description")
}

// Saving by target updates the existing row in place: same ID and created_at,
// new patches. Delete reports a missing row as ErrNotFound.
func TestDatasheetOverride_UpsertByTargetAndDelete(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)

	first := &tables.TableDatasheetOverride{
		ID: "first", Provider: "openai", Model: "gpt-4o", Mode: "chat",
		PricingPatch: json.RawMessage(`{"context_length":64000}`),
	}
	require.NoError(t, store.UpsertDatasheetOverride(ctx, first))
	other := &tables.TableDatasheetOverride{
		ID: "other", Provider: "openai", Model: "gpt-4o", Mode: "responses",
		ParamsPatch: json.RawMessage(`{"supports_mcp":true}`),
	}
	require.NoError(t, store.UpsertDatasheetOverride(ctx, other))

	again := &tables.TableDatasheetOverride{
		ID: "ignored-new-id", Provider: "openai", Model: "gpt-4o", Mode: "chat",
		PricingPatch: json.RawMessage(`{"context_length":32000}`),
		Baseline:     json.RawMessage(`{"pricing":{"context_length":128000}}`),
	}
	require.NoError(t, store.UpsertDatasheetOverride(ctx, again))
	assert.Equal(t, "first", again.ID, "a save for an existing target keeps that row's ID")

	rows, err := store.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	got, err := store.GetDatasheetOverrideByID(ctx, "first")
	require.NoError(t, err)
	assert.JSONEq(t, `{"context_length":32000}`, string(got.PricingPatch))
	assert.JSONEq(t, `{"pricing":{"context_length":128000}}`, string(got.Baseline))
	assert.Nil(t, got.ParamsPatch)
	assert.Equal(t, first.CreatedAt.Unix(), got.CreatedAt.Unix())

	require.NoError(t, store.DeleteDatasheetOverride(ctx, "first"))
	require.ErrorIs(t, store.DeleteDatasheetOverride(ctx, "first"), ErrNotFound)
	_, err = store.GetDatasheetOverrideByID(ctx, "first")
	require.ErrorIs(t, err, ErrNotFound)
}

// Two overrides whose pricing patches target the same folded pricing row
// cannot both be stored, whichever node writes them; overrides without a claim
// never conflict, and re-saving the claim holder is not a conflict.
func TestDatasheetOverride_PricingClaimIsUnique(t *testing.T) {
	ctx := context.Background()
	store := setupRDBTestStore(t)
	claim := "m|bedrock|chat"
	require.NoError(t, store.UpsertDatasheetOverride(ctx, &tables.TableDatasheetOverride{
		ID: "bedrock", Provider: "bedrock", Model: "m", Mode: "chat", PricingClaim: &claim,
		PricingPatch: json.RawMessage(`{"input_cost_per_token":5}`),
	}))
	err := store.UpsertDatasheetOverride(ctx, &tables.TableDatasheetOverride{
		ID: "mantle", Provider: "bedrock_mantle", Model: "m", Mode: "chat", PricingClaim: &claim,
		PricingPatch: json.RawMessage(`{"input_cost_per_token":6}`),
	})
	require.ErrorIs(t, err, ErrDatasheetPricingClaimTaken)
	require.NoError(t, store.UpsertDatasheetOverride(ctx, &tables.TableDatasheetOverride{
		ID: "mantle-params", Provider: "bedrock_mantle", Model: "m", Mode: "chat",
		ParamsPatch: json.RawMessage(`{"max_output_tokens":200}`),
	}), "an override without a pricing claim does not conflict")
	require.NoError(t, store.UpsertDatasheetOverride(ctx, &tables.TableDatasheetOverride{
		ID: "bedrock", Provider: "bedrock", Model: "m", Mode: "chat", PricingClaim: &claim,
		PricingPatch: json.RawMessage(`{"input_cost_per_token":7}`),
	}), "re-saving the claim holder is not a conflict")

	rows, err := store.GetDatasheetOverrides(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, r := range rows {
		if r.ID == "bedrock" {
			require.NotNil(t, r.PricingClaim)
			assert.Equal(t, claim, *r.PricingClaim)
		} else {
			assert.Nil(t, r.PricingClaim)
		}
	}
}

// A context cancelled between the insert and the ID readback must not leave
// the row saved behind an error: the caller would skip its cache refresh and
// peer notification for a write that did land.
func TestDatasheetOverride_UpsertCancelledAfterInsertSavesNothing(t *testing.T) {
	// File-backed: a cancelled tx can discard its connection, and a fresh
	// :memory: connection would be an empty database.
	db, err := gorm.Open(sqlite.Open(t.TempDir()+"/datasheet.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&tables.TableDatasheetOverride{}))
	store := &RDBConfigStore{}
	store.db.Store(db)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, store.DB().Callback().Create().After("gorm:create").Register("test:cancel_after_datasheet_insert", func(db *gorm.DB) {
		if db.Statement.Table == (tables.TableDatasheetOverride{}).TableName() {
			cancel()
		}
	}))

	err = store.UpsertDatasheetOverride(ctx, &tables.TableDatasheetOverride{
		ID: "cancelled", Provider: "openai", Model: "gpt-4o", Mode: "chat",
		PricingPatch: json.RawMessage(`{"context_length":64000}`),
	})
	require.Error(t, err, "the readback runs on a cancelled context")

	rows, err := store.GetDatasheetOverrides(context.Background())
	require.NoError(t, err)
	assert.Empty(t, rows, "an upsert that returns an error must not have committed the row")
}

// TestUpdateBudgetKeepsTheBusinessUnitOwnerOnAnOwnerlessWrite pins that a budget a business unit
// holds stays the unit's when a write names no owner, as an edit of the budget's limits alone does.
// Saving that row as given would null the owner, and the unit would silently stop being capped. A
// write that names an owner is an ownership change and wins.
func TestUpdateBudgetKeepsTheBusinessUnitOwnerOnAnOwnerlessWrite(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	require.NoError(t, store.UpsertEntityType(ctx, &tables.TableEntityType{
		Slug: "business_unit", Name: "Business unit", Attachment: tables.EntityAttachmentUsers,
	}))
	for _, id := range []string{"bu-1", "bu-2"} {
		require.NoError(t, store.CreateEntity(ctx, &tables.TableEntity{EntityType: "business_unit", ID: id, Name: id}))
	}
	buType, buID := ownerPair("business_unit", "bu-1")
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{ID: "bud-bu", MaxLimit: 100, ResetDuration: "1M", OwnerType: buType, OwnerID: buID}))

	// The file's edit: a new limit, no owner named.
	require.NoError(t, store.UpdateBudget(ctx, &tables.TableBudget{ID: "bud-bu", MaxLimit: 200, ResetDuration: "1M"}))
	edited, err := store.GetBudget(ctx, "bud-bu")
	require.NoError(t, err)
	assert.Equal(t, 200.0, edited.MaxLimit)
	require.NotNil(t, edited.OwnerID, "an ownerless write must not detach the budget from its business unit")
	assert.Equal(t, "business_unit", *edited.OwnerType)
	assert.Equal(t, "bu-1", *edited.OwnerID)

	// Another unit named outright takes it.
	otherType, other := ownerPair("business_unit", "bu-2")
	require.NoError(t, store.UpdateBudget(ctx, &tables.TableBudget{ID: "bud-bu", MaxLimit: 200, ResetDuration: "1M", OwnerType: otherType, OwnerID: other}))
	moved, err := store.GetBudget(ctx, "bud-bu")
	require.NoError(t, err)
	require.NotNil(t, moved.OwnerID)
	assert.Equal(t, "bu-2", *moved.OwnerID)
}

// TestUsageResetEpochConfigUpdatesPreserveRuntime verifies configuration-shaped
// saves cannot erase durable accounting evidence, including unknown zero input.
func TestUsageResetEpochConfigUpdatesPreserveRuntime(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	epoch := time.Now().UnixNano()
	budget := &tables.TableBudget{ID: "budget-reset-evidence", MaxLimit: 100, ResetDuration: "1h", CurrentUsage: 7, LastReset: time.Now(), UsageResetEpoch: epoch}
	rate := &tables.TableRateLimit{ID: "rate-reset-evidence", TokenCurrentUsage: 9, RequestCurrentUsage: 3, TokenUsageResetEpoch: epoch, RequestUsageResetEpoch: epoch - 1}
	require.NoError(t, store.CreateBudget(ctx, budget))
	require.NoError(t, store.CreateRateLimit(ctx, rate))
	require.NoError(t, store.UpdateBudget(ctx, &tables.TableBudget{ID: budget.ID, MaxLimit: 200, ResetDuration: "1h"}))
	require.NoError(t, store.UpdateRateLimit(ctx, &tables.TableRateLimit{ID: rate.ID}))
	loadedBudget, err := store.GetBudget(ctx, budget.ID)
	require.NoError(t, err)
	loadedRate, err := store.GetRateLimit(ctx, rate.ID)
	require.NoError(t, err)
	require.Equal(t, epoch, loadedBudget.UsageResetEpoch)
	require.Equal(t, epoch, loadedRate.TokenUsageResetEpoch)
	require.Equal(t, epoch-1, loadedRate.RequestUsageResetEpoch)
	require.Equal(t, 7.0, loadedBudget.CurrentUsage)
}

func TestProviderSafeguardsClassifierRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	pair := &schemas.SafeguardsClassifier{Classifier: schemas.ProviderModel{Provider: "openai", Model: "quick"}, Reviewer: schemas.ProviderModel{Provider: "anthropic", Model: "deep"}}
	require.NoError(t, store.UpdateProvidersConfig(ctx, map[schemas.ModelProvider]ProviderConfig{schemas.OpenAI: {SafeguardsClassifier: pair}}, nil))
	all, err := store.GetProvidersConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, pair, all[schemas.OpenAI].SafeguardsClassifier)
	require.NoError(t, store.AddProvider(ctx, schemas.Anthropic, ProviderConfig{SafeguardsClassifier: pair}))
	got, err := store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	require.Equal(t, pair, got.SafeguardsClassifier)
	require.NoError(t, store.UpdateProvider(ctx, schemas.Anthropic, ProviderConfig{}))
	got, err = store.GetProviderConfig(ctx, schemas.Anthropic)
	require.NoError(t, err)
	require.Nil(t, got.SafeguardsClassifier)
}

func TestSafeguardsClassifierHashBoundary(t *testing.T) {
	pair := func(reviewer string) *schemas.SafeguardsClassifier {
		return &schemas.SafeguardsClassifier{
			Classifier: schemas.ProviderModel{Provider: schemas.OpenAI, Model: "quick"},
			Reviewer:   schemas.ProviderModel{Provider: schemas.OpenAI, Model: reviewer},
		}
	}
	t.Run("client", func(t *testing.T) {
		a := ClientConfig{SafeguardsClassifier: pair("reviewcompatConvertTextToChat:true")}
		b := ClientConfig{SafeguardsClassifier: pair("review"), Compat: CompatConfig{ConvertTextToChat: true}}
		left, err := a.GenerateClientConfigHash()
		require.NoError(t, err)
		right, err := b.GenerateClientConfigHash()
		require.NoError(t, err)
		require.NotEqual(t, left, right)
	})
	t.Run("provider", func(t *testing.T) {
		a := ProviderConfig{SafeguardsClassifier: pair("reviewsendBackRawRequest")}
		b := ProviderConfig{SafeguardsClassifier: pair("review"), SendBackRawRequest: true}
		left, err := a.GenerateConfigHash("openai")
		require.NoError(t, err)
		right, err := b.GenerateConfigHash("openai")
		require.NoError(t, err)
		require.NotEqual(t, left, right)
	})
}

// TestSafeguardThresholdsChangeTheClientConfigHash checks that each threshold setting hashes apart
// and that a config with no threshold set hashes as one without the fields.
func TestSafeguardThresholdsChangeTheClientConfigHash(t *testing.T) {
	// The hash v2.10.0 gives this config, before the thresholds existed: a stored hash must not
	// change while no threshold is set.
	representative := ClientConfig{
		DropExcessRequests: true,
		InitialPoolSize:    300,
		PrometheusLabels:   []string{"team"},
		LogRetentionDays:   30,
		SafeguardsClassifier: &schemas.SafeguardsClassifier{
			Classifier: schemas.ProviderModel{Provider: "openai", Model: "gpt-4o-mini"},
			Reviewer:   schemas.ProviderModel{Provider: "anthropic", Model: "claude-sonnet-4"},
		},
	}
	pinned, err := representative.GenerateClientConfigHash()
	require.NoError(t, err)
	require.Equal(t, "ff9ae09a6538a96c657aca9fa42031ab853ef0887054ffea9839d469722f9f3f", pinned, "a config with no threshold set hashes as v2.10.0 hashed it")
	withThreshold := representative
	withThreshold.SafeguardsClassifierThreshold = schemas.Ptr(20)
	moved, err := withThreshold.GenerateClientConfigHash()
	require.NoError(t, err)
	require.NotEqual(t, pinned, moved, "setting a threshold changes the hash")

	base, err := (&ClientConfig{}).GenerateClientConfigHash()
	require.NoError(t, err)
	hashes := map[string]bool{}
	for _, c := range []ClientConfig{
		{},
		{SafeguardsClassifierThreshold: schemas.Ptr(20)},
		{SafeguardsClassifierThreshold: schemas.Ptr(30)},
		{SafeguardsReviewerThreshold: schemas.Ptr(20)},
		{SafeguardsClassifierThreshold: schemas.Ptr(20), SafeguardsReviewerThreshold: schemas.Ptr(20)},
	} {
		got, err := c.GenerateClientConfigHash()
		require.NoError(t, err)
		require.False(t, hashes[got], "every threshold setting hashes apart")
		hashes[got] = true
	}
	require.True(t, hashes[base], "a config without thresholds hashes as before they existed")
}

// TestSafeguardThresholdsRoundTripBesideThePair checks that the thresholds are stored in their own
// columns, leaving the stored pair with only its models, and that clearing one reads back as unset.
func TestSafeguardThresholdsRoundTripBesideThePair(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	pair := &schemas.SafeguardsClassifier{Classifier: schemas.ProviderModel{Provider: "openai", Model: "quick"}, Reviewer: schemas.ProviderModel{Provider: "anthropic", Model: "deep"}}
	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{SafeguardsClassifier: pair, SafeguardsClassifierThreshold: schemas.Ptr(20), SafeguardsReviewerThreshold: schemas.Ptr(60), LogRetentionDays: 30}))
	got, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, pair, got.SafeguardsClassifier)
	require.Equal(t, 20, *got.SafeguardsClassifierThreshold)
	require.Equal(t, 60, *got.SafeguardsReviewerThreshold)

	// The stored pair holds only the models, so every released decoder reads it.
	var stored string
	require.NoError(t, store.db.Load().Raw("SELECT safeguards_classifier FROM config_client").Scan(&stored).Error)
	require.JSONEq(t, `{"classifier":{"provider":"openai","model":"quick"},"reviewer":{"provider":"anthropic","model":"deep"}}`, stored)

	require.NoError(t, store.UpdateClientConfig(ctx, &ClientConfig{SafeguardsClassifier: pair, LogRetentionDays: 30}))
	got, err = store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.Nil(t, got.SafeguardsClassifierThreshold, "a cleared threshold reads as unset")
	require.Nil(t, got.SafeguardsReviewerThreshold, "a cleared threshold reads as unset")
}

// TestSafeguardThresholdsAreBetweenOneAndOneHundred checks the range ValidateSafeguardThresholds
// accepts for each threshold.
func TestSafeguardThresholdsAreBetweenOneAndOneHundred(t *testing.T) {
	for _, tc := range []struct {
		config ClientConfig
		valid  bool
	}{
		{ClientConfig{}, true},
		{ClientConfig{SafeguardsClassifierThreshold: schemas.Ptr(1), SafeguardsReviewerThreshold: schemas.Ptr(100)}, true},
		{ClientConfig{SafeguardsClassifierThreshold: schemas.Ptr(0)}, false},
		{ClientConfig{SafeguardsClassifierThreshold: schemas.Ptr(101)}, false},
		{ClientConfig{SafeguardsReviewerThreshold: schemas.Ptr(0)}, false},
		{ClientConfig{SafeguardsReviewerThreshold: schemas.Ptr(101)}, false},
	} {
		err := ValidateSafeguardThresholds(&tc.config)
		require.Equal(t, tc.valid, err == nil, "%+v: %v", tc.config, err)
	}
}

// TestSafeguardThresholdColumnsRollback checks that the threshold columns migration adds both
// columns, drops them on rollback and adds them again.
func TestSafeguardThresholdColumnsRollback(t *testing.T) {
	db := setupRDBTestStore(t).db.Load()
	columns := []string{"safeguards_classifier_threshold", "safeguards_reviewer_threshold"}
	for _, column := range columns {
		require.NoError(t, db.Migrator().DropColumn(&tables.TableClientConfig{}, column))
	}
	runner := migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{safeguardThresholdColumnsMigration(testMigrationLogger)})
	require.NoError(t, runner.Migrate())
	for _, column := range columns {
		require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, column))
	}
	require.NoError(t, runner.RollbackLast())
	for _, column := range columns {
		require.False(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, column))
	}
	require.NoError(t, runner.Migrate())
	for _, column := range columns {
		require.True(t, db.Migrator().HasColumn(&tables.TableClientConfig{}, column))
	}
}

func TestSafeguardsClassifierRollback(t *testing.T) {
	db := setupRDBTestStore(t).db.Load()
	models := []any{&tables.TableClientConfig{}, &tables.TableProvider{}}
	for _, model := range models {
		require.NoError(t, db.Migrator().DropColumn(model, "safeguards_classifier"))
	}
	migration := safeguardsClassifierColumnsMigration(testMigrationLogger)
	runner := migrator.New(db, migrator.DefaultOptions, []*migrator.Migration{migration})
	require.NoError(t, runner.Migrate())
	for _, model := range models {
		require.True(t, db.Migrator().HasColumn(model, "safeguards_classifier"))
	}
	require.NoError(t, runner.RollbackLast())
	for _, model := range models {
		require.False(t, db.Migrator().HasColumn(model, "safeguards_classifier"))
	}
	require.NoError(t, runner.Migrate())
	for _, model := range models {
		require.True(t, db.Migrator().HasColumn(model, "safeguards_classifier"))
	}
}

// TestDeleteEntityReleasesWhatItOwned checks that deleting a record removes its links and budgets
// and leaves its keys without an owner rather than pointing at nothing.
func TestDeleteEntityReleasesWhatItOwned(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	createTestEntity(t, store, tables.EntityTypeCustomer, "cust-1", "cust-1")
	createTestEntity(t, store, tables.EntityTypeTeam, "team-1", "team-1")
	linkTestEntity(t, store, tables.EntityTypeTeam, "team-1", tables.EntityTypeCustomer, "cust-1")
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{
		ID: "bud-team", MaxLimit: 10, ResetDuration: "1M", OwnerType: schemas.Ptr(tables.EntityTypeTeam), OwnerID: schemas.Ptr("team-1"),
	}))
	require.NoError(t, store.CreateVirtualKey(ctx, &tables.TableVirtualKey{
		ID: "vk-team", Name: "vk-team", Value: *schemas.NewSecretVar("vk-team-val"), IsActive: schemas.Ptr(true),
		OwnerType: schemas.Ptr(tables.EntityTypeTeam), OwnerID: schemas.Ptr("team-1"),
	}))

	require.NoError(t, store.DeleteEntity(ctx, tables.EntityTypeTeam, "team-1"))

	_, err := store.GetEntity(ctx, tables.EntityTypeTeam, "team-1")
	assert.ErrorIs(t, err, ErrNotFound)
	links, err := store.GetEntityLinks(ctx, EntityLinksQueryParams{ParentType: tables.EntityTypeCustomer, ParentID: "cust-1"})
	require.NoError(t, err)
	assert.Empty(t, links)
	_, err = store.GetBudget(ctx, "bud-team")
	assert.ErrorIs(t, err, ErrNotFound)
	vk, err := store.GetVirtualKey(ctx, "vk-team")
	require.NoError(t, err)
	assert.Nil(t, vk.OwnerType)

	assert.ErrorIs(t, store.DeleteEntity(ctx, tables.EntityTypeTeam, "team-1"), ErrNotFound)
}

// TestEntityLinkRefusesATypeTheParentDoesNotContain checks that a customer cannot be placed in a team.
func TestEntityLinkRefusesATypeTheParentDoesNotContain(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	createTestEntity(t, store, tables.EntityTypeCustomer, "cust-1", "cust-1")
	createTestEntity(t, store, tables.EntityTypeTeam, "team-1", "team-1")
	err := store.UpsertEntityLink(ctx, &tables.TableEntityLink{
		ChildType: tables.EntityTypeCustomer, ChildID: "cust-1", ParentType: tables.EntityTypeTeam, ParentID: "team-1",
	})
	require.Error(t, err)
}

// TestUpdateBudgetKeepsTheOwnerOnAnOwnerlessWrite pins that a budget a record holds stays its own
// when a write names no owner, as an edit of the budget's limits alone does; otherwise the record
// would silently stop being capped. A
// write that names an owner is an ownership change and wins.
func TestUpdateBudgetKeepsTheOwnerOnAnOwnerlessWrite(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()
	ownerType, ownerID := tables.EntityTypeTeam, "team-1"
	createTestEntity(t, store, ownerType, ownerID, "Team 1")
	createTestEntity(t, store, ownerType, "team-2", "Team 2")
	require.NoError(t, store.CreateBudget(ctx, &tables.TableBudget{ID: "bud-bu", MaxLimit: 100, ResetDuration: "1M", OwnerType: &ownerType, OwnerID: &ownerID}))

	// The file's edit: a new limit, no owner named.
	require.NoError(t, store.UpdateBudget(ctx, &tables.TableBudget{ID: "bud-bu", MaxLimit: 200, ResetDuration: "1M"}))
	edited, err := store.GetBudget(ctx, "bud-bu")
	require.NoError(t, err)
	assert.Equal(t, 200.0, edited.MaxLimit)
	require.NotNil(t, edited.OwnerID, "an ownerless write must not detach the budget from its team")
	assert.Equal(t, ownerType, *edited.OwnerType)
	assert.Equal(t, ownerID, *edited.OwnerID)

	// Another owner named outright takes it.
	other := "team-2"
	require.NoError(t, store.UpdateBudget(ctx, &tables.TableBudget{ID: "bud-bu", MaxLimit: 200, ResetDuration: "1M", OwnerType: &ownerType, OwnerID: &other}))
	moved, err := store.GetBudget(ctx, "bud-bu")
	require.NoError(t, err)
	require.NotNil(t, moved.OwnerID)
	assert.Equal(t, other, *moved.OwnerID)
}

// linkTestEntity places one record inside another as its primary parent.
func linkTestEntity(t *testing.T, store *RDBConfigStore, childType, childID, parentType, parentID string) {
	t.Helper()
	require.NoError(t, store.UpsertEntityLink(context.Background(), &tables.TableEntityLink{
		ChildType: childType, ChildID: childID, ParentType: parentType, ParentID: parentID, IsPrimary: true,
	}))
}

func TestUpdateClientConfig_DisableBifrostUserAgentRoundTrip(t *testing.T) {
	store := setupRDBTestStore(t)
	ctx := context.Background()

	for _, disabled := range []bool{true, false} {
		err := store.UpdateClientConfig(ctx, &ClientConfig{
			EnableLogging:           new(true),
			InitialPoolSize:         100,
			LogRetentionDays:        30,
			MaxRequestBodySizeMB:    50,
			DisableBifrostUserAgent: disabled,
		})
		require.NoError(t, err)

		result, err := store.GetClientConfig(ctx)
		require.NoError(t, err)
		assert.Equal(t, disabled, result.DisableBifrostUserAgent)
	}
}

// TestUpsertModelPricesBatch_RegionalProcessingUplift_SurvivesResync pins the regional
// processing uplift columns in pricingSyncUpdateColumns: the next datasheet sync must
// update them, not keep the first values.
func TestUpsertModelPricesBatch_RegionalProcessingUplift_SurvivesResync(t *testing.T) {
	s := setupRDBTestStore(t)
	require.NoError(t, s.DB().AutoMigrate(&tables.TableModelPricing{}))
	ctx := context.Background()
	cost := func(f float64) *float64 { return &f }

	pricing := []tables.TableModelPricing{{
		Model:                                "gpt-5.4",
		Provider:                             "openai",
		Mode:                                 "chat",
		InputCostPerToken:                    cost(0.0000025),
		RegionalProcessingUpliftMultiplierUS: cost(1.1),
		RegionalProcessingUpliftMultiplierEU: cost(1.1),
	}}
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))
	pricing[0].RegionalProcessingUpliftMultiplierUS = cost(1.15)
	pricing[0].RegionalProcessingUpliftMultiplierEU = cost(1.2)
	require.NoError(t, s.UpsertModelPricesBatch(ctx, pricing))

	got, err := s.GetModelPrices(ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].RegionalProcessingUpliftMultiplierUS)
	assert.InDelta(t, 1.15, *got[0].RegionalProcessingUpliftMultiplierUS, 1e-12)
	require.NotNil(t, got[0].RegionalProcessingUpliftMultiplierEU)
	assert.InDelta(t, 1.2, *got[0].RegionalProcessingUpliftMultiplierEU, 1e-12)
}
