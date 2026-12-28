package tables

import (
	"github.com/bytedance/sonic"
	"os"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const testEncryptionKey = "test-encryption-key-for-testing-32bytes"

func init() {
	encrypt.Init(testEncryptionKey, bifrost.NewDefaultLogger(schemas.LogLevelInfo))
}

// setupTestDB creates an in-memory SQLite database with all tables migrated.
func setupTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)

	err = db.AutoMigrate(
		&TableKey{},
		&TableProvider{},
		&TableMCPClient{},
		&TablePlugin{},
		&TableVirtualKey{},
		&SessionsTable{},
		&TableOauthConfig{},
		&TableOauthToken{},
		&TableMCPOauthFlow{},
		&TableVectorStoreConfig{},
		&TableWebhookEndpoint{},
	)
	require.NoError(t, err)
	return db
}

// rawRow reads a single row from the given table without triggering GORM hooks,
// returning the raw column values as a map. This lets tests verify that encrypted
// ciphertext is actually stored in the database.
func rawRow(t *testing.T, db *gorm.DB, table string, id any) map[string]any {
	t.Helper()
	var row map[string]any
	err := db.Table(table).Where("id = ?", id).Take(&row).Error
	require.NoError(t, err)
	return row
}

func secretVarPtrValue(v *schemas.SecretVar) string {
	if v == nil {
		return ""
	}
	return v.GetValue()
}

// ============================================================================
// TableKey encryption tests
// ============================================================================

func TestTableKey_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "test-key",
		ProviderID: 1,
		Provider:   "openai",
		KeyID:      "key-uuid-1",
		Value:      *schemas.NewSecretVar("sk-secret-api-key"),
	}

	require.NoError(t, db.Create(key).Error)

	// Verify raw DB has encrypted value
	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "sk-secret-api-key", raw["value"])

	// Verify reading back decrypts
	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	assert.Equal(t, "sk-secret-api-key", found.Value.GetValue())
}

func TestTableKey_AzureFieldsEncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	endpoint := schemas.NewSecretVar("https://my-azure.openai.azure.com")
	clientSecret := schemas.NewSecretVar("azure-secret-123")

	key := &TableKey{
		Name:       "azure-key",
		ProviderID: 1,
		Provider:   "azure",
		KeyID:      "azure-uuid-1",
		Value:      *schemas.NewSecretVar("azure-api-key"),
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint:     *endpoint,
			ClientID:     schemas.NewSecretVar("azure-client-id-123"),
			ClientSecret: clientSecret,
			TenantID:     schemas.NewSecretVar("azure-tenant-id-456"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	// Verify raw DB has encrypted values
	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "https://my-azure.openai.azure.com", raw["azure_endpoint"])
	assert.NotEqual(t, "azure-client-id-123", raw["azure_client_id"])
	assert.NotEqual(t, "azure-secret-123", raw["azure_client_secret"])
	assert.NotEqual(t, "azure-tenant-id-456", raw["azure_tenant_id"])

	// Verify reading back decrypts and reconstructs AzureKeyConfig
	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	assert.Equal(t, "azure-api-key", found.Value.GetValue())
	require.NotNil(t, found.AzureKeyConfig)
	assert.Equal(t, "https://my-azure.openai.azure.com", found.AzureKeyConfig.Endpoint.GetValue())
	require.NotNil(t, found.AzureKeyConfig.ClientID)
	assert.Equal(t, "azure-client-id-123", found.AzureKeyConfig.ClientID.GetValue())
	assert.Equal(t, "azure-secret-123", found.AzureKeyConfig.ClientSecret.GetValue())
	require.NotNil(t, found.AzureKeyConfig.TenantID)
	assert.Equal(t, "azure-tenant-id-456", found.AzureKeyConfig.TenantID.GetValue())
}

func TestTableKey_VertexFieldsEncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "vertex-key",
		ProviderID: 1,
		Provider:   "vertex",
		KeyID:      "vertex-uuid-1",
		Value:      *schemas.NewSecretVar("vertex-api-key"),
		VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID:       *schemas.NewSecretVar("my-project"),
			ProjectNumber:   *schemas.NewSecretVar("123456789"),
			Region:          *schemas.NewSecretVar("us-central1"),
			AuthCredentials: *schemas.NewSecretVar(`{"type":"service_account"}`),
		},
	}

	require.NoError(t, db.Create(key).Error)

	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "my-project", raw["vertex_project_id"])
	assert.NotEqual(t, "123456789", raw["vertex_project_number"])
	assert.NotEqual(t, "us-central1", raw["vertex_region"])
	assert.NotEqual(t, `{"type":"service_account"}`, raw["vertex_auth_credentials"])

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.VertexKeyConfig)
	assert.Equal(t, "my-project", found.VertexKeyConfig.ProjectID.GetValue())
	assert.Equal(t, "123456789", found.VertexKeyConfig.ProjectNumber.GetValue())
	assert.Equal(t, "us-central1", found.VertexKeyConfig.Region.GetValue())
	assert.Equal(t, `{"type":"service_account"}`, found.VertexKeyConfig.AuthCredentials.GetValue())
}

func TestTableKey_OAuthFieldsEncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	const pemBody = "-----BEGIN RSA PRIVATE KEY-----\nMIIBOgIBAAJB\n-----END RSA PRIVATE KEY-----"

	key := &TableKey{
		Name:       "oauth-key",
		ProviderID: 1,
		Provider:   "acme_openai",
		KeyID:      "oauth-uuid-1",
		OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType:                schemas.OAuthGrantJWTBearer,
			TokenURL:                 *schemas.NewSecretVar("https://idp.example/oauth2/token"),
			ClientID:                 schemas.NewSecretVar("cid-123"),
			ClientSecret:             schemas.NewSecretVar("client-secret-456"),
			PrivateKey:               schemas.NewSecretVar(pemBody),
			Scopes:                   []string{"inference", "models"},
			Audience:                 "https://idp.example/oauth2/token",
			Issuer:                   "client-123",
			Subject:                  "svc@example",
			KeyID:                    "kid-1",
			SigningAlgorithm:         "RS512",
			AuthStyle:                schemas.OAuthAuthStyleBody,
			ExtraParams:              map[string]string{"resource": "api://x"},
			AssertionLifetimeSeconds: 120,
		},
	}

	require.NoError(t, db.Create(key).Error)

	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	// The secret and the private key are the whole credential; none of the four may sit in
	// the table as plaintext, and none may leak into the settings column.
	assert.NotEqual(t, pemBody, raw["oauth_private_key"])
	assert.NotEqual(t, "client-secret-456", raw["oauth_client_secret"])
	assert.NotEqual(t, "cid-123", raw["oauth_client_id"])
	assert.NotEqual(t, "https://idp.example/oauth2/token", raw["oauth_token_url"])
	settings, _ := raw["oauth_settings_json"].(string)
	assert.NotContains(t, settings, "client-secret-456")
	assert.NotContains(t, settings, "MIIBOgIBAAJB")
	assert.NotContains(t, settings, "cid-123")
	// extra_params may carry a credential, so the settings column is encrypted at rest too.
	assert.NotContains(t, settings, `"jwt_bearer"`)
	assert.NotContains(t, settings, "api://x")
	assert.NotEmpty(t, settings)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.OAuthKeyConfig)
	got := found.OAuthKeyConfig
	assert.Equal(t, schemas.OAuthGrantJWTBearer, got.GrantType)
	assert.Equal(t, "https://idp.example/oauth2/token", got.TokenURL.GetValue())
	require.NotNil(t, got.ClientID)
	assert.Equal(t, "cid-123", got.ClientID.GetValue())
	require.NotNil(t, got.ClientSecret)
	assert.Equal(t, "client-secret-456", got.ClientSecret.GetValue())
	require.NotNil(t, got.PrivateKey)
	assert.Equal(t, pemBody, got.PrivateKey.GetValue())
	assert.Equal(t, []string{"inference", "models"}, got.Scopes)
	assert.Equal(t, "https://idp.example/oauth2/token", got.Audience)
	assert.Equal(t, "client-123", got.Issuer)
	assert.Equal(t, "svc@example", got.Subject)
	assert.Equal(t, "kid-1", got.KeyID)
	assert.Equal(t, "RS512", got.SigningAlgorithm)
	assert.Equal(t, schemas.OAuthAuthStyleBody, got.AuthStyle)
	assert.Equal(t, map[string]string{"resource": "api://x"}, got.ExtraParams)
	assert.Equal(t, 120, got.AssertionLifetimeSeconds)
}

func TestTableKey_OAuthClientCredentialsOmitsUnsetFields(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "oauth-cc",
		ProviderID: 1,
		Provider:   "acme_openai",
		KeyID:      "oauth-uuid-2",
		OAuthKeyConfig: &schemas.OAuthKeyConfig{
			GrantType:    schemas.OAuthGrantClientCredentials,
			TokenURL:     *schemas.NewSecretVar("https://idp.example/token"),
			ClientID:     schemas.NewSecretVar("id"),
			ClientSecret: schemas.NewSecretVar("secret"),
		},
	}
	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.OAuthKeyConfig)
	assert.Nil(t, found.OAuthKeyConfig.PrivateKey, "an unset private key must round-trip as nil, not as an empty secret")
	assert.Empty(t, found.OAuthKeyConfig.Scopes)
	assert.Equal(t, schemas.OAuthGrantClientCredentials, found.OAuthKeyConfig.GrantType)
}

func TestTableKey_NoOAuthConfig_LeavesNil(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "static-key",
		ProviderID: 1,
		Provider:   "openai",
		KeyID:      "static-uuid-1",
		Value:      *schemas.NewSecretVar("sk-test"),
	}
	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	assert.Nil(t, found.OAuthKeyConfig, "a static key must not gain an empty oauth config on read")
}

// TestTableKey_AnthropicWorkloadIdentityEncryptDecrypt pins the anthropic_workload_identity_json
// column: every field survives save and find, the identity token is never readable at rest, and an
// env reference is stored as the reference rather than the value it resolves to.
func TestTableKey_AnthropicWorkloadIdentityEncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)
	t.Setenv("TEST_ANTHROPIC_WIF_ORG_ID", "8c1d0f5e-0000-4000-8000-000000000001")

	const jwt = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJzeXN0ZW06c2VydmljZWFjY291bnQ6Ymlmcm9zdCJ9.c2lnbmF0dXJl"
	key := &TableKey{
		Name:       "anthropic-wif-key",
		ProviderID: 1,
		Provider:   "anthropic",
		KeyID:      "anthropic-wif-uuid-1",
		AnthropicKeyConfig: &schemas.AnthropicKeyConfig{
			WorkloadIdentity: &schemas.AnthropicWorkloadIdentityConfig{
				FederationRuleID: *schemas.NewSecretVar("fdrl_01abc"),
				OrganizationID:   *schemas.NewSecretVar("env.TEST_ANTHROPIC_WIF_ORG_ID"),
				ServiceAccountID: *schemas.NewSecretVar("svac_01def"),
				WorkspaceID:      schemas.NewSecretVar("wrkspc_01ghi"),
				IdentitySource:   &schemas.IdentitySource{Type: schemas.IdentitySourceInline, Token: schemas.NewSecretVar(jwt)},
			},
		},
	}
	require.NoError(t, db.Create(key).Error)

	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	stored, _ := raw["anthropic_workload_identity_json"].(string)
	require.NotEmpty(t, stored)
	assert.NotContains(t, stored, jwt, "the identity token must be encrypted at rest")
	assert.NotContains(t, stored, "fdrl_01abc", "the whole block is encrypted, not only the token")
	plain, err := encrypt.Decrypt(stored)
	require.NoError(t, err)
	assert.Contains(t, plain, `"organization_id":"env.TEST_ANTHROPIC_WIF_ORG_ID"`)
	assert.NotContains(t, plain, "8c1d0f5e", "the resolved env value must not be persisted")

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.True(t, found.AnthropicKeyConfig.HasWorkloadIdentity())
	got := found.AnthropicKeyConfig.WorkloadIdentity
	assert.Equal(t, "fdrl_01abc", got.FederationRuleID.GetValue())
	assert.True(t, got.OrganizationID.IsFromEnv(), "the env reference must survive persistence")
	assert.Equal(t, "env.TEST_ANTHROPIC_WIF_ORG_ID", got.OrganizationID.GetRawRef())
	assert.Equal(t, "8c1d0f5e-0000-4000-8000-000000000001", got.OrganizationID.GetValue())
	assert.Equal(t, "svac_01def", got.ServiceAccountID.GetValue())
	assert.Equal(t, "wrkspc_01ghi", secretVarPtrValue(got.WorkspaceID))
	require.NotNil(t, got.IdentitySource)
	assert.Equal(t, schemas.IdentitySourceInline, got.IdentitySource.Type)
	assert.Equal(t, jwt, secretVarPtrValue(got.IdentitySource.Token))

	// Clearing the block clears the column.
	found.AnthropicKeyConfig = nil
	require.NoError(t, db.Save(&found).Error)
	assert.Nil(t, rawRow(t, db, "config_keys", key.ID)["anthropic_workload_identity_json"])
	var cleared TableKey
	require.NoError(t, db.First(&cleared, key.ID).Error)
	assert.Nil(t, cleared.AnthropicKeyConfig)
}

