package tables

import (
	"database/sql/driver"
	"fmt"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/encrypt"
	"gorm.io/gorm"
)

// TableAgentRegistration stores one durable Agent Gateway registration: the
// upstream agent an administrator registered, how Bifrost discovers and
// authenticates to it, and whether every virtual key may use it. It is the
// authority the runtime is rebuilt from after a restart. Credential secrets are
// stored here encrypted at rest when encryption is enabled and are never returned
// to API readers.
type TableAgentRegistration struct {
	// ID is the primary key, which grants and push configurations reference, so a rename moves
	// nothing and an agent registered again under a deleted one's name reaches none of its grants.
	ID string `gorm:"primaryKey;type:varchar(36)"`
	// Name is unique and can be renamed: it is the segment gateway URLs serve the agent under.
	Name         string `gorm:"type:varchar(255);not null;uniqueIndex:idx_config_agent_registrations_name"`
	AgentCardURL string `gorm:"type:text;not null"`
	// Enabled false retains the row while removing the agent from the runtime.
	Enabled bool `gorm:"not null;default:true"`
	// AllowByDefault grants access without any explicit grant row.
	AllowByDefault                         bool                  `gorm:"column:allow_by_default;not null;default:false"`
	ForwardAcceptedCredential              bool                  `gorm:"column:forward_accepted_credential;not null;default:false"`
	ForwardAcceptedCredentialOverridesAuth bool                  `gorm:"column:forward_accepted_credential_overrides_auth;not null;default:false"`
	DiscoveryAuth                          *schemas.UpstreamAuth `gorm:"serializer:json;type:text"`
	CredentialOrigins                      []string              `gorm:"serializer:json;type:text"`
	RequirePublicTarget                    bool                  `gorm:"not null;default:false"`
	RuntimeAuth                            *schemas.UpstreamAuth `gorm:"serializer:json;type:text"`
	// EncryptionStatus records whether the persisted secrets are ciphertext, so
	// rows written before encryption was enabled remain readable.
	EncryptionStatus string `gorm:"type:varchar(20);default:'plain_text'"`
	// ConfigHash is used to detect the changes synced from config.json file.
	// Every time we sync the config.json file, we will update the config hash.
	ConfigHash string    `gorm:"type:varchar(255);null"`
	CreatedAt  time.Time `gorm:"index;not null"`
	UpdatedAt  time.Time `gorm:"index;not null"`
}

// TableName pins the physical table so schema changes never depend on GORM's
// pluralization of the Go type name.
func (TableAgentRegistration) TableName() string { return "config_agent_registrations" }

// VaultPathKey scopes this row's secrets in an external vault by agent name.
func (r *TableAgentRegistration) VaultPathKey() string { return r.Name }

// BeforeCreate gives a registration created without an ID a new one.
func (r *TableAgentRegistration) BeforeCreate(*gorm.DB) error {
	if r.ID == "" {
		r.ID = uuid.NewString()
	}
	return nil
}

// BeforeSave encrypts literal credential secrets so upstream credentials are never
// stored in plaintext when encryption is enabled. Values sourced from an external
// secret store hold only a reference and are left alone, and the status column
// records the outcome so reads know how to interpret the row.
func (r *TableAgentRegistration) BeforeSave(*gorm.DB) error {
	if !encrypt.IsEnabled() {
		return nil
	}
	for _, auth := range []*schemas.UpstreamAuth{r.DiscoveryAuth, r.RuntimeAuth} {
		if err := transformUpstreamAuthSecrets(auth, encrypt.Encrypt); err != nil {
			return err
		}
	}
	r.EncryptionStatus = EncryptionStatusEncrypted
	return nil
}

// AfterFind decrypts credential secrets only for rows marked encrypted, so rows
// written before encryption was enabled continue to load unchanged.
func (r *TableAgentRegistration) AfterFind(*gorm.DB) error {
	if r.EncryptionStatus != EncryptionStatusEncrypted {
		return nil
	}
	for _, auth := range []*schemas.UpstreamAuth{r.DiscoveryAuth, r.RuntimeAuth} {
		if err := transformUpstreamAuthSecrets(auth, encrypt.Decrypt); err != nil {
			return err
		}
	}
	return nil
}

