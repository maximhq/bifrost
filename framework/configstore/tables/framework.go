package tables

import (
	"fmt"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/encrypt"
	"gorm.io/gorm"
)

// TableFrameworkConfig represents the framework configurations
// We will keep on adding different columns here as we add new features to the framework
type TableFrameworkConfig struct {
	ID                  uint    `gorm:"primaryKey;autoIncrement" json:"id"`
	PricingURL          *string `gorm:"type:text" json:"pricing_url"`
	PricingSyncInterval *int64  `gorm:"" json:"pricing_sync_interval"`
	ModelParametersURL  *string `gorm:"type:text" json:"model_parameters_url"`
	// MCPLibraryURL is the endpoint the MCP server library catalog is synced
	// from. Empty/nil falls back to modelcatalog.DefaultMCPLibraryURL. Mirrors
	// PricingURL: the default ships out of the box and the user can override it.
	MCPLibraryURL          *string `gorm:"type:text" json:"mcp_library_url"`
	MCPLibrarySyncInterval *int64  `gorm:"" json:"mcp_library_sync_interval"`
	// LiveModelsSyncInterval is how often each provider's list-models response
	// is re-fetched in the background, in seconds. 0 disables the refresher.
	LiveModelsSyncInterval *int64 `gorm:"" json:"live_models_sync_interval"`
	// OpenAPIURL is the OpenAPI spec /v1/mcp builds its tools from: an http(s) URL
	// or a path under the app dir. Empty/nil falls back to the build's default spec.
	OpenAPIURL *string `gorm:"column:openapi_url;type:text" json:"openapi_url"`
	ConfigHash string  `gorm:"type:text" json:"config_hash"`
	// ArtificialAnalysisAPIKey turns on the Artificial Analysis capability scores
	// on /v1/models; nil or empty leaves them off. Encrypted at rest when
	// encryption is on.
	ArtificialAnalysisAPIKey *schemas.SecretVar `gorm:"type:text" json:"artificial_analysis_api_key,omitempty"`
	// CapabilityScoresSyncInterval is how often the capability scores are
	// refreshed, in seconds. Nil uses the catalog default.
	CapabilityScoresSyncInterval *int64 `gorm:"" json:"capability_scores_sync_interval"`
	EncryptionStatus             string `gorm:"type:varchar(20);default:'plain_text'" json:"-"`
	// PricingURLPublicOnly, ModelParametersURLPublicOnly and
	// MCPLibraryURLPublicOnly record how the matching URL was set. True: it was
	// saved through the API, which accepts only a public http(s) address, so
	// every sync fetches it under that same public-address rule. False: it came
	// from config.json (or is the built-in default), where a private-network
	// host and file:// are allowed. This is stored state, not configuration, so
	// it is left out of JSON: a client can neither read nor send it.
	PricingURLPublicOnly         bool `gorm:"column:pricing_url_public_only;not null;default:false" json:"-"`
	ModelParametersURLPublicOnly bool `gorm:"column:model_parameters_url_public_only;not null;default:false" json:"-"`
	MCPLibraryURLPublicOnly      bool `gorm:"column:mcp_library_url_public_only;not null;default:false" json:"-"`
}

// TableName sets the table name for each model
func (TableFrameworkConfig) TableName() string { return "framework_configs" }

// BeforeSave encrypts a literal Artificial Analysis API key when encryption is
// on. A key read from an env var or a vault keeps only its reference. With
// encryption off, or no key, the row is marked plain text, so a key saved then
// is never read back as ciphertext.
func (c *TableFrameworkConfig) BeforeSave(*gorm.DB) error {
	if !encrypt.IsEnabled() || c.ArtificialAnalysisAPIKey == nil {
		c.EncryptionStatus = EncryptionStatusPlainText
		return nil
	}
	key := c.ArtificialAnalysisAPIKey.Clone()
	if err := encryptSecretVar(key); err != nil {
		return fmt.Errorf("encrypt artificial analysis api key: %w", err)
	}
	c.ArtificialAnalysisAPIKey = key
	c.EncryptionStatus = EncryptionStatusEncrypted
	return nil
}

// AfterSave restores the plaintext key on the in-memory row, so a caller reusing it sees what it saved.
func (c *TableFrameworkConfig) AfterSave(tx *gorm.DB) error {
	return c.AfterFind(tx)
}

// AfterFind decrypts the key of a row marked encrypted; rows written before
// encryption was enabled load unchanged.
func (c *TableFrameworkConfig) AfterFind(*gorm.DB) error {
	if c.EncryptionStatus != EncryptionStatusEncrypted || c.ArtificialAnalysisAPIKey == nil {
		return nil
	}
	if err := decryptSecretVar(c.ArtificialAnalysisAPIKey); err != nil {
		return fmt.Errorf("decrypt artificial analysis api key: %w", err)
	}
	return nil
}