func TestTableKey_AnthropicWorkloadIdentityOmitsUnsetFields(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "anthropic-wif-file",
		ProviderID: 1,
		Provider:   "anthropic",
		KeyID:      "anthropic-wif-uuid-2",
		AnthropicKeyConfig: &schemas.AnthropicKeyConfig{
			WorkloadIdentity: &schemas.AnthropicWorkloadIdentityConfig{
				FederationRuleID: *schemas.NewSecretVar("fdrl_01abc"),
				OrganizationID:   *schemas.NewSecretVar("org-uuid"),
				ServiceAccountID: *schemas.NewSecretVar("svac_01def"),
				IdentitySource:   &schemas.IdentitySource{Type: schemas.IdentitySourceFile, Path: schemas.NewSecretVar("/var/run/secrets/anthropic/token")},
			},
		},
	}
	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.True(t, found.AnthropicKeyConfig.HasWorkloadIdentity())
	src := found.AnthropicKeyConfig.WorkloadIdentity.IdentitySource
	require.NotNil(t, src)
	assert.Equal(t, "/var/run/secrets/anthropic/token", secretVarPtrValue(src.Path))
	assert.Nil(t, src.Token, "an unset identity token must round-trip as nil")
	assert.Nil(t, found.AnthropicKeyConfig.WorkloadIdentity.WorkspaceID)
	assert.NoError(t, found.AnthropicKeyConfig.WorkloadIdentity.Validate(), "the reloaded block must still validate")
}

func TestTableKey_NoAnthropicConfig_LeavesNil(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "anthropic-static",
		ProviderID: 1,
		Provider:   "anthropic",
		KeyID:      "anthropic-static-uuid-1",
		Value:      *schemas.NewSecretVar("sk-ant-test"),
	}
	require.NoError(t, db.Create(key).Error)

	assert.Nil(t, rawRow(t, db, "config_keys", key.ID)["anthropic_workload_identity_json"])
	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	assert.Nil(t, found.AnthropicKeyConfig, "a static key must not gain an empty anthropic config on read")
}

func TestTableKey_BedrockFieldsEncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "bedrock-key",
		ProviderID: 1,
		Provider:   "bedrock",
		KeyID:      "bedrock-uuid-1",
		Value:      *schemas.NewSecretVar("bedrock-val"),
		Aliases:    schemas.KeyAliases{"model-a": {ModelID: "profile-a"}},
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIAIOSFODNN7EXAMPLE"),
			SecretKey: *schemas.NewSecretVar("wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"),
			Region:    schemas.NewSecretVar("us-west-2"),
			ARN:       schemas.NewSecretVar("arn:aws:iam::123456789:role/test"),
			ProjectID: schemas.NewSecretVar("proj_bedrock123"),
			BatchS3Config: &schemas.BatchS3Config{
				Buckets: []schemas.S3BucketConfig{
					{BucketName: "my-batch-bucket", Prefix: "jobs/", IsDefault: true},
				},
			},
		},
	}

	require.NoError(t, db.Create(key).Error)

	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "AKIAIOSFODNN7EXAMPLE", raw["bedrock_access_key"])
	assert.NotEqual(t, "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", raw["bedrock_secret_key"])
	assert.NotEqual(t, "us-west-2", raw["bedrock_region"])
	assert.NotEqual(t, "arn:aws:iam::123456789:role/test", raw["bedrock_arn"])
	assert.NotEqual(t, "proj_bedrock123", raw["bedrock_project_id"])
	rawAliasesVal := raw["aliases_json"]
	require.NotNil(t, rawAliasesVal, "aliases_json should be present in raw row")
	var rawAliasesStr string
	switch v := rawAliasesVal.(type) {
	case string:
		rawAliasesStr = v
	case []byte:
		rawAliasesStr = string(v)
	}
	require.NotEmpty(t, rawAliasesStr, "aliases_json should not be empty")
	assert.NotContains(t, rawAliasesStr, "profile-a")
	if rawBatch, ok := raw["bedrock_batch_s3_config_json"].(string); ok {
		assert.NotContains(t, rawBatch, "my-batch-bucket")
	}

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.BedrockKeyConfig)
	assert.Equal(t, "AKIAIOSFODNN7EXAMPLE", found.BedrockKeyConfig.AccessKey.GetValue())
	assert.Equal(t, "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", found.BedrockKeyConfig.SecretKey.GetValue())
	require.NotNil(t, found.BedrockKeyConfig.Region)
	assert.Equal(t, "us-west-2", found.BedrockKeyConfig.Region.GetValue())
	require.NotNil(t, found.BedrockKeyConfig.ARN)
	assert.Equal(t, "arn:aws:iam::123456789:role/test", found.BedrockKeyConfig.ARN.GetValue())
	require.NotNil(t, found.BedrockKeyConfig.ProjectID)
	assert.Equal(t, "proj_bedrock123", found.BedrockKeyConfig.ProjectID.GetValue())
	assert.Equal(t, "profile-a", found.Aliases["model-a"].ModelID)
	require.NotNil(t, found.BedrockKeyConfig.BatchS3Config)
	require.Len(t, found.BedrockKeyConfig.BatchS3Config.Buckets, 1)
	assert.Equal(t, "my-batch-bucket", found.BedrockKeyConfig.BatchS3Config.Buckets[0].BucketName)
	assert.Equal(t, "jobs/", found.BedrockKeyConfig.BatchS3Config.Buckets[0].Prefix)
	assert.True(t, found.BedrockKeyConfig.BatchS3Config.Buckets[0].IsDefault)
}

// batch_s3_config is stored as one JSON column, so allow_any_bucket travels in it with the bucket
// list: written, encrypted, read back, with and without a list.
func TestTableKey_BedrockAllowAnyBucketRoundTrips(t *testing.T) {
	for name, batch := range map[string]string{
		"alone":         `{"allow_any_bucket":true}`,
		"beside a list": `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}],"allow_any_bucket":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			db := setupTestDB(t)
			var cfg schemas.BatchS3Config
			require.NoError(t, sonic.Unmarshal([]byte(batch), &cfg))
			key := &TableKey{
				Name: "bedrock-opt-out", ProviderID: 1, Provider: "bedrock", KeyID: "bedrock-opt-out-" + name,
				BedrockKeyConfig: &schemas.BedrockKeyConfig{
					AccessKey:     *schemas.NewSecretVar("AKIAIOSFODNN7EXAMPLE"),
					SecretKey:     *schemas.NewSecretVar("secret"),
					Region:        schemas.NewSecretVar("us-east-1"),
					BatchS3Config: &cfg,
				},
			}
			require.NoError(t, db.Create(key).Error)

			var found TableKey
			require.NoError(t, db.First(&found, key.ID).Error)
			require.NotNil(t, found.BedrockKeyConfig)
			require.NotNil(t, found.BedrockKeyConfig.BatchS3Config, "the batch config was lost on read")
			data, err := sonic.Marshal(found.BedrockKeyConfig.BatchS3Config)
			require.NoError(t, err)
			assert.Contains(t, string(data), `"allow_any_bucket":true`, "allow_any_bucket did not survive the key JSON column")
		})
	}
}

// A Vertex key's allow_any_bucket is stored inside the batch_gcs_config JSON column, alone or beside a
// bucket list, and read back unchanged, as on Bedrock.
func TestTableKey_VertexAllowAnyBucketRoundTrips(t *testing.T) {
	for name, batch := range map[string]string{
		"alone":         `{"allow_any_bucket":true}`,
		"beside a list": `{"buckets":[{"bucket_name":"team-files","prefix":"uploads/"}],"allow_any_bucket":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			db := setupTestDB(t)
			var cfg schemas.BatchGCSConfig
			require.NoError(t, sonic.Unmarshal([]byte(batch), &cfg))
			key := &TableKey{
				Name: "vertex-opt-out", ProviderID: 1, Provider: "vertex", KeyID: "vertex-opt-out-" + name,
				VertexKeyConfig: &schemas.VertexKeyConfig{
					ProjectID:      *schemas.NewSecretVar("my-project"),
					Region:         *schemas.NewSecretVar("us-central1"),
					BatchGCSConfig: &cfg,
				},
			}
			require.NoError(t, db.Create(key).Error)

			var found TableKey
			require.NoError(t, db.First(&found, key.ID).Error)
			require.NotNil(t, found.VertexKeyConfig)
			require.NotNil(t, found.VertexKeyConfig.BatchGCSConfig, "the batch config was lost on read")
			data, err := sonic.Marshal(found.VertexKeyConfig.BatchGCSConfig)
			require.NoError(t, err)
			assert.Contains(t, string(data), `"allow_any_bucket":true`, "allow_any_bucket did not survive the key JSON column")
		})
	}
}

func TestTableKey_SecretVarNotEncrypted(t *testing.T) {
	db := setupTestDB(t)

	// When the value comes from an env var, it should NOT be encrypted
	key := &TableKey{
		Name:       "env-key",
		ProviderID: 1,
		Provider:   "openai",
		KeyID:      "env-uuid-1",
		Value:      *schemas.NewSecretVar("env.OPENAI_API_KEY"),
	}

	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	// The value should be readable (either the env var value or empty if not set)
	assert.True(t, found.Value.IsFromSecret())
}

// ============================================================================
// TableProvider encryption tests
// ============================================================================

func TestTableProvider_ProxyConfigEncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	proxyConfig := &schemas.ProxyConfig{
		URL: schemas.NewSecretVar("https://proxy.example.com"),
	}

	provider := &TableProvider{
		Name:        "openai",
		ProxyConfig: proxyConfig,
	}

	require.NoError(t, db.Create(provider).Error)

	raw := rawRow(t, db, "config_providers", provider.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	// The proxy config JSON should be encrypted (not valid JSON anymore)
	rawProxy, ok := raw["proxy_config_json"].(string)
	assert.True(t, ok)
	assert.NotContains(t, rawProxy, "proxy.example.com")

	var found TableProvider
	require.NoError(t, db.First(&found, provider.ID).Error)
	require.NotNil(t, found.ProxyConfig)
	assert.Equal(t, "https://proxy.example.com", secretVarPtrValue(found.ProxyConfig.URL))
}

func TestTableProvider_NoProxyConfig_NoEncryption(t *testing.T) {
	db := setupTestDB(t)

	provider := &TableProvider{
		Name: "anthropic",
	}

	require.NoError(t, db.Create(provider).Error)

	raw := rawRow(t, db, "config_providers", provider.ID)
	// Without proxy config, encryption status should remain plain_text
	assert.NotEqual(t, "encrypted", raw["encryption_status"])
}

// ============================================================================
// TableMCPClient encryption tests
// ============================================================================

func TestTableMCPClient_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	connStr := schemas.NewSecretVar("https://mcp-server.example.com/sse")
	client := &TableMCPClient{
		ClientID:         "mcp-1",
		Name:             "test-mcp",
		ConnectionType:   "sse",
		ConnectionString: connStr,
		Headers: map[string]schemas.SecretVar{
			"Authorization": *schemas.NewSecretVar("Bearer secret-token"),
		},
	}

	require.NoError(t, db.Create(client).Error)

	raw := rawRow(t, db, "config_mcp_clients", client.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	// Connection string should be encrypted
	rawConnStr, ok := raw["connection_string"].(string)
	assert.True(t, ok)
	assert.NotContains(t, rawConnStr, "mcp-server.example.com")
	// Headers JSON should be encrypted
	rawHeaders, ok := raw["headers_json"].(string)
	assert.True(t, ok)
	assert.NotContains(t, rawHeaders, "secret-token")

	var found TableMCPClient
	require.NoError(t, db.First(&found, client.ID).Error)
	assert.Equal(t, "https://mcp-server.example.com/sse", found.ConnectionString.GetValue())
	require.Contains(t, found.Headers, "Authorization")
	assert.Equal(t, "Bearer secret-token", found.Headers["Authorization"].Val)
}

func TestTableMCPClient_SecretVarConnectionString_NotEncrypted(t *testing.T) {
	db := setupTestDB(t)

	connStr := schemas.NewSecretVar("env.MCP_SERVER_URL")
	client := &TableMCPClient{
		ClientID:         "mcp-env",
		Name:             "env-mcp",
		ConnectionType:   "sse",
		ConnectionString: connStr,
	}

	require.NoError(t, db.Create(client).Error)

	var found TableMCPClient
	require.NoError(t, db.First(&found, client.ID).Error)
	assert.True(t, found.ConnectionString.IsFromSecret())
}

// ============================================================================
// TablePlugin encryption tests
// ============================================================================