// transformUpstreamAuthSecrets applies transform (encrypt or decrypt) to every literal secret of
// auth in place, leaving values sourced from an external secret store alone.
func transformUpstreamAuthSecrets(auth *schemas.UpstreamAuth, transform func(string) (string, error)) error {
	if auth == nil {
		return nil
	}
	refs := make([]*schemas.SecretVar, 0, len(auth.Headers)+5)
	// Map values are not addressable, so transform copies and write them back after.
	headerRefs := make(map[string]*schemas.SecretVar, len(auth.Headers))
	for name := range auth.Headers {
		value := auth.Headers[name]
		refs = append(refs, &value)
		headerRefs[name] = &value
	}
	if auth.OAuth != nil {
		refs = append(refs, auth.OAuth.ClientID, auth.OAuth.ClientSecret)
	}
	if auth.TLS != nil {
		refs = append(refs, auth.TLS.CACertPEM, auth.TLS.ClientCertPEM, auth.TLS.ClientKeyPEM)
	}
	for _, ref := range refs {
		if ref == nil || ref.IsFromSecret() || ref.GetValue() == "" {
			continue
		}
		value, err := transform(ref.Val)
		if err != nil {
			return err
		}
		ref.Val = value
	}
	for name, value := range headerRefs {
		auth.Headers[name] = *value
	}
	return nil
}

// TableVirtualKeyAgentGrant is one virtual key's grant of one agent. It is the
// single join table both the agent APIs and the virtual-key APIs write, so
// grants have one representation regardless of which direction created them. It
// names the agent by ID: the composite primary key makes a grant naturally
// idempotent, and the foreign key cascades so deleting an agent registration
// cannot leave dangling grants. AgentName is the agent's name as config.json
// declares the grant ("agent_name"), which the boot sync resolves to AgentID;
// nothing stores it, and only a grant parsed from config.json has it.
type TableVirtualKeyAgentGrant struct {
	VirtualKeyID string    `gorm:"primaryKey;type:varchar(255);not null" json:"virtual_key_id"`
	AgentID      string    `gorm:"primaryKey;type:varchar(36);not null;index" json:"agent_id"`
	CreatedAt    time.Time `gorm:"not null" json:"created_at"`
	AgentName    string    `gorm:"-" json:"-"` // config.json only; see the type comment

	// AgentRegistration exists to declare the cascade constraint and is never
	// serialized in API responses.
	AgentRegistration *TableAgentRegistration `gorm:"foreignKey:AgentID;references:ID;constraint:OnDelete:CASCADE" json:"-"`
}

// UnmarshalJSON reads a grant as the API and the store write it ("agent_id") or as config.json
// declares it ("agent_name").
func (g *TableVirtualKeyAgentGrant) UnmarshalJSON(data []byte) error {
	type alias TableVirtualKeyAgentGrant
	var in struct {
		alias
		AgentName string `json:"agent_name"`
	}
	if err := sonic.Unmarshal(data, &in); err != nil {
		return err
	}
	*g = TableVirtualKeyAgentGrant(in.alias)
	g.AgentName = in.AgentName
	return nil
}

// GetAgentID returns the ID of the agent the grant names.
func (g TableVirtualKeyAgentGrant) GetAgentID() string { return g.AgentID }

// GetAgentName returns the agent's name as config.json declared the grant, "" for any other grant.
func (g TableVirtualKeyAgentGrant) GetAgentName() string { return g.AgentName }

// AgentGrant is one holder's grant of one agent, whatever table holds it: the agent's ID, which
// access is decided on and the API reads and writes, and the agent's name as config.json declares
// it, which only a grant parsed from config.json has.
type AgentGrant interface {
	GetAgentID() string
	GetAgentName() string
}

