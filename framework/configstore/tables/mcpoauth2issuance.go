package tables

import (
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

// The client authentication methods a registered client may use at the token
// endpoint (RFC 7591 §2). The secret methods require the client to present its
// secret; none is a public client.
const (
	OAuth2AuthMethodNone        = "none"
	OAuth2AuthMethodSecretBasic = "client_secret_basic"
	OAuth2AuthMethodSecretPost  = "client_secret_post"
)

// TableOAuth2Client holds a registered OAuth2 client created via Dynamic Client
// Registration (RFC 7591). Both public clients (token_endpoint_auth_method=none)
// and confidential clients (client_secret_basic / client_secret_post) are
// supported. Only the SHA-256 hash of a confidential client's secret is stored;
// the plaintext is returned once, at registration.
//
// ClientName and Scope are text rather than varchar: RFC 7591 §2 puts no bound on
// either, and the registered scope flows unchanged into authorize requests and
// refresh tokens.
type TableOAuth2Client struct {
	ID               string    `gorm:"type:varchar(255);primaryKey" json:"id"`
	ClientID         string    `gorm:"type:varchar(255);uniqueIndex;not null" json:"client_id"`
	ClientName       string    `gorm:"type:text" json:"client_name"`
	RedirectURIsJSON string    `gorm:"type:text;not null" json:"-"` // JSON []string
	GrantTypesJSON   string    `gorm:"type:text;not null" json:"-"` // JSON []string
	Scope            string    `gorm:"type:text" json:"scope"`
	CreatedAt        time.Time `gorm:"index;not null" json:"created_at"`

	// TokenEndpointAuthMethod is how the client authenticates at the token
	// endpoint: none for a public client, client_secret_basic or
	// client_secret_post for a confidential one. Clients registered before this
	// column existed carry its default and stay public clients.
	TokenEndpointAuthMethod string `gorm:"type:varchar(64);not null;default:'none'" json:"token_endpoint_auth_method"`
	// ClientSecretHash is the hex SHA-256 of a confidential client's secret.
	// Empty for a public client.
	ClientSecretHash string `gorm:"type:varchar(128)" json:"-"`

	// Virtual fields
	RedirectURIs []string `gorm:"-" json:"redirect_uris"`
	GrantTypes   []string `gorm:"-" json:"grant_types"`
}

func (TableOAuth2Client) TableName() string { return "oauth2_clients" }

// IsConfidential reports whether the client must authenticate at the token
// endpoint with a client secret. Anything else — including the empty value of
// a client registered before the secret columns existed — is a public client.
func (c *TableOAuth2Client) IsConfidential() bool {
	return c.TokenEndpointAuthMethod == OAuth2AuthMethodSecretBasic || c.TokenEndpointAuthMethod == OAuth2AuthMethodSecretPost
}

func (c *TableOAuth2Client) BeforeSave(tx *gorm.DB) error {
	if c.RedirectURIs != nil {
		data, err := json.Marshal(c.RedirectURIs)
		if err != nil {
			return err
		}
		c.RedirectURIsJSON = string(data)
	}
	if c.GrantTypes != nil {
		data, err := json.Marshal(c.GrantTypes)
		if err != nil {
			return err
		}
		c.GrantTypesJSON = string(data)
	}
	return nil
}

func (c *TableOAuth2Client) AfterFind(tx *gorm.DB) error {
	if c.RedirectURIsJSON != "" {
		if err := json.Unmarshal([]byte(c.RedirectURIsJSON), &c.RedirectURIs); err != nil {
			return err
		}
	}
	if c.GrantTypesJSON != "" {
		if err := json.Unmarshal([]byte(c.GrantTypesJSON), &c.GrantTypes); err != nil {
			return err
		}
	}
	return nil
}

// OAuth2AuthorizeRequestStatus is the status of a downstream authorize request.
type OAuth2AuthorizeRequestStatus string

const (
	OAuth2AuthorizeRequestStatusPending    OAuth2AuthorizeRequestStatus = "pending"     // waiting for consent
	OAuth2AuthorizeRequestStatusConsented  OAuth2AuthorizeRequestStatus = "consented"   // identity resolved, code minted
	OAuth2AuthorizeRequestStatusCodeIssued OAuth2AuthorizeRequestStatus = "code_issued" // token exchanged, one-time consumed
	OAuth2AuthorizeRequestStatusRevoked    OAuth2AuthorizeRequestStatus = "revoked"     // identity revoked before exchange; terminal
)

// TableOAuth2AuthorizeRequest tracks a pending downstream OAuth2 authorization
// request from creation at /oauth2/authorize through consent to token exchange
// at /oauth2/token.
//
// State transitions:
//   - pending    — request created; browser redirected to consent page
//   - consented  — user approved; identity resolved; auth code minted (CodeHash set)
//   - code_issued — auth code exchanged at /oauth2/token; row is consumed (single-use)
//
// State and Scope are text rather than varchar: RFC 6749 §4.1.1 puts no bound on
// state and §3.3 none on scope, and clients pack connector context into state. The
// request header block (server.read_buffer_size) is the effective bound.
type TableOAuth2AuthorizeRequest struct {
	ID                  string                       `gorm:"type:varchar(255);primaryKey" json:"id"`
	ClientID            string                       `gorm:"type:text;not null;index" json:"client_id"`
	RedirectURI         string                       `gorm:"type:text;not null" json:"-"`
	State               string                       `gorm:"type:text;not null" json:"-"` // CSRF; returned in redirect
	Scope               string                       `gorm:"type:text" json:"scope"`
	Resource            string                       `gorm:"type:text;not null" json:"-"`         // RFC 8707 resource indicator
	CodeChallenge       string                       `gorm:"type:varchar(512);not null" json:"-"` // PKCE S256 challenge
	CodeChallengeMethod string                       `gorm:"type:varchar(10);not null" json:"-"`  // always "S256"
	Status              OAuth2AuthorizeRequestStatus `gorm:"type:varchar(20);not null;index" json:"status"`
	// Set by the consent flow once the user approves:
	BfMode string `gorm:"type:varchar(20)" json:"bf_mode,omitempty"` // user|vk|session
	BfSub  string `gorm:"type:varchar(255)" json:"bf_sub,omitempty"` // resolved identity
	// nil while pending; set to SHA256(auth_code) at consent. A pointer so unset
	// rows store SQL NULL — NULLs are distinct under the unique index, letting many
	// requests stay pending at once while still enforcing uniqueness for real hashes.
	CodeHash *string `gorm:"type:varchar(255);uniqueIndex" json:"-"`
	// Device authorization grant (RFC 8628) rows only; nil on authorization-code
	// rows. SHA256 of the device_code the client polls with and of the
	// normalized user_code the user types on the verification page. A device row
	// carries no redirect URI, state or PKCE challenge: the consent flow marks
	// it consented and the token endpoint consumes it when the client next polls.
	DeviceCodeHash *string `gorm:"type:varchar(255);uniqueIndex" json:"-"`
	UserCodeHash   *string `gorm:"type:varchar(255);uniqueIndex" json:"-"`
	// TTL:
	ExpiresAt time.Time `gorm:"index;not null" json:"expires_at"`
	CreatedAt time.Time `gorm:"not null" json:"created_at"`
	UpdatedAt time.Time `gorm:"not null" json:"updated_at"`
}

func (TableOAuth2AuthorizeRequest) TableName() string { return "oauth2_authorize_requests" }

// TableOAuth2RefreshToken stores a hashed rotating refresh token. The plaintext
// token is only returned to the client once at issuance; only the SHA256 hash
// is persisted. Invalidation paths:
//   - rotation on use: old token revoked atomically when a new one is issued
//   - bf_sub liveness: VK deleted or user deactivated → invalid_grant on next refresh
//   - explicit revocation via the Connected Clients UI
//
// FamilyID links all tokens descended from the same authorization grant (set to
// the authorize request ID at first issuance, propagated on every rotation).
// When a revoked token is presented — indicating the token was stolen and used
// after the legitimate client already rotated — all tokens sharing the FamilyID
// are revoked immediately, per the OAuth 2.0 Security BCP (RFC 9700 §2.2.2).
type TableOAuth2RefreshToken struct {
	ID                string     `gorm:"type:varchar(255);primaryKey" json:"id"`
	TokenHash         string     `gorm:"type:varchar(255);uniqueIndex;not null" json:"-"`   // SHA256 hex
	FamilyID          string     `gorm:"type:varchar(255);not null;index" json:"family_id"` // authorize request ID
	ClientID          string     `gorm:"type:text;not null;index" json:"client_id"`
	BfMode            string     `gorm:"type:varchar(20);not null" json:"bf_mode"` // user|vk|session
	BfSub             string     `gorm:"type:varchar(255);not null" json:"bf_sub"` // resolved identity
	Scope             string     `gorm:"type:text" json:"scope"`
	Resource          string     `gorm:"type:text;not null" json:"-"` // RFC 8707 resource indicator; preserved across rotations for the JWT aud claim
	ClientDisplayName string     `gorm:"type:text" json:"-"`          // client_name shown at consent; the name of a metadata-document client, which has no oauth2_clients row
	RevokedAt         *time.Time `gorm:"index" json:"revoked_at,omitempty"`
	LastUsedAt        *time.Time `gorm:"index" json:"last_used_at,omitempty"`
	CreatedAt         time.Time  `gorm:"not null" json:"created_at"`
}

func (TableOAuth2RefreshToken) TableName() string { return "oauth2_refresh_tokens" }