func TestTablePlugin_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	plugin := &TablePlugin{
		Name:    "test-plugin",
		Enabled: true,
		Config:  map[string]any{"api_key": "secret-plugin-key", "endpoint": "https://plugin.example.com"},
	}

	require.NoError(t, db.Create(plugin).Error)

	raw := rawRow(t, db, "config_plugins", plugin.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	rawConfig, ok := raw["config_json"].(string)
	assert.True(t, ok)
	assert.NotContains(t, rawConfig, "secret-plugin-key")

	var found TablePlugin
	require.NoError(t, db.First(&found, plugin.ID).Error)
	configMap, ok := found.Config.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "secret-plugin-key", configMap["api_key"])
}

func TestTablePlugin_EmptyConfig_NoEncryption(t *testing.T) {
	db := setupTestDB(t)

	plugin := &TablePlugin{
		Name:    "empty-plugin",
		Enabled: true,
		// nil Config will serialize to "{}"
	}

	require.NoError(t, db.Create(plugin).Error)

	raw := rawRow(t, db, "config_plugins", plugin.ID)
	assert.NotEqual(t, "encrypted", raw["encryption_status"])
}

// ============================================================================
// TableVirtualKey encryption tests
// ============================================================================

func TestTableVirtualKey_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	vk := &TableVirtualKey{
		ID:       "vk-1",
		Name:     "test-vk",
		Value:    *schemas.NewSecretVar("vk-secret-value-xyz"),
		IsActive: bifrost.Ptr(true),
	}

	require.NoError(t, db.Create(vk).Error)

	raw := rawRow(t, db, "governance_virtual_keys", "vk-1")
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "vk-secret-value-xyz", raw["value"])

	// Verify hash was computed from plaintext
	expectedHash := encrypt.HashSHA256("vk-secret-value-xyz")
	assert.Equal(t, expectedHash, raw["value_hash"])

	var found TableVirtualKey
	require.NoError(t, db.First(&found, "id = ?", "vk-1").Error)
	assert.Equal(t, "vk-secret-value-xyz", found.Value.GetValue())
	assert.Equal(t, expectedHash, found.ValueHash)
}

func TestTableVirtualKey_HashComputedBeforeEncryption(t *testing.T) {
	db := setupTestDB(t)

	vk := &TableVirtualKey{
		ID:       "vk-hash",
		Name:     "hash-test",
		Value:    *schemas.NewSecretVar("plaintext-value"),
		IsActive: bifrost.Ptr(true),
	}

	require.NoError(t, db.Create(vk).Error)

	raw := rawRow(t, db, "governance_virtual_keys", "vk-hash")
	// Hash should be of the plaintext, not the ciphertext
	assert.Equal(t, encrypt.HashSHA256("plaintext-value"), raw["value_hash"])
}

// ============================================================================
// SessionsTable encryption tests
// ============================================================================

func TestSessionsTable_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	session := &SessionsTable{
		Token:     "session-secret-token-abc",
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}

	require.NoError(t, db.Create(session).Error)

	raw := rawRow(t, db, "sessions", session.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "session-secret-token-abc", raw["token"])

	// Verify hash was computed from plaintext
	expectedHash := encrypt.HashSHA256("session-secret-token-abc")
	assert.Equal(t, expectedHash, raw["token_hash"])

	var found SessionsTable
	require.NoError(t, db.First(&found, session.ID).Error)
	assert.Equal(t, "session-secret-token-abc", found.Token)
}

func TestSessionsTable_HashComputedBeforeEncryption(t *testing.T) {
	db := setupTestDB(t)

	session := &SessionsTable{
		Token:     "hash-test-token",
		ExpiresAt: time.Now().Add(time.Hour),
	}

	require.NoError(t, db.Create(session).Error)

	raw := rawRow(t, db, "sessions", session.ID)
	assert.Equal(t, encrypt.HashSHA256("hash-test-token"), raw["token_hash"])
}

// ============================================================================
// TableOauthConfig encryption tests
// ============================================================================

func TestTableOauthConfig_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	config := &TableOauthConfig{
		ID:           "oauth-cfg-1",
		ClientID:     schemas.NewSecretVar("client-id-public"),
		ClientSecret: schemas.NewSecretVar("super-secret-client-secret"),
		RedirectURI:  "https://example.com/callback",
	}

	require.NoError(t, db.Create(config).Error)

	raw := rawRow(t, db, "oauth_configs", "oauth-cfg-1")
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "super-secret-client-secret", raw["client_secret"])

	var found TableOauthConfig
	require.NoError(t, db.First(&found, "id = ?", "oauth-cfg-1").Error)
	assert.Equal(t, "super-secret-client-secret", found.ClientSecret.GetValue())
	// Non-sensitive fields should be unchanged
	assert.Equal(t, "client-id-public", found.ClientID.GetValue())
	assert.Equal(t, "https://example.com/callback", found.RedirectURI)
}

func TestTableOauthConfig_EmptySecret_NoError(t *testing.T) {
	db := setupTestDB(t)

	config := &TableOauthConfig{
		ID:          "oauth-cfg-empty",
		RedirectURI: "https://example.com/callback",
	}

	require.NoError(t, db.Create(config).Error)

	var found TableOauthConfig
	require.NoError(t, db.First(&found, "id = ?", "oauth-cfg-empty").Error)
	assert.Equal(t, "", found.ClientSecret.GetValue())
}

// TestTableOauthConfig_SecretRef_StampsStatus covers a client_secret held as an
// env/vault reference. There is nothing to cipher, but the row must still leave
// plain_text: the startup backfill selects on that column, so a row left behind
// is re-selected and re-written on every boot.
func TestTableOauthConfig_SecretRef_StampsStatus(t *testing.T) {
	for _, ref := range []string{"vault.oauth_configs/cfg/client_secret", "env.OAUTH_CLIENT_SECRET"} {
		t.Run(ref, func(t *testing.T) {
			db := setupTestDB(t)

			config := &TableOauthConfig{
				ID:           "oauth-cfg-ref",
				ClientSecret: schemas.NewSecretVar(ref),
				RedirectURI:  "https://example.com/callback",
			}
			require.NoError(t, db.Create(config).Error)

			raw := rawRow(t, db, "oauth_configs", "oauth-cfg-ref")
			assert.Equal(t, "encrypted", raw["encryption_status"])
			assert.Equal(t, ref, raw["client_secret"], "the reference must be stored verbatim, not ciphered")

			var found TableOauthConfig
			require.NoError(t, db.First(&found, "id = ?", "oauth-cfg-ref").Error)
			assert.Equal(t, ref, found.ClientSecret.GetRawRef())
		})
	}
}

// TestTableMCPOauthFlow_EncryptDecrypt covers the CodeVerifier encrypt/decrypt
// round trip that TestTableOauthConfig_EncryptDecrypt used to exercise before
// PKCE fields moved off TableOauthConfig onto TableMCPOauthFlow (see that
// migration).
func TestTableMCPOauthFlow_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	flow := &TableMCPOauthFlow{
		ID:            "flow-1",
		MCPClientID:   "mcp-1",
		OauthConfigID: "oauth-cfg-1",
		State:         "csrf-state-token",
		CodeVerifier:  "pkce-code-verifier-secret",
		FlowMode:      "admin",
		ExpiresAt:     time.Now().Add(15 * time.Minute),
	}

	require.NoError(t, db.Create(flow).Error)

	raw := rawRow(t, db, "mcp_oauth_flows", "flow-1")
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "pkce-code-verifier-secret", raw["code_verifier"])

	var found TableMCPOauthFlow
	require.NoError(t, db.First(&found, "id = ?", "flow-1").Error)
	assert.Equal(t, "pkce-code-verifier-secret", found.CodeVerifier)
	// Non-sensitive fields should be unchanged
	assert.Equal(t, "csrf-state-token", found.State)
}

func TestTableMCPOauthFlow_EmptyCodeVerifier_NoError(t *testing.T) {
	db := setupTestDB(t)

	flow := &TableMCPOauthFlow{
		ID:            "flow-empty",
		MCPClientID:   "mcp-1",
		OauthConfigID: "oauth-cfg-1",
		State:         "csrf-state-empty",
		FlowMode:      "admin",
		ExpiresAt:     time.Now().Add(15 * time.Minute),
	}

	require.NoError(t, db.Create(flow).Error)

	var found TableMCPOauthFlow
	require.NoError(t, db.First(&found, "id = ?", "flow-empty").Error)
	assert.Equal(t, "", found.CodeVerifier)
}

// ============================================================================
// TableOauthToken encryption tests
// ============================================================================

func TestTableOauthToken_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	token := &TableOauthToken{
		ID:           "oauth-tok-1",
		AccessToken:  "access-token-secret-value",
		RefreshToken: "refresh-token-secret-value",
		TokenType:    "Bearer",
		ExpiresAt:    bifrost.Ptr(time.Now().Add(time.Hour)),
	}

	require.NoError(t, db.Create(token).Error)

	raw := rawRow(t, db, "oauth_tokens", "oauth-tok-1")
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "access-token-secret-value", raw["access_token"])
	assert.NotEqual(t, "refresh-token-secret-value", raw["refresh_token"])

	var found TableOauthToken
	require.NoError(t, db.First(&found, "id = ?", "oauth-tok-1").Error)
	assert.Equal(t, "access-token-secret-value", found.AccessToken)
	assert.Equal(t, "refresh-token-secret-value", found.RefreshToken)
}

func TestTableOauthToken_EmptyRefreshToken(t *testing.T) {
	db := setupTestDB(t)

	token := &TableOauthToken{
		ID:          "oauth-tok-norefresh",
		AccessToken: "access-only-token",
		TokenType:   "Bearer",
		ExpiresAt:   bifrost.Ptr(time.Now().Add(time.Hour)),
	}

	require.NoError(t, db.Create(token).Error)

	var found TableOauthToken
	require.NoError(t, db.First(&found, "id = ?", "oauth-tok-norefresh").Error)
	assert.Equal(t, "access-only-token", found.AccessToken)
	assert.Equal(t, "", found.RefreshToken)
}

// ============================================================================
// TableVectorStoreConfig encryption tests
// ============================================================================

func TestTableVectorStoreConfig_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	configJSON := `{"host":"redis.example.com","port":6379,"password":"redis-secret"}`
	vs := &TableVectorStoreConfig{
		Enabled: true,
		Type:    "redis",
		Config:  &configJSON,
	}

	require.NoError(t, db.Create(vs).Error)

	raw := rawRow(t, db, "config_vector_store", vs.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	rawConfig, ok := raw["config"].(string)
	assert.True(t, ok)
	assert.NotContains(t, rawConfig, "redis-secret")

	var found TableVectorStoreConfig
	require.NoError(t, db.First(&found, vs.ID).Error)
	require.NotNil(t, found.Config)
	assert.Contains(t, *found.Config, "redis-secret")
	assert.Contains(t, *found.Config, "redis.example.com")
}

func TestTableVectorStoreConfig_NilConfig_NoEncryption(t *testing.T) {
	db := setupTestDB(t)

	vs := &TableVectorStoreConfig{
		Enabled: false,
		Type:    "redis",
	}

	require.NoError(t, db.Create(vs).Error)

	raw := rawRow(t, db, "config_vector_store", vs.ID)
	assert.NotEqual(t, "encrypted", raw["encryption_status"])
}

// ============================================================================
// Round-trip: save, read, update, read again
// ============================================================================

func TestTableKey_UpdatePreservesDecryption(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "update-key",
		ProviderID: 1,
		Provider:   "openai",
		KeyID:      "update-uuid",
		Value:      *schemas.NewSecretVar("original-key"),
	}
	require.NoError(t, db.Create(key).Error)

	// Read back
	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	assert.Equal(t, "original-key", found.Value.GetValue())

	// Update value
	found.Value = *schemas.NewSecretVar("updated-key")
	require.NoError(t, db.Save(&found).Error)

	// Read again
	var found2 TableKey
	require.NoError(t, db.First(&found2, key.ID).Error)
	assert.Equal(t, "updated-key", found2.Value.GetValue())

	// Verify DB still has encrypted value
	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "updated-key", raw["value"])
}

func TestSessionsTable_UpdatePreservesDecryption(t *testing.T) {
	db := setupTestDB(t)

	session := &SessionsTable{
		Token:     "original-token",
		ExpiresAt: time.Now().Add(time.Hour),
	}
	require.NoError(t, db.Create(session).Error)

	var found SessionsTable
	require.NoError(t, db.First(&found, session.ID).Error)
	assert.Equal(t, "original-token", found.Token)

	found.Token = "updated-token"
	require.NoError(t, db.Save(&found).Error)

	var found2 SessionsTable
	require.NoError(t, db.First(&found2, session.ID).Error)
	assert.Equal(t, "updated-token", found2.Token)

	raw := rawRow(t, db, "sessions", session.ID)
	assert.Equal(t, encrypt.HashSHA256("updated-token"), raw["token_hash"])
}

// ============================================================================
// Helper function unit tests
// ============================================================================

func TestEncryptString_NilIsNoop(t *testing.T) {
	require.NoError(t, encryptString(nil))
}

func TestEncryptString_EmptyIsNoop(t *testing.T) {
	s := ""
	require.NoError(t, encryptString(&s))
	assert.Equal(t, "", s)
}