// AgentGrantNames returns the agent names grants parsed from config.json declare, skipping blanks,
// for resolving them to the agents' IDs.
func AgentGrantNames[G AgentGrant](grants []G) []string {
	out := make([]string, 0, len(grants))
	for _, g := range grants {
		if name := g.GetAgentName(); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// TableName pins the physical grant table name, which is namespaced under
// governance because it is an authorization record rather than agent configuration.
func (TableVirtualKeyAgentGrant) TableName() string { return "governance_virtual_key_agent_grants" }

// Push callback secret storage modes recorded in TableAgentPushConfig.SecretStorage.
const (
	// PushSecretStorageLiteral marks secrets stored as the caller's exact bytes,
	// on a deployment with no encryption key and no vault writes.
	PushSecretStorageLiteral = "literal"
	// PushSecretStorageEncrypted marks secrets stored as authenticated
	// ciphertext of the caller's exact bytes.
	PushSecretStorageEncrypted = "encrypted"
)

// PushCallbackSecret is one downstream push callback secret column. It stores
// and scans the column's exact bytes: unlike schemas.SecretVar it never
// resolves "env." or "vault." prefixes and never trims quotes, because the
// value belongs to the caller and is sent back to the caller's callback. It is
// not a SecretVar, so the generic vault callbacks never store or remove it.
type PushCallbackSecret string

// Scan copies the column's bytes verbatim. NULL is handled by the pointer
// field that holds the value.
func (s *PushCallbackSecret) Scan(value any) error {
	switch v := value.(type) {
	case nil:
		*s = ""
	case string:
		*s = PushCallbackSecret(v)
	case []byte:
		*s = PushCallbackSecret(v)
	default:
		return fmt.Errorf("push callback secret: unsupported column type %T", value)
	}
	return nil
}

// Value stores the secret's bytes as they are.
func (s PushCallbackSecret) Value() (driver.Value, error) {
	return string(s), nil
}

// TableAgentPushConfig stores one downstream push callback registration and the
// hash of the independent gateway-minted credential the upstream agent presents
// on Bifrost's push ingress. Downstream secrets are the caller's own values and
// are never resolved as gateway env or vault references; the config store
// encrypts and decrypts them explicitly (SecretStorage records how). They are
// never returned by any read API. The table has no VaultPathKey: nothing is
// written to, read from or removed from a vault for it. It names its agent by ID.
type TableAgentPushConfig struct {
	AgentID  string `gorm:"primaryKey;type:varchar(36);not null"`
	TaskID   string `gorm:"primaryKey;type:varchar(255);not null"`
	ConfigID string `gorm:"primaryKey;type:varchar(255);not null"`

	URL             string              `gorm:"type:text;not null"`
	Tenant          string              `gorm:"type:varchar(255)"`
	Token           *PushCallbackSecret `gorm:"type:text"`
	AuthScheme      string              `gorm:"type:varchar(64)"`
	AuthCredentials *PushCallbackSecret `gorm:"type:text"`
	// IngressTokenHash is a SHA-256 hex digest; the raw ingress token is never
	// persisted, so a database read cannot forge an upstream push.
	IngressTokenHash string `gorm:"type:varchar(64);not null;index:idx_agent_push_configs_ingress_hash"`
	// EncryptionStatus records whether the persisted secrets are ciphertext, so
	// rows written before encryption was enabled remain readable.
	EncryptionStatus string `gorm:"type:varchar(20);default:'plain_text'"`
	// SecretStorage is one of the PushSecretStorage* modes, or "" (NULL) on rows
	// an earlier release wrote; readers classify those from their values.
	SecretStorage string    `gorm:"type:varchar(16)"`
	CreatedAt     time.Time `gorm:"not null"`
	UpdatedAt     time.Time `gorm:"not null"`

	// AgentRegistration declares the cascade so deleting an agent removes its
	// push configurations; it is never serialized.
	AgentRegistration *TableAgentRegistration `gorm:"foreignKey:AgentID;references:ID;constraint:OnDelete:CASCADE" json:"-"`
}

// TableName pins the physical table name.
func (TableAgentPushConfig) TableName() string { return "config_agent_push_configs" }

// TableAgentPushDelivery is the durable push outbox. A row is created when a
// verified upstream push is accepted at the ingress and survives restarts until
// it is delivered downstream or dead-lettered after retry exhaustion. The ID is
// a content digest, so idempotent creation deduplicates upstream retransmissions.
// It names its agent by ID. Rows carry no secrets.
type TableAgentPushDelivery struct {
	ID       string `gorm:"primaryKey;type:varchar(64)"`
	AgentID  string `gorm:"type:varchar(36);not null;index:idx_agent_push_deliveries_agent"`
	TaskID   string `gorm:"type:varchar(255);not null"`
	ConfigID string `gorm:"type:varchar(255);not null"`

	Payload       string     `gorm:"type:text;not null"`
	Status        string     `gorm:"type:varchar(16);not null;index:idx_agent_push_deliveries_status"`
	Attempts      int        `gorm:"not null;default:0"`
	NextAttemptAt time.Time  `gorm:"not null;index:idx_agent_push_deliveries_next_attempt"`
	LastError     string     `gorm:"type:text"`
	ClaimedBy     string     `gorm:"type:varchar(255)"`
	ClaimedUntil  *time.Time `gorm:"index:idx_agent_push_deliveries_claimed_until"`
	CreatedAt     time.Time  `gorm:"not null"`
	UpdatedAt     time.Time  `gorm:"not null"`

	// AgentRegistration declares the cascade so deleting an agent removes its
	// queued deliveries; it is never serialized.
	AgentRegistration *TableAgentRegistration `gorm:"foreignKey:AgentID;references:ID;constraint:OnDelete:CASCADE" json:"-"`
}

// TableName pins the physical table name.
func (TableAgentPushDelivery) TableName() string { return "config_agent_push_deliveries" }