func TestDecryptString_NilIsNoop(t *testing.T) {
	require.NoError(t, decryptString(nil))
}

func TestDecryptString_EmptyIsNoop(t *testing.T) {
	s := ""
	require.NoError(t, decryptString(&s))
	assert.Equal(t, "", s)
}

func TestEncryptDecryptString_RoundTrip(t *testing.T) {
	original := "my-secret-value"
	s := original
	require.NoError(t, encryptString(&s))
	assert.NotEqual(t, original, s, "should be encrypted")
	require.NoError(t, decryptString(&s))
	assert.Equal(t, original, s, "should match after decrypt")
}

func TestEncryptSecretVar_NilIsNoop(t *testing.T) {
	require.NoError(t, encryptSecretVar(nil))
}

func TestEncryptSecretVar_EmptyValueIsNoop(t *testing.T) {
	ev := schemas.NewSecretVar("")
	require.NoError(t, encryptSecretVar(ev))
	assert.Equal(t, "", ev.Val)
}

func TestEncryptSecretVar_EnvRefIsNoop(t *testing.T) {
	ev := schemas.NewSecretVar("env.MY_VAR")
	originalVal := ev.Val
	require.NoError(t, encryptSecretVar(ev))
	// Value should not change — env var references are never encrypted
	assert.Equal(t, originalVal, ev.Val)
	assert.True(t, ev.IsFromSecret())
}

func TestDecryptSecretVar_NilIsNoop(t *testing.T) {
	require.NoError(t, decryptSecretVar(nil))
}

func TestDecryptSecretVar_EmptyValueIsNoop(t *testing.T) {
	ev := schemas.NewSecretVar("")
	require.NoError(t, decryptSecretVar(ev))
	assert.Equal(t, "", ev.Val)
}

func TestDecryptSecretVar_EnvRefIsNoop(t *testing.T) {
	ev := schemas.NewSecretVar("env.MY_VAR")
	originalVal := ev.Val
	require.NoError(t, decryptSecretVar(ev))
	assert.Equal(t, originalVal, ev.Val)
}

func TestEncryptDecryptSecretVar_RoundTrip(t *testing.T) {
	ev := schemas.NewSecretVar("super-secret")
	require.NoError(t, encryptSecretVar(ev))
	assert.NotEqual(t, "super-secret", ev.Val)
	require.NoError(t, decryptSecretVar(ev))
	assert.Equal(t, "super-secret", ev.Val)
}

func TestEncryptSecretVarPtr_NilOuterIsNoop(t *testing.T) {
	require.NoError(t, encryptSecretVarPtr(nil))
}

func TestEncryptSecretVarPtr_NilInnerIsNoop(t *testing.T) {
	var ev *schemas.SecretVar
	require.NoError(t, encryptSecretVarPtr(&ev))
}

func TestDecryptSecretVarPtr_NilOuterIsNoop(t *testing.T) {
	require.NoError(t, decryptSecretVarPtr(nil))
}

func TestDecryptSecretVarPtr_NilInnerIsNoop(t *testing.T) {
	var ev *schemas.SecretVar
	require.NoError(t, decryptSecretVarPtr(&ev))
}

func TestEncryptDecryptSecretVarPtr_RoundTrip(t *testing.T) {
	ev := schemas.NewSecretVar("ptr-secret")
	require.NoError(t, encryptSecretVarPtr(&ev))
	assert.NotEqual(t, "ptr-secret", ev.Val)
	require.NoError(t, decryptSecretVarPtr(&ev))
	assert.Equal(t, "ptr-secret", ev.Val)
}

// ============================================================================
// TableKey — BedrockSessionToken (pointer SecretVar field)
// ============================================================================

func TestTableKey_BedrockSessionTokenEncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	sessionToken := schemas.NewSecretVar("FwoGZXIvYXdzEBYaDH...")
	region := schemas.NewSecretVar("us-east-1")

	key := &TableKey{
		Name:       "bedrock-session-key",
		ProviderID: 1,
		Provider:   "bedrock",
		KeyID:      "bedrock-st-uuid",
		Value:      *schemas.NewSecretVar("bedrock-val-2"),
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey:    *schemas.NewSecretVar("AKIA-ST-EXAMPLE"),
			SecretKey:    *schemas.NewSecretVar("wJalr-ST-EXAMPLE"),
			SessionToken: sessionToken,
			Region:       region,
		},
	}

	require.NoError(t, db.Create(key).Error)

	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	// SessionToken and Region should be encrypted in the raw DB
	assert.NotEqual(t, "FwoGZXIvYXdzEBYaDH...", raw["bedrock_session_token"])
	assert.NotEqual(t, "us-east-1", raw["bedrock_region"])

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.BedrockKeyConfig)
	require.NotNil(t, found.BedrockKeyConfig.SessionToken)
	assert.Equal(t, "FwoGZXIvYXdzEBYaDH...", found.BedrockKeyConfig.SessionToken.GetValue())
	assert.Equal(t, "AKIA-ST-EXAMPLE", found.BedrockKeyConfig.AccessKey.GetValue())
	assert.Equal(t, "wJalr-ST-EXAMPLE", found.BedrockKeyConfig.SecretKey.GetValue())
	require.NotNil(t, found.BedrockKeyConfig.Region)
	assert.Equal(t, "us-east-1", found.BedrockKeyConfig.Region.GetValue())
}

// TestTableKey_BedrockMantleProjectID_RoundTrip verifies the bedrock_mantle_project_id column
// encrypts, persists, and reconstructs onto BedrockMantleKeyConfig.ProjectID.
func TestTableKey_BedrockMantleProjectID_RoundTrip(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "bedrock-mantle-proj-key",
		ProviderID: 1,
		Provider:   "bedrock_mantle",
		KeyID:      "bedrock-mantle-proj-uuid",
		Value:      *schemas.NewSecretVar("mantle-val"),
		BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIA-MANTLE-PROJ"),
			SecretKey: *schemas.NewSecretVar("wJalr-MANTLE-PROJ"),
			Region:    schemas.NewSecretVar("us-east-1"),
			ProjectID: schemas.NewSecretVar("proj_elvsngya7ixv4dkb26xe"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "proj_elvsngya7ixv4dkb26xe", raw["bedrock_mantle_project_id"])

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.BedrockMantleKeyConfig)
	require.NotNil(t, found.BedrockMantleKeyConfig.ProjectID)
	assert.Equal(t, "proj_elvsngya7ixv4dkb26xe", found.BedrockMantleKeyConfig.ProjectID.GetValue())
	assert.Equal(t, "us-east-1", found.BedrockMantleKeyConfig.Region.GetValue())
}

// TestTableKey_SageMakerKeyConfig_RoundTrip verifies every sagemaker_* column is written under
// its explicit name (GORM would otherwise derive sage_maker_*), secrets are encrypted at rest, and
// the config is rebuilt on read. Clearing the config must null the columns.
func TestTableKey_SageMakerKeyConfig_RoundTrip(t *testing.T) {
	db := setupTestDB(t)

	const runtimeHost = "vpce-0abc123-x1y2z3.runtime.sagemaker.us-east-1.vpce.amazonaws.com"
	key := &TableKey{
		Name:       "sagemaker-key",
		ProviderID: 1,
		Provider:   "sagemaker",
		KeyID:      "sagemaker-uuid",
		Value:      *schemas.NewSecretVar(""),
		SageMakerKeyConfig: &schemas.SageMakerKeyConfig{
			AccessKey:       *schemas.NewSecretVar("AKIA-SAGEMAKER"),
			SecretKey:       *schemas.NewSecretVar("wJalr-SAGEMAKER"),
			SessionToken:    schemas.NewSecretVar("session-SAGEMAKER"),
			Region:          schemas.NewSecretVar("us-east-1"),
			RoleARN:         schemas.NewSecretVar("arn:aws:iam::123456789012:role/bifrost"),
			ExternalID:      schemas.NewSecretVar("ext-123"),
			RoleSessionName: schemas.NewSecretVar("bifrost-session"),
			Endpoints:       &schemas.SageMakerEndpoints{Runtime: schemas.NewSecretVar(runtimeHost)},
		},
	}
	require.NoError(t, db.Create(key).Error)

	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	for col, plain := range map[string]string{
		"sagemaker_access_key":        "AKIA-SAGEMAKER",
		"sagemaker_secret_key":        "wJalr-SAGEMAKER",
		"sagemaker_session_token":     "session-SAGEMAKER",
		"sagemaker_role_arn":          "arn:aws:iam::123456789012:role/bifrost",
		"sagemaker_external_id":       "ext-123",
		"sagemaker_role_session_name": "bifrost-session",
	} {
		require.Contains(t, raw, col, "column %s must exist under its sagemaker_ name", col)
		require.NotNil(t, raw[col], col)
		assert.NotContains(t, raw[col], plain, "%s must be encrypted at rest", col)
	}
	assert.NotContains(t, raw["sagemaker_endpoints_json"], runtimeHost)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.SageMakerKeyConfig)
	cfg := found.SageMakerKeyConfig
	assert.Equal(t, "AKIA-SAGEMAKER", cfg.AccessKey.GetValue())
	assert.Equal(t, "wJalr-SAGEMAKER", cfg.SecretKey.GetValue())
	assert.Equal(t, "session-SAGEMAKER", cfg.SessionToken.GetValue())
	assert.Equal(t, "us-east-1", cfg.Region.GetValue())
	assert.Equal(t, "arn:aws:iam::123456789012:role/bifrost", cfg.RoleARN.GetValue())
	assert.Equal(t, "ext-123", cfg.ExternalID.GetValue())
	assert.Equal(t, "bifrost-session", cfg.RoleSessionName.GetValue())
	require.NotNil(t, cfg.Endpoints)
	assert.Equal(t, runtimeHost, cfg.Endpoints.Runtime.GetValue())

	found.SageMakerKeyConfig = nil
	require.NoError(t, db.Save(&found).Error)
	raw = rawRow(t, db, "config_keys", key.ID)
	for _, col := range []string{"sagemaker_access_key", "sagemaker_secret_key", "sagemaker_region", "sagemaker_endpoints_json"} {
		assert.Nil(t, raw[col], "%s must be cleared with the config", col)
	}
	var cleared TableKey
	require.NoError(t, db.First(&cleared, key.ID).Error)
	assert.Nil(t, cleared.SageMakerKeyConfig)
}

// TestTableKey_BedrockEndpoints_RoundTrip verifies the VPC endpoint hosts survive a save/find
// cycle on both Bedrock configs. The columns are the only persistence path: BedrockKeyConfig is
// a virtual field, so an endpoint without a column is silently dropped on write.
func TestTableKey_BedrockEndpoints_RoundTrip(t *testing.T) {
	db := setupTestDB(t)

	const runtimeHost = "vpce-0abc123-x1y2z3.bedrock-runtime.eu-west-2.vpce.amazonaws.com"
	const mantleHost = "vpce-0abc123-x1y2z3.bedrock-mantle.eu-west-2.vpce.amazonaws.com"

	key := &TableKey{
		Name:       "bedrock-vpce-key",
		ProviderID: 1,
		Provider:   "bedrock",
		KeyID:      "bedrock-vpce-uuid",
		Value:      *schemas.NewSecretVar(""),
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIA-VPCE"),
			SecretKey: *schemas.NewSecretVar("wJalr-VPCE"),
			Region:    schemas.NewSecretVar("eu-west-2"),
			Endpoints: &schemas.BedrockEndpoints{
				Runtime: schemas.NewSecretVar(runtimeHost),
			},
		},
		BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIA-VPCE-MANTLE"),
			SecretKey: *schemas.NewSecretVar("wJalr-VPCE-MANTLE"),
			Region:    schemas.NewSecretVar("eu-west-2"),
			Endpoints: &schemas.BedrockEndpoints{
				Mantle: schemas.NewSecretVar(mantleHost),
			},
		},
	}

	require.NoError(t, db.Create(key).Error)

	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotContains(t, raw["bedrock_endpoints_json"], runtimeHost)
	assert.NotContains(t, raw["bedrock_mantle_endpoints_json"], mantleHost)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)

	require.NotNil(t, found.BedrockKeyConfig)
	require.NotNil(t, found.BedrockKeyConfig.Endpoints)
	require.NotNil(t, found.BedrockKeyConfig.Endpoints.Runtime)
	assert.Equal(t, runtimeHost, found.BedrockKeyConfig.Endpoints.Runtime.GetValue())
	// Services the user left blank must stay unset so the public regional host is used.
	assert.Nil(t, found.BedrockKeyConfig.Endpoints.ControlPlane)
	assert.Nil(t, found.BedrockKeyConfig.Endpoints.S3)

	require.NotNil(t, found.BedrockMantleKeyConfig)
	require.NotNil(t, found.BedrockMantleKeyConfig.Endpoints)
	require.NotNil(t, found.BedrockMantleKeyConfig.Endpoints.Mantle)
	assert.Equal(t, mantleHost, found.BedrockMantleKeyConfig.Endpoints.Mantle.GetValue())
}

// TestTableKey_BedrockEndpointsCleared_RoundTrip verifies clearing the endpoints on an existing
// key wipes the column, so a key edited back to the public endpoints stops dialling the VPCE.
func TestTableKey_BedrockEndpointsCleared_RoundTrip(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "bedrock-vpce-cleared-key",
		ProviderID: 1,
		Provider:   "bedrock",
		KeyID:      "bedrock-vpce-cleared-uuid",
		Value:      *schemas.NewSecretVar(""),
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIA-VPCE"),
			SecretKey: *schemas.NewSecretVar("wJalr-VPCE"),
			Region:    schemas.NewSecretVar("eu-west-2"),
			Endpoints: &schemas.BedrockEndpoints{
				Runtime: schemas.NewSecretVar("vpce-0abc123-x1y2z3.bedrock-runtime.eu-west-2.vpce.amazonaws.com"),
			},
		},
	}
	require.NoError(t, db.Create(key).Error)

	key.BedrockKeyConfig.Endpoints = nil
	require.NoError(t, db.Save(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.BedrockKeyConfig)
	assert.Nil(t, found.BedrockKeyConfig.Endpoints)
	assert.Equal(t, "eu-west-2", found.BedrockKeyConfig.Region.GetValue())
}

// ============================================================================
// MCP — edge cases for connection string / headers combinations
// ============================================================================

func TestTableMCPClient_DirectConnStr_EmptyHeaders(t *testing.T) {
	db := setupTestDB(t)

	// Direct connection string (not env var), no headers
	connStr := schemas.NewSecretVar("https://mcp-direct.example.com/sse")
	client := &TableMCPClient{
		ClientID:         "mcp-direct-nohdr",
		Name:             "direct-no-headers",
		ConnectionType:   "sse",
		ConnectionString: connStr,
		// No headers — serializes to "{}" which should NOT be encrypted
	}

	require.NoError(t, db.Create(client).Error)

	raw := rawRow(t, db, "config_mcp_clients", client.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])

	var found TableMCPClient
	require.NoError(t, db.First(&found, client.ID).Error)
	assert.Equal(t, "https://mcp-direct.example.com/sse", found.ConnectionString.GetValue())
}

func TestTableMCPClient_HeadersOnly_NoConnStr(t *testing.T) {
	db := setupTestDB(t)

	client := &TableMCPClient{
		ClientID:       "mcp-hdr-only",
		Name:           "headers-only",
		ConnectionType: "sse",
		Headers: map[string]schemas.SecretVar{
			"X-Api-Key": *schemas.NewSecretVar("secret-api-key"),
		},
	}

	require.NoError(t, db.Create(client).Error)

	raw := rawRow(t, db, "config_mcp_clients", client.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])

	var found TableMCPClient
	require.NoError(t, db.First(&found, client.ID).Error)
	require.Contains(t, found.Headers, "X-Api-Key")
	assert.Equal(t, "secret-api-key", found.Headers["X-Api-Key"].Val)
}

// ============================================================================
// Round-trip update tests for remaining tables
// ============================================================================

func TestTableVirtualKey_UpdatePreservesDecryption(t *testing.T) {
	db := setupTestDB(t)

	vk := &TableVirtualKey{
		ID:       "vk-update",
		Name:     "update-vk",
		Value:    *schemas.NewSecretVar("original-vk-value"),
		IsActive: bifrost.Ptr(true),
	}
	require.NoError(t, db.Create(vk).Error)

	var found TableVirtualKey
	require.NoError(t, db.First(&found, "id = ?", "vk-update").Error)
	assert.Equal(t, "original-vk-value", found.Value.GetValue())

	found.Value = *schemas.NewSecretVar("updated-vk-value")
	require.NoError(t, db.Save(&found).Error)

	var found2 TableVirtualKey
	require.NoError(t, db.First(&found2, "id = ?", "vk-update").Error)
	assert.Equal(t, "updated-vk-value", found2.Value.GetValue())

	raw := rawRow(t, db, "governance_virtual_keys", "vk-update")
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.Equal(t, encrypt.HashSHA256("updated-vk-value"), raw["value_hash"])
}

func TestTableOauthConfig_UpdatePreservesDecryption(t *testing.T) {
	db := setupTestDB(t)

	config := &TableOauthConfig{
		ID:           "oauth-cfg-update",
		ClientSecret: schemas.NewSecretVar("original-secret"),
		RedirectURI:  "https://example.com/callback",
	}
	require.NoError(t, db.Create(config).Error)

	var found TableOauthConfig
	require.NoError(t, db.First(&found, "id = ?", "oauth-cfg-update").Error)
	assert.Equal(t, "original-secret", found.ClientSecret.GetValue())

	found.ClientSecret = schemas.NewSecretVar("rotated-secret")
	require.NoError(t, db.Save(&found).Error)

	var found2 TableOauthConfig
	require.NoError(t, db.First(&found2, "id = ?", "oauth-cfg-update").Error)
	assert.Equal(t, "rotated-secret", found2.ClientSecret.GetValue())
}

func TestTableOauthToken_UpdatePreservesDecryption(t *testing.T) {
	db := setupTestDB(t)

	token := &TableOauthToken{
		ID:           "oauth-tok-update",
		AccessToken:  "original-access",
		RefreshToken: "original-refresh",
		TokenType:    "Bearer",
		ExpiresAt:    bifrost.Ptr(time.Now().Add(time.Hour)),
	}
	require.NoError(t, db.Create(token).Error)

	var found TableOauthToken
	require.NoError(t, db.First(&found, "id = ?", "oauth-tok-update").Error)

	found.AccessToken = "refreshed-access"
	require.NoError(t, db.Save(&found).Error)

	var found2 TableOauthToken
	require.NoError(t, db.First(&found2, "id = ?", "oauth-tok-update").Error)
	assert.Equal(t, "refreshed-access", found2.AccessToken)
	assert.Equal(t, "original-refresh", found2.RefreshToken)
}

func TestTableProvider_UpdatePreservesDecryption(t *testing.T) {
	db := setupTestDB(t)

	provider := &TableProvider{
		Name:        "update-provider",
		ProxyConfig: &schemas.ProxyConfig{URL: schemas.NewSecretVar("https://proxy-v1.example.com")},
	}
	require.NoError(t, db.Create(provider).Error)

	var found TableProvider
	require.NoError(t, db.First(&found, provider.ID).Error)
	require.NotNil(t, found.ProxyConfig)
	assert.Equal(t, "https://proxy-v1.example.com", secretVarPtrValue(found.ProxyConfig.URL))

	found.ProxyConfig = &schemas.ProxyConfig{URL: schemas.NewSecretVar("https://proxy-v2.example.com")}
	require.NoError(t, db.Save(&found).Error)

	var found2 TableProvider
	require.NoError(t, db.First(&found2, provider.ID).Error)
	require.NotNil(t, found2.ProxyConfig)
	assert.Equal(t, "https://proxy-v2.example.com", secretVarPtrValue(found2.ProxyConfig.URL))
}

func TestTablePlugin_UpdatePreservesDecryption(t *testing.T) {
	db := setupTestDB(t)

	plugin := &TablePlugin{
		Name:    "update-plugin",
		Enabled: true,
		Config:  map[string]any{"key": "original-secret"},
	}
	require.NoError(t, db.Create(plugin).Error)

	var found TablePlugin
	require.NoError(t, db.First(&found, plugin.ID).Error)
	configMap := found.Config.(map[string]any)
	assert.Equal(t, "original-secret", configMap["key"])

	found.Config = map[string]any{"key": "updated-secret"}
	require.NoError(t, db.Save(&found).Error)

	var found2 TablePlugin
	require.NoError(t, db.First(&found2, plugin.ID).Error)
	configMap2 := found2.Config.(map[string]any)
	assert.Equal(t, "updated-secret", configMap2["key"])
}

func TestTableVectorStoreConfig_UpdatePreservesDecryption(t *testing.T) {
	db := setupTestDB(t)

	configV1 := `{"host":"redis-v1.example.com","password":"secret-v1"}`
	vs := &TableVectorStoreConfig{
		Enabled: true,
		Type:    "redis",
		Config:  &configV1,
	}
	require.NoError(t, db.Create(vs).Error)

	var found TableVectorStoreConfig
	require.NoError(t, db.First(&found, vs.ID).Error)
	assert.Contains(t, *found.Config, "secret-v1")

	configV2 := `{"host":"redis-v2.example.com","password":"secret-v2"}`
	found.Config = &configV2
	require.NoError(t, db.Save(&found).Error)

	var found2 TableVectorStoreConfig
	require.NoError(t, db.First(&found2, vs.ID).Error)
	assert.Contains(t, *found2.Config, "secret-v2")
}

func TestTableMCPClient_UpdatePreservesDecryption(t *testing.T) {
	db := setupTestDB(t)

	connStr := schemas.NewSecretVar("https://mcp-v1.example.com/sse")
	client := &TableMCPClient{
		ClientID:         "mcp-update",
		Name:             "update-mcp",
		ConnectionType:   "sse",
		ConnectionString: connStr,
		Headers: map[string]schemas.SecretVar{
			"Authorization": *schemas.NewSecretVar("Bearer token-v1"),
		},
	}
	require.NoError(t, db.Create(client).Error)

	var found TableMCPClient
	require.NoError(t, db.First(&found, client.ID).Error)
	assert.Equal(t, "https://mcp-v1.example.com/sse", found.ConnectionString.GetValue())

	found.ConnectionString = schemas.NewSecretVar("https://mcp-v2.example.com/sse")
	found.Headers = map[string]schemas.SecretVar{
		"Authorization": *schemas.NewSecretVar("Bearer token-v2"),
	}
	require.NoError(t, db.Save(&found).Error)

	var found2 TableMCPClient
	require.NoError(t, db.First(&found2, client.ID).Error)
	assert.Equal(t, "https://mcp-v2.example.com/sse", found2.ConnectionString.GetValue())
	assert.Equal(t, "Bearer token-v2", found2.Headers["Authorization"].Val)
}

// ============================================================================
// Multi-row Find — verify all rows get decrypted
// ============================================================================

func TestTableKey_FindMultipleDecryptsAll(t *testing.T) {
	db := setupTestDB(t)

	for i, val := range []string{"key-alpha", "key-beta", "key-gamma"} {
		key := &TableKey{
			Name:       val,
			ProviderID: 1,
			Provider:   "openai",
			KeyID:      val + "-uuid",
			Value:      *schemas.NewSecretVar("secret-" + val),
			Models:     []string{"gpt-4"},
		}
		_ = i
		require.NoError(t, db.Create(key).Error)
	}

	var keys []TableKey
	require.NoError(t, db.Find(&keys).Error)
	assert.Len(t, keys, 3)

	for _, k := range keys {
		assert.Contains(t, k.Value.GetValue(), "secret-")
		assert.NotContains(t, k.Value.GetValue(), "=") // base64 ciphertext artefact
	}
}

func TestSessionsTable_FindMultipleDecryptsAll(t *testing.T) {
	db := setupTestDB(t)

	for _, tok := range []string{"token-1", "token-2", "token-3"} {
		session := &SessionsTable{
			Token:     tok,
			ExpiresAt: time.Now().Add(time.Hour),
		}
		require.NoError(t, db.Create(session).Error)
	}

	var sessions []SessionsTable
	require.NoError(t, db.Find(&sessions).Error)
	assert.Len(t, sessions, 3)

	tokens := map[string]bool{}
	for _, s := range sessions {
		tokens[s.Token] = true
	}
	assert.True(t, tokens["token-1"])
	assert.True(t, tokens["token-2"])
	assert.True(t, tokens["token-3"])
}

func TestTableOauthToken_FindMultipleDecryptsAll(t *testing.T) {
	db := setupTestDB(t)

	for _, id := range []string{"multi-tok-1", "multi-tok-2"} {
		token := &TableOauthToken{
			ID:           id,
			AccessToken:  "access-" + id,
			RefreshToken: "refresh-" + id,
			TokenType:    "Bearer",
			ExpiresAt:    bifrost.Ptr(time.Now().Add(time.Hour)),
		}
		require.NoError(t, db.Create(token).Error)
	}

	var tokens []TableOauthToken
	require.NoError(t, db.Find(&tokens).Error)
	assert.Len(t, tokens, 2)

	for _, tok := range tokens {
		assert.Contains(t, tok.AccessToken, "access-multi-tok-")
		assert.Contains(t, tok.RefreshToken, "refresh-multi-tok-")
	}
}

// ============================================================================
// Key with all provider configs simultaneously (complex round-trip)
// ============================================================================

func TestTableKey_AllProviderConfigs_EncryptDecrypt(t *testing.T) {
	db := setupTestDB(t)

	sessionToken := schemas.NewSecretVar("aws-session-token")
	key := &TableKey{
		Name:       "multi-provider-key",
		ProviderID: 1,
		Provider:   "custom",
		KeyID:      "multi-uuid",
		Value:      *schemas.NewSecretVar("multi-api-key"),
		Aliases:    schemas.KeyAliases{"claude-3": {ModelID: "profile-claude"}},
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint:     *schemas.NewSecretVar("https://azure.endpoint.com"),
			ClientID:     schemas.NewSecretVar("multi-azure-cid"),
			ClientSecret: schemas.NewSecretVar("azure-cs"),
			TenantID:     schemas.NewSecretVar("multi-azure-tid"),
		},
		VertexKeyConfig: &schemas.VertexKeyConfig{
			AuthCredentials: *schemas.NewSecretVar(`{"type":"sa"}`),
			ProjectID:       *schemas.NewSecretVar("proj-123"),
			ProjectNumber:   *schemas.NewSecretVar("987654321"),
			Region:          *schemas.NewSecretVar("us-central1"),
		},
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey:    *schemas.NewSecretVar("AKIA-MULTI"),
			SecretKey:    *schemas.NewSecretVar("wJalr-MULTI"),
			SessionToken: sessionToken,
			Region:       schemas.NewSecretVar("eu-west-1"),
			ARN:          schemas.NewSecretVar("arn:aws:bedrock:eu-west-1:123:role"),
		},
		BedrockMantleKeyConfig: &schemas.BedrockMantleKeyConfig{
			AccessKey: *schemas.NewSecretVar("AKIA-MANTLE"),
			SecretKey: *schemas.NewSecretVar("wJalr-MANTLE"),
			Region:    schemas.NewSecretVar("us-east-1"),
			ProjectID: schemas.NewSecretVar("proj_mantle456"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	// Verify raw DB has encrypted values for all new fields
	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "encrypted", raw["encryption_status"])
	assert.NotEqual(t, "multi-azure-cid", raw["azure_client_id"])
	assert.NotEqual(t, "multi-azure-tid", raw["azure_tenant_id"])
	assert.NotEqual(t, "proj-123", raw["vertex_project_id"])
	assert.NotEqual(t, "987654321", raw["vertex_project_number"])
	assert.NotEqual(t, "us-central1", raw["vertex_region"])
	assert.NotEqual(t, "eu-west-1", raw["bedrock_region"])
	assert.NotEqual(t, "arn:aws:bedrock:eu-west-1:123:role", raw["bedrock_arn"])
	assert.NotEqual(t, "proj_mantle456", raw["bedrock_mantle_project_id"])
	rawAliasesVal2 := raw["aliases_json"]
	require.NotNil(t, rawAliasesVal2, "aliases_json should be present in raw row")
	var rawAliasesStr2 string
	switch v := rawAliasesVal2.(type) {
	case string:
		rawAliasesStr2 = v
	case []byte:
		rawAliasesStr2 = string(v)
	}
	require.NotEmpty(t, rawAliasesStr2, "aliases_json should not be empty")
	assert.NotContains(t, rawAliasesStr2, "profile-claude")

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)

	assert.Equal(t, "multi-api-key", found.Value.GetValue())

	require.NotNil(t, found.AzureKeyConfig)
	assert.Equal(t, "https://azure.endpoint.com", found.AzureKeyConfig.Endpoint.GetValue())
	require.NotNil(t, found.AzureKeyConfig.ClientID)
	assert.Equal(t, "multi-azure-cid", found.AzureKeyConfig.ClientID.GetValue())
	assert.Equal(t, "azure-cs", found.AzureKeyConfig.ClientSecret.GetValue())
	require.NotNil(t, found.AzureKeyConfig.TenantID)
	assert.Equal(t, "multi-azure-tid", found.AzureKeyConfig.TenantID.GetValue())

	require.NotNil(t, found.VertexKeyConfig)
	assert.Equal(t, `{"type":"sa"}`, found.VertexKeyConfig.AuthCredentials.GetValue())
	assert.Equal(t, "proj-123", found.VertexKeyConfig.ProjectID.GetValue())
	assert.Equal(t, "987654321", found.VertexKeyConfig.ProjectNumber.GetValue())
	assert.Equal(t, "us-central1", found.VertexKeyConfig.Region.GetValue())

	require.NotNil(t, found.BedrockKeyConfig)
	assert.Equal(t, "AKIA-MULTI", found.BedrockKeyConfig.AccessKey.GetValue())
	assert.Equal(t, "wJalr-MULTI", found.BedrockKeyConfig.SecretKey.GetValue())
	require.NotNil(t, found.BedrockKeyConfig.SessionToken)
	assert.Equal(t, "aws-session-token", found.BedrockKeyConfig.SessionToken.GetValue())
	require.NotNil(t, found.BedrockKeyConfig.Region)
	assert.Equal(t, "eu-west-1", found.BedrockKeyConfig.Region.GetValue())
	require.NotNil(t, found.BedrockKeyConfig.ARN)
	assert.Equal(t, "arn:aws:bedrock:eu-west-1:123:role", found.BedrockKeyConfig.ARN.GetValue())

	require.NotNil(t, found.BedrockMantleKeyConfig)
	assert.Equal(t, "AKIA-MANTLE", found.BedrockMantleKeyConfig.AccessKey.GetValue())
	assert.Equal(t, "wJalr-MANTLE", found.BedrockMantleKeyConfig.SecretKey.GetValue())
	require.NotNil(t, found.BedrockMantleKeyConfig.ProjectID)
	assert.Equal(t, "proj_mantle456", found.BedrockMantleKeyConfig.ProjectID.GetValue())

	assert.Equal(t, "profile-claude", found.Aliases["claude-3"].ModelID)
}

// ============================================================================
// Encryption disabled — verify hooks are no-ops and data stays plaintext
// ============================================================================

// disableEncryption temporarily disables encryption for the duration of a test
// by reinitializing with an empty key. It registers a cleanup to restore the key.
func disableEncryption(t *testing.T) {
	t.Helper()
	encrypt.Init("", bifrost.NewDefaultLogger(schemas.LogLevelInfo))
	t.Cleanup(func() {
		encrypt.Init(testEncryptionKey, bifrost.NewDefaultLogger(schemas.LogLevelInfo))
	})
}

func TestTableKey_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	endpoint := schemas.NewSecretVar("https://azure.example.com")
	key := &TableKey{
		Name:       "disabled-key",
		ProviderID: 1,
		Provider:   "azure",
		KeyID:      "dis-1",
		Value:      *schemas.NewSecretVar("sk-plaintext-stays"),
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint: *endpoint,
		},
	}

	require.NoError(t, db.Create(key).Error)

	// Raw DB should have plaintext values
	raw := rawRow(t, db, "config_keys", key.ID)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Equal(t, "sk-plaintext-stays", raw["value"])
	assert.Equal(t, "https://azure.example.com", raw["azure_endpoint"])

	// GORM read should return same plaintext (no decrypt attempt)
	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	assert.Equal(t, "sk-plaintext-stays", found.Value.GetValue())
	require.NotNil(t, found.AzureKeyConfig)
	assert.Equal(t, "https://azure.example.com", found.AzureKeyConfig.Endpoint.GetValue())
}

func TestTableMCPClient_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	client := &TableMCPClient{
		ClientID:         "mcp-dis-1",
		Name:             "disabled-mcp",
		ConnectionType:   "sse",
		ConnectionString: schemas.NewSecretVar("https://mcp.example.com"),
		Headers: map[string]schemas.SecretVar{
			"Authorization": *schemas.NewSecretVar("Bearer secret-token"),
		},
	}

	require.NoError(t, db.Create(client).Error)

	// Raw DB should have plaintext
	raw := rawRow(t, db, "config_mcp_clients", client.ID)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Equal(t, "https://mcp.example.com", raw["connection_string"])
	assert.Contains(t, raw["headers_json"], "Bearer secret-token")

	// GORM read should return same plaintext
	var found TableMCPClient
	require.NoError(t, db.First(&found, client.ID).Error)
	assert.Equal(t, "https://mcp.example.com", found.ConnectionString.GetValue())
	assert.Equal(t, "Bearer secret-token", found.Headers["Authorization"].Val)
}

func TestTableVirtualKey_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	vk := &TableVirtualKey{
		ID:       "vk-dis-1",
		Name:     "disabled-vk",
		Value:    *schemas.NewSecretVar("vk-plaintext-value"),
		IsActive: bifrost.Ptr(true),
	}

	require.NoError(t, db.Create(vk).Error)

	// Raw DB should have plaintext value — hash should still be computed
	var raw map[string]any
	db.Table("governance_virtual_keys").Where("id = ?", "vk-dis-1").Take(&raw)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Equal(t, "vk-plaintext-value", raw["value"])
	assert.NotEmpty(t, raw["value_hash"], "hash should still be computed even without encryption")

	// GORM read should return same plaintext
	var found TableVirtualKey
	require.NoError(t, db.Where("id = ?", "vk-dis-1").First(&found).Error)
	assert.Equal(t, "vk-plaintext-value", found.Value.GetValue())
}

func TestSessionsTable_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	session := &SessionsTable{
		Token:     "session-plaintext-token",
		ExpiresAt: time.Now().Add(time.Hour),
	}

	require.NoError(t, db.Create(session).Error)

	// Raw DB should have plaintext token — hash should still be computed
	raw := rawRow(t, db, "sessions", session.ID)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Equal(t, "session-plaintext-token", raw["token"])
	assert.NotEmpty(t, raw["token_hash"], "hash should still be computed even without encryption")

	// GORM read should return same plaintext
	var found SessionsTable
	require.NoError(t, db.First(&found, session.ID).Error)
	assert.Equal(t, "session-plaintext-token", found.Token)
}

func TestTableOauthConfig_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	cfg := &TableOauthConfig{
		ID:           "cfg-dis-1",
		ClientSecret: schemas.NewSecretVar("client-secret-plain"),
		RedirectURI:  "https://example.com/cb",
		Status:       "pending",
	}

	require.NoError(t, db.Create(cfg).Error)

	// Raw DB should have plaintext
	var raw map[string]any
	db.Table("oauth_configs").Where("id = ?", "cfg-dis-1").Take(&raw)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Equal(t, "client-secret-plain", raw["client_secret"])

	// GORM read should return same plaintext
	var found TableOauthConfig
	require.NoError(t, db.Where("id = ?", "cfg-dis-1").First(&found).Error)
	assert.Equal(t, "client-secret-plain", found.ClientSecret.GetValue())
}

func TestTableMCPOauthFlow_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	flow := &TableMCPOauthFlow{
		ID:            "flow-dis-1",
		MCPClientID:   "mcp-1",
		OauthConfigID: "oauth-cfg-1",
		State:         "csrf-state",
		CodeVerifier:  "verifier-plain",
		FlowMode:      "admin",
		Status:        "pending",
		ExpiresAt:     time.Now().Add(time.Hour),
	}

	require.NoError(t, db.Create(flow).Error)

	// Raw DB should have plaintext
	var raw map[string]any
	db.Table("mcp_oauth_flows").Where("id = ?", "flow-dis-1").Take(&raw)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Equal(t, "verifier-plain", raw["code_verifier"])

	// GORM read should return same plaintext
	var found TableMCPOauthFlow
	require.NoError(t, db.Where("id = ?", "flow-dis-1").First(&found).Error)
	assert.Equal(t, "verifier-plain", found.CodeVerifier)
}

func TestTableOauthToken_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	token := &TableOauthToken{
		ID:           "tok-dis-1",
		AccessToken:  "access-plain",
		RefreshToken: "refresh-plain",
		TokenType:    "Bearer",
		ExpiresAt:    bifrost.Ptr(time.Now().Add(time.Hour)),
	}

	require.NoError(t, db.Create(token).Error)

	// Raw DB should have plaintext
	var raw map[string]any
	db.Table("oauth_tokens").Where("id = ?", "tok-dis-1").Take(&raw)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Equal(t, "access-plain", raw["access_token"])
	assert.Equal(t, "refresh-plain", raw["refresh_token"])

	// GORM read should return same plaintext
	var found TableOauthToken
	require.NoError(t, db.Where("id = ?", "tok-dis-1").First(&found).Error)
	assert.Equal(t, "access-plain", found.AccessToken)
	assert.Equal(t, "refresh-plain", found.RefreshToken)
}

func TestTableProvider_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	provider := &TableProvider{
		Name: "disabled-provider",
		ProxyConfig: &schemas.ProxyConfig{
			URL:      schemas.NewSecretVar("https://proxy.example.com"),
			Password: schemas.NewSecretVar("proxy-secret"),
		},
	}

	require.NoError(t, db.Create(provider).Error)

	// Raw DB should have plaintext proxy config
	raw := rawRow(t, db, "config_providers", provider.ID)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Contains(t, raw["proxy_config_json"], "proxy-secret")

	// GORM read should return same plaintext
	var found TableProvider
	require.NoError(t, db.First(&found, provider.ID).Error)
	require.NotNil(t, found.ProxyConfig)
	assert.Equal(t, "proxy-secret", secretVarPtrValue(found.ProxyConfig.Password))
}

func TestTablePlugin_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	plugin := &TablePlugin{
		Name:    "disabled-plugin",
		Enabled: true,
		Config:  map[string]any{"api_key": "plugin-secret"},
	}

	require.NoError(t, db.Create(plugin).Error)

	// Raw DB should have plaintext config
	raw := rawRow(t, db, "config_plugins", plugin.ID)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Contains(t, raw["config_json"], "plugin-secret")

	// GORM read should return same plaintext
	var found TablePlugin
	require.NoError(t, db.First(&found, plugin.ID).Error)
	assert.Contains(t, found.ConfigJSON, "plugin-secret")
}

func TestTableVectorStoreConfig_EncryptionDisabled_StoresPlaintext(t *testing.T) {
	disableEncryption(t)
	db := setupTestDB(t)

	config := `{"host":"redis.example.com","password":"redis-secret"}`
	vs := &TableVectorStoreConfig{
		Enabled: true,
		Type:    "redis",
		Config:  &config,
	}

	require.NoError(t, db.Create(vs).Error)

	// Raw DB should have plaintext config
	raw := rawRow(t, db, "config_vector_store", vs.ID)
	assert.Equal(t, "plain_text", raw["encryption_status"])
	assert.Contains(t, raw["config"], "redis-secret")

	// GORM read should return same plaintext
	var found TableVectorStoreConfig
	require.NoError(t, db.First(&found, vs.ID).Error)
	require.NotNil(t, found.Config)
	assert.Contains(t, *found.Config, "redis-secret")
}

// ============================================================================
// Multi-backend helpers — run the same tests on SQLite and Postgres
// ============================================================================

// pgTestSchema is this package's dedicated Postgres schema. Test packages
// (configstore, configstore/tables, logstore) run in parallel against the same
// database, so each one works in its own schema to avoid clobbering the
// others' tables and rows.
const pgTestSchema = "configstore_tables_test"

// postgresDSN matches the postgres service in tests/docker-compose.yml and
// framework/docker-compose.yml.
const postgresDSN = "host=localhost user=bifrost password=bifrost_password dbname=bifrost port=5432 sslmode=disable search_path=" + pgTestSchema

// namedDB pairs a backend name with its GORM connection for use in subtests.
type namedDB struct {
	name string
	db   *gorm.DB
}

// createTestProvider inserts a minimal TableProvider and returns its auto-generated ID.
// Postgres enforces the config_keys.provider_id FK; SQLite does not. Using this helper
// ensures both backends stay consistent.
func createTestProvider(t *testing.T, db *gorm.DB, name string) uint {
	t.Helper()
	provider := &TableProvider{Name: name}
	require.NoError(t, db.Create(provider).Error)
	return provider.ID
}

// trySetupPostgresDB attempts to connect to Postgres and auto-migrate all tables.
// Returns nil (without skipping the test) if Postgres is unavailable, so callers
// can decide whether to skip or simply omit the Postgres subtest.
func trySetupPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open(postgresDSN), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil
	}

	// Verify the connection is actually live before proceeding.
	sqlDB, err := db.DB()
	if err != nil {
		return nil
	}
	if err := sqlDB.Ping(); err != nil {
		return nil
	}

	// All objects live in this package's dedicated schema (via search_path in
	// the DSN), isolated from other test packages sharing the same database.
	if err := db.Exec("CREATE SCHEMA IF NOT EXISTS " + pgTestSchema).Error; err != nil {
		return nil
	}

	// Order matters on Postgres: referenced tables must be created before
	// tables that FK-reference them (SQLite defers FK checks; Postgres does not).
	// TableProvider must precede TableKey (config_keys.provider_id → config_providers).
	// TableOauthConfig must precede TableMCPClient (config_mcp_clients.oauth_config_id → oauth_configs).
	err = db.AutoMigrate(
		&TableProvider{},
		&TableOauthConfig{},
		&TableOauthToken{},
		&TableKey{},
		&TableMCPClient{},
		&TablePlugin{},
		&TableVirtualKey{},
		&SessionsTable{},
		&TableVectorStoreConfig{},
	)
	if err != nil {
		return nil
	}

	// Clean up all rows after the test so each test starts with an empty DB.
	t.Cleanup(func() {
		db.Exec("DELETE FROM config_keys")
		db.Exec("DELETE FROM config_providers")
		db.Exec("DELETE FROM config_mcp_clients")
		db.Exec("DELETE FROM config_plugins")
		db.Exec("DELETE FROM governance_virtual_keys")
		db.Exec("DELETE FROM sessions")
		db.Exec("DELETE FROM oauth_configs")
		db.Exec("DELETE FROM oauth_tokens")
		db.Exec("DELETE FROM config_vector_store")
	})

	return db
}

// setupTestPostgresDB connects to Postgres and skips the test if unavailable.
func setupTestPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := trySetupPostgresDB(t)
	if db == nil {
		t.Skip("Postgres unavailable — skipping Postgres-specific test (start tests/docker-compose.yml to run it)")
	}
	return db
}

// forEachDB returns a SQLite backend always, and a Postgres backend when available.
// Tests use t.Run(ndb.name, ...) to get per-backend subtest names and failure isolation.
func forEachDB(t *testing.T) []namedDB {
	t.Helper()
	dbs := []namedDB{{"sqlite", setupTestDB(t)}}
	if pgDB := trySetupPostgresDB(t); pgDB != nil {
		dbs = append(dbs, namedDB{"postgres", pgDB})
	}
	return dbs
}

// ============================================================================
// Encrypted column width regression tests (SQLite + Postgres via forEachDB)
//
// These tests guard against the SQLSTATE 22001 overflow that occurred when
// AES-256-GCM encrypted values were stored in varchar columns that were too
// narrow to hold the base64-encoded ciphertext. All three columns are now
// text type which has no length limit.
// ============================================================================

func TestEncryptedColumns_VertexRegion_FitsAfterWidening(t *testing.T) {
	// "northamerica-northeast1" is 23 chars — encrypts to ~68 chars.
	// Longer regions would have overflowed the old varchar(100).
	for _, ndb := range forEachDB(t) {
		ndb := ndb
		t.Run(ndb.name, func(t *testing.T) {
			providerID := createTestProvider(t, ndb.db, "vertex-region-provider-"+ndb.name)
			key := &TableKey{
				Name:       "vertex-region-width-" + ndb.name,
				ProviderID: providerID,
				Provider:   "vertex",
				KeyID:      "vx-region-width-" + ndb.name,
				Value:      *schemas.NewSecretVar("vertex-api-key"),
				VertexKeyConfig: &schemas.VertexKeyConfig{
					ProjectID: *schemas.NewSecretVar("my-project"),
					Region:    *schemas.NewSecretVar("northamerica-northeast1"),
				},
			}

			require.NoError(t, ndb.db.Create(key).Error,
				"expected no overflow error — vertex_region should be text")

			var found TableKey
			require.NoError(t, ndb.db.First(&found, key.ID).Error)
			require.NotNil(t, found.VertexKeyConfig)
			assert.Equal(t, "northamerica-northeast1", found.VertexKeyConfig.Region.GetValue())
		})
	}
}

func TestEncryptedColumns_BedrockRegion_FitsAfterWidening(t *testing.T) {
	// "ap-southeast-2" is 14 chars — encrypts to ~58 chars.
	// Previously borderline against varchar(100).
	region := schemas.NewSecretVar("ap-southeast-2")

	for _, ndb := range forEachDB(t) {
		ndb := ndb
		t.Run(ndb.name, func(t *testing.T) {
			providerID := createTestProvider(t, ndb.db, "bedrock-region-provider-"+ndb.name)
			key := &TableKey{
				Name:       "bedrock-region-width-" + ndb.name,
				ProviderID: providerID,
				Provider:   "bedrock",
				KeyID:      "bk-region-width-" + ndb.name,
				Value:      *schemas.NewSecretVar("bedrock-val"),
				BedrockKeyConfig: &schemas.BedrockKeyConfig{
					AccessKey: *schemas.NewSecretVar("AKIAIOSFODNN7EXAMPLE"),
					SecretKey: *schemas.NewSecretVar("wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"),
					Region:    region,
				},
			}

			require.NoError(t, ndb.db.Create(key).Error,
				"expected no overflow error — bedrock_region should be text")

			var found TableKey
			require.NoError(t, ndb.db.First(&found, key.ID).Error)
			require.NotNil(t, found.BedrockKeyConfig)
			require.NotNil(t, found.BedrockKeyConfig.Region)
			assert.Equal(t, "ap-southeast-2", found.BedrockKeyConfig.Region.GetValue())
		})
	}
}

// ============================================================================
// Postgres-only: verify actual column types via information_schema
// ============================================================================

func TestPostgres_EncryptedColumns_AreText(t *testing.T) {
	db := setupTestPostgresDB(t) // skips if Postgres is unavailable

	type colInfo struct {
		DataType string `gorm:"column:data_type"`
	}

	columns := []string{"vertex_region", "bedrock_region"}
	for _, col := range columns {
		col := col
		t.Run(col, func(t *testing.T) {
			var info colInfo
			err := db.Raw(`
				SELECT data_type
				FROM information_schema.columns
				WHERE table_name = 'config_keys' AND column_name = ?`, col).
				Scan(&info).Error
			require.NoError(t, err)
			assert.Equal(t, "text", info.DataType,
				"column %s should be text", col)
		})
	}
}

// ============================================================================
// Env-var-reference persistence regression tests
//
// These tests guard against a class of bugs where BeforeSave used GetValue() != ""
// to decide whether to persist a config field. When a field was set via env var
// reference (e.g. "env.AZURE_ENDPOINT") and the env var was not set on the server,
// GetValue() would return "" and the field — including the env reference — would be
// dropped from the DB. On the next reload the entire provider-specific config block
// could vanish.
//
// IsSet() (which checks both Val and SecretVar) is the correct check, and AfterFind
// reconstruction must consider all fields in the config, not just one.
// ============================================================================

// TestTableKey_VertexUnresolvedSecretVar_RoundTrip verifies that a Vertex key configured
// with an env var reference for ProjectID survives the BeforeSave/AfterFind round-trip
// even when the env var is NOT set on the server (so the resolved Val is empty).
func TestTableKey_VertexUnresolvedSecretVar_RoundTrip(t *testing.T) {
	// Make sure the env var is NOT set so the resolved Val is empty.
	require.NoError(t, os.Unsetenv("FAKE_VERTEX_PROJECT_ID_FOR_TEST"))

	db := setupTestDB(t)

	key := &TableKey{
		Name:       "vertex-unresolved-env",
		ProviderID: 1,
		Provider:   "vertex",
		KeyID:      "vertex-env-uuid-1",
		Value:      *schemas.NewSecretVar(""),
		VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar("env.FAKE_VERTEX_PROJECT_ID_FOR_TEST"),
			Region:    *schemas.NewSecretVar("us-central1"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	// Read back through GORM (triggers AfterFind reconstruction).
	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)

	// VertexKeyConfig must NOT be wiped — this was the original bug.
	require.NotNil(t, found.VertexKeyConfig, "VertexKeyConfig was wiped on reload")
	assert.Equal(t, "env.FAKE_VERTEX_PROJECT_ID_FOR_TEST", found.VertexKeyConfig.ProjectID.GetRawRef(),
		"env var reference for ProjectID lost on round-trip")
	assert.True(t, found.VertexKeyConfig.ProjectID.IsFromSecret(),
		"FromEnv flag for ProjectID lost on round-trip")
	assert.Equal(t, "us-central1", found.VertexKeyConfig.Region.GetValue(),
		"Plain Region value should survive round-trip unchanged")
}

// TestTableKey_AzureUnresolvedSecretVar_RoundTrip verifies the same property for Azure.
// This also exercises the broadened AfterFind reconstruction condition: when only the
// endpoint is set (and unresolved), the entire AzureKeyConfig must still be reconstructed.
func TestTableKey_AzureUnresolvedSecretVar_RoundTrip(t *testing.T) {
	require.NoError(t, os.Unsetenv("FAKE_AZURE_ENDPOINT_FOR_TEST"))

	db := setupTestDB(t)

	key := &TableKey{
		Name:       "azure-unresolved-env",
		ProviderID: 1,
		Provider:   "azure",
		KeyID:      "azure-env-uuid-1",
		Value:      *schemas.NewSecretVar(""),
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint: *schemas.NewSecretVar("env.FAKE_AZURE_ENDPOINT_FOR_TEST"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)

	require.NotNil(t, found.AzureKeyConfig, "AzureKeyConfig was wiped on reload")
	assert.Equal(t, "env.FAKE_AZURE_ENDPOINT_FOR_TEST", found.AzureKeyConfig.Endpoint.GetRawRef(),
		"env var reference for Endpoint lost on round-trip")
	assert.True(t, found.AzureKeyConfig.Endpoint.IsFromSecret(),
		"FromEnv flag for Endpoint lost on round-trip")
}

// TestTableKey_BedrockUnresolvedSecretVar_RoundTrip verifies the same property for
// Bedrock explicit credentials.
func TestTableKey_BedrockUnresolvedSecretVar_RoundTrip(t *testing.T) {
	require.NoError(t, os.Unsetenv("FAKE_AWS_ACCESS_KEY_FOR_TEST"))
	require.NoError(t, os.Unsetenv("FAKE_AWS_SECRET_KEY_FOR_TEST"))

	db := setupTestDB(t)

	key := &TableKey{
		Name:       "bedrock-unresolved-env",
		ProviderID: 1,
		Provider:   "bedrock",
		KeyID:      "bedrock-env-uuid-1",
		Value:      *schemas.NewSecretVar(""),
		BedrockKeyConfig: &schemas.BedrockKeyConfig{
			AccessKey: *schemas.NewSecretVar("env.FAKE_AWS_ACCESS_KEY_FOR_TEST"),
			SecretKey: *schemas.NewSecretVar("env.FAKE_AWS_SECRET_KEY_FOR_TEST"),
			Region:    schemas.NewSecretVar("us-west-2"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)

	require.NotNil(t, found.BedrockKeyConfig, "BedrockKeyConfig was wiped on reload")
	assert.Equal(t, "env.FAKE_AWS_ACCESS_KEY_FOR_TEST", found.BedrockKeyConfig.AccessKey.GetRawRef(),
		"env var reference for AccessKey lost on round-trip")
	assert.Equal(t, "env.FAKE_AWS_SECRET_KEY_FOR_TEST", found.BedrockKeyConfig.SecretKey.GetRawRef(),
		"env var reference for SecretKey lost on round-trip")
	require.NotNil(t, found.BedrockKeyConfig.Region)
	assert.Equal(t, "us-west-2", found.BedrockKeyConfig.Region.GetValue())
}

// TestTableKey_OllamaUnresolvedSecretVar_RoundTrip and TestTableKey_SGLUnresolvedSecretVar_RoundTrip
// verify the same property for the recently-added providers, which also use env-aware persistence.
func TestTableKey_OllamaUnresolvedSecretVar_RoundTrip(t *testing.T) {
	require.NoError(t, os.Unsetenv("FAKE_OLLAMA_URL_FOR_TEST"))

	db := setupTestDB(t)

	key := &TableKey{
		Name:       "ollama-unresolved-env",
		ProviderID: 1,
		Provider:   "ollama",
		KeyID:      "ollama-env-uuid-1",
		Value:      *schemas.NewSecretVar(""),
		OllamaKeyConfig: &schemas.OllamaKeyConfig{
			URL: *schemas.NewSecretVar("env.FAKE_OLLAMA_URL_FOR_TEST"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)

	require.NotNil(t, found.OllamaKeyConfig, "OllamaKeyConfig was wiped on reload")
	assert.Equal(t, "env.FAKE_OLLAMA_URL_FOR_TEST", found.OllamaKeyConfig.URL.GetRawRef())
	assert.True(t, found.OllamaKeyConfig.URL.IsFromSecret())
}

func TestTableKey_SGLUnresolvedSecretVar_RoundTrip(t *testing.T) {
	require.NoError(t, os.Unsetenv("FAKE_SGL_URL_FOR_TEST"))

	db := setupTestDB(t)

	key := &TableKey{
		Name:       "sgl-unresolved-env",
		ProviderID: 1,
		Provider:   "sgl",
		KeyID:      "sgl-env-uuid-1",
		Value:      *schemas.NewSecretVar(""),
		SGLKeyConfig: &schemas.SGLKeyConfig{
			URL: *schemas.NewSecretVar("env.FAKE_SGL_URL_FOR_TEST"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)

	require.NotNil(t, found.SGLKeyConfig, "SGLKeyConfig was wiped on reload")
	assert.Equal(t, "env.FAKE_SGL_URL_FOR_TEST", found.SGLKeyConfig.URL.GetRawRef())
	assert.True(t, found.SGLKeyConfig.URL.IsFromSecret())
}

func TestTableKey_CloudflareUnresolvedSecretVar_RoundTrip(t *testing.T) {
	require.NoError(t, os.Unsetenv("FAKE_CLOUDFLARE_ACCOUNT_ID_FOR_TEST"))

	db := setupTestDB(t)

	key := &TableKey{
		Name:       "cloudflare-unresolved-env",
		ProviderID: 1,
		Provider:   "cloudflare",
		KeyID:      "cloudflare-env-uuid-1",
		Value:      *schemas.NewSecretVar("cf-token"),
		CloudflareKeyConfig: &schemas.CloudflareKeyConfig{
			AccountID: *schemas.NewSecretVar("env.FAKE_CLOUDFLARE_ACCOUNT_ID_FOR_TEST"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)

	require.NotNil(t, found.CloudflareKeyConfig, "CloudflareKeyConfig was wiped on reload")
	assert.Equal(t, "env.FAKE_CLOUDFLARE_ACCOUNT_ID_FOR_TEST", found.CloudflareKeyConfig.AccountID.GetRawRef())
	assert.True(t, found.CloudflareKeyConfig.AccountID.IsFromSecret())
}

func TestTableKey_CoreWeaveForgeProject_PlainTextRoundTrip(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "coreweave-forge-key",
		ProviderID: 1,
		Provider:   "coreweave_forge",
		KeyID:      "coreweave-forge-uuid-1",
		Value:      *schemas.NewSecretVar("cw-secret-token"),
		CoreWeaveForgeKeyConfig: &schemas.CoreWeaveForgeKeyConfig{
			Project: "acme-team/prod-inference",
		},
	}

	require.NoError(t, db.Create(key).Error)

	// Verify stored column is plain text (not encrypted).
	var rawProject *string
	require.NoError(t, db.Raw("SELECT coreweave_forge_project FROM config_keys WHERE id = ?", key.ID).Scan(&rawProject).Error)
	require.NotNil(t, rawProject)
	assert.Equal(t, "acme-team/prod-inference", *rawProject)

	// Verify AfterFind rebuilds CoreWeaveForgeKeyConfig.
	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.CoreWeaveForgeKeyConfig)
	assert.Equal(t, "acme-team/prod-inference", found.CoreWeaveForgeKeyConfig.Project)

	// Clearing the config clears the column and reloads as nil.
	found.CoreWeaveForgeKeyConfig = nil
	require.NoError(t, db.Save(&found).Error)

	var cleared TableKey
	require.NoError(t, db.First(&cleared, key.ID).Error)
	assert.Nil(t, cleared.CoreWeaveForgeProject)
	assert.Nil(t, cleared.CoreWeaveForgeKeyConfig)
}

// TestTableKey_VertexPlainValue_RoundTrip is a sanity check ensuring that plain
// (non-env-backed) values still round-trip cleanly through the persistence layer
// after the IsSet() change. Both branches of the BeforeSave check matter.
func TestTableKey_VertexPlainValue_RoundTrip(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "vertex-plain",
		ProviderID: 1,
		Provider:   "vertex",
		KeyID:      "vertex-plain-uuid-1",
		Value:      *schemas.NewSecretVar(""),
		VertexKeyConfig: &schemas.VertexKeyConfig{
			ProjectID: *schemas.NewSecretVar("my-gcp-project"),
			Region:    *schemas.NewSecretVar("us-central1"),
		},
	}

	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)

	require.NotNil(t, found.VertexKeyConfig)
	assert.Equal(t, "my-gcp-project", found.VertexKeyConfig.ProjectID.GetValue())
	assert.False(t, found.VertexKeyConfig.ProjectID.IsFromSecret())
	assert.Equal(t, "us-central1", found.VertexKeyConfig.Region.GetValue())
}

// TestTableKey_AliasesJSON_LegacyWireShape verifies that a KeyAliases value
// containing only ModelID (the unenriched shape) is persisted to the DB as the
// legacy {"k":"v"} string-valued JSON, preserving byte-for-byte wire compat
// with pre-refactor consumers and keeping config_hash stable.
func TestTableKey_AliasesJSON_LegacyWireShape(t *testing.T) {
	db := setupTestDB(t)

	key := &TableKey{
		Name:       "openai-key",
		ProviderID: 1,
		Provider:   "openai",
		KeyID:      "openai-uuid-aliases-legacy",
		Value:      *schemas.NewSecretVar("sk-test"),
		Aliases: schemas.KeyAliases{
			"best-model": {ModelID: "gpt-4o-deployment"},
			"backup":     {ModelID: "gpt-3.5-turbo"},
		},
	}
	require.NoError(t, db.Create(key).Error)

	raw := rawRow(t, db, "config_keys", key.ID)
	rawAliasesVal := raw["aliases_json"]
	var rawAliasesStr string
	switch v := rawAliasesVal.(type) {
	case string:
		rawAliasesStr = v
	case []byte:
		rawAliasesStr = string(v)
	}
	require.NotEmpty(t, rawAliasesStr)

	plaintext, err := encrypt.Decrypt(rawAliasesStr)
	require.NoError(t, err, "aliases_json should be decryptable")

	// Both expected shapes are valid JSON encodings (map iteration order is not stable).
	candidates := []string{
		`{"best-model":"gpt-4o-deployment","backup":"gpt-3.5-turbo"}`,
		`{"backup":"gpt-3.5-turbo","best-model":"gpt-4o-deployment"}`,
	}
	assert.Contains(t, candidates, plaintext, "legacy ModelID-only aliases should marshal to the string-valued legacy wire shape")
}

// TestTableKey_AliasesJSON_RichRoundTrip verifies that an enriched AliasConfig
// (with ModelName/ModelFamily/sub-config populated) survives the full DB
// encrypt → save → load → decrypt round-trip with no loss of information.
func TestTableKey_AliasesJSON_RichRoundTrip(t *testing.T) {
	db := setupTestDB(t)

	apiVersion := "2024-08-01-preview"
	canonical := "claude-3-5-sonnet"
	family := schemas.ModelFamilyAnthropic

	key := &TableKey{
		Name:       "azure-rich",
		ProviderID: 1,
		Provider:   "azure",
		KeyID:      "azure-uuid-aliases-rich",
		Value:      *schemas.NewSecretVar("sk-test"),
		Aliases: schemas.KeyAliases{
			"best-model": {
				ModelID:     "azure-deployment-xyz",
				ModelName:   &canonical,
				ModelFamily: &family,
				Description: "prod summarizer",
				AzureAliasCfg: &schemas.AzureAliasCfg{
					APIVersion: &apiVersion,
				},
			},
			"plain": {ModelID: "gpt-4o-fallback"},
		},
		AzureKeyConfig: &schemas.AzureKeyConfig{
			Endpoint: *schemas.NewSecretVar("https://example.openai.azure.com"),
		},
	}
	require.NoError(t, db.Create(key).Error)

	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.Aliases)
	require.Len(t, found.Aliases, 2)

	rich := found.Aliases["best-model"]
	assert.Equal(t, "azure-deployment-xyz", rich.ModelID)
	require.NotNil(t, rich.ModelName)
	assert.Equal(t, canonical, *rich.ModelName)
	require.NotNil(t, rich.ModelFamily)
	assert.Equal(t, schemas.ModelFamilyAnthropic, *rich.ModelFamily)
	assert.Equal(t, "prod summarizer", rich.Description)
	require.NotNil(t, rich.AzureAliasCfg)
	require.NotNil(t, rich.AzureAliasCfg.APIVersion)
	assert.Equal(t, apiVersion, *rich.AzureAliasCfg.APIVersion)

	// The unenriched sibling stays a legacy-shape entry — proves marshaling
	// only escalates to the rich object form for entries that need it.
	plain := found.Aliases["plain"]
	assert.Equal(t, "gpt-4o-fallback", plain.ModelID)
	assert.Nil(t, plain.ModelName)
	assert.Nil(t, plain.ModelFamily)
	assert.Nil(t, plain.AzureAliasCfg)
}

// TestTableKey_AliasesJSON_LegacyInputRoundTrip simulates a row written before
// the refactor — raw legacy {"k":"v"} JSON in the aliases_json column — and
// verifies AfterFind promotes it to AliasConfig{ModelID: v} transparently.
func TestTableKey_AliasesJSON_LegacyInputRoundTrip(t *testing.T) {
	db := setupTestDB(t)

	// First create a key without aliases so the row exists.
	key := &TableKey{
		Name:       "openai-key",
		ProviderID: 1,
		Provider:   "openai",
		KeyID:      "openai-uuid-aliases-legacy-input",
		Value:      *schemas.NewSecretVar("sk-test"),
	}
	require.NoError(t, db.Create(key).Error)

	// Then write the legacy-shaped JSON directly into the aliases_json column,
	// bypassing BeforeSave — this is what a pre-refactor row looks like.
	legacy := `{"best-model":"gpt-4o-deployment"}`
	encrypted, err := encrypt.Encrypt(legacy)
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE config_keys SET aliases_json = ? WHERE id = ?", encrypted, key.ID).Error)

	// Read back through GORM — AfterFind should decrypt + UnmarshalJSON should
	// promote the legacy string value into AliasConfig{ModelID: ...}.
	var found TableKey
	require.NoError(t, db.First(&found, key.ID).Error)
	require.NotNil(t, found.Aliases)
	require.Len(t, found.Aliases, 1)
	got := found.Aliases["best-model"]
	assert.Equal(t, "gpt-4o-deployment", got.ModelID)
	assert.Nil(t, got.ModelName)
	assert.Nil(t, got.ModelFamily)
}
