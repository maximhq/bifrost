package objectstore

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/maximhq/bifrost/core/schemas"
)

// StoreType identifies the object storage backend.
type StoreType string

const (
	StoreTypeS3    StoreType = "s3"
	StoreTypeGCS   StoreType = "gcs"
	StoreTypeR2    StoreType = "r2"
	StoreTypeAzure StoreType = "azure"
)

// Object formats accepted by Config.Format.
const (
	FormatJSON    = "json"
	FormatParquet = "parquet"
)

// Compression codecs accepted by Config.Compression.
const (
	CompressionNone   = "none"
	CompressionGzip   = "gzip"
	CompressionSnappy = "snappy"
	CompressionZstd   = "zstd"
)

// Content types written for each object format.
const (
	ContentTypeJSON    = "application/json"
	ContentTypeParquet = "application/vnd.apache.parquet"
)

// Config holds the configuration for an object store.
type Config struct {
	ID     string            `json:"id,omitempty"` // Names this store on the log rows it holds; required once peers are configured.
	Type   StoreType         `json:"type"`         // "s3", "gcs", "r2", or "azure"
	Bucket schemas.SecretVar `json:"bucket"`       // Bucket name, or Azure container name.

	// Common fields (apply to all store types)
	Prefix   string `json:"prefix,omitempty"`   // Key prefix for all stored objects. Default: "bifrost".
	Compress bool   `json:"compress,omitempty"` // Legacy: gzip stored objects; same as compression "gzip".

	Format      string `json:"format,omitempty"`      // "json" (default) or "parquet".
	Compression string `json:"compression,omitempty"` // "none", "gzip", "snappy" or "zstd".

	// Endpoint is an S3-compatible endpoint or the Azure Blob service URL.
	Endpoint *schemas.SecretVar `json:"endpoint,omitempty"`

	// Azure fields (used when Type == "azure"). Omit ConnectionString to use
	// DefaultAzureCredential with Endpoint instead.
	ConnectionString *schemas.SecretVar `json:"connection_string,omitempty"`

	// S3 API fields (used by S3 and R2; RoleARN is S3-only).
	Region          *schemas.SecretVar `json:"region,omitempty"`
	AccessKeyID     *schemas.SecretVar `json:"access_key_id,omitempty"`
	SecretAccessKey *schemas.SecretVar `json:"secret_access_key,omitempty"`
	SessionToken    *schemas.SecretVar `json:"session_token,omitempty"`
	RoleARN         *schemas.SecretVar `json:"role_arn,omitempty"`
	ForcePathStyle  bool               `json:"force_path_style,omitempty"`

	// GCS fields (used when Type == "gcs")
	Credentials     *schemas.SecretVar `json:"credentials,omitempty"`      // Deprecated: use credentials_json
	CredentialsJSON *schemas.SecretVar `json:"credentials_json,omitempty"` // Service account JSON or path
	ProjectID       *schemas.SecretVar `json:"project_id,omitempty"`       // GCP project ID override
}

// GetPrefix returns the configured prefix or "bifrost" as default.
func (c *Config) GetPrefix() string {
	if c.Prefix != "" {
		return c.Prefix
	}
	return "bifrost"
}

// ResolvedFormat returns the configured object format, defaulting to json.
func (c *Config) ResolvedFormat() string {
	if c.Format == "" {
		return FormatJSON
	}
	return c.Format
}

// ResolvedCompression returns the effective codec. An explicit compression
// wins; otherwise the legacy compress flag means gzip; otherwise json objects
// are stored uncompressed and parquet objects use snappy pages. For json the
// codec is applied to the whole object (Content-Encoding); for parquet it is
// the page codec inside the file.
func (c *Config) ResolvedCompression() string {
	if c.Compression != "" {
		return c.Compression
	}
	if c.Compress {
		return CompressionGzip
	}
	if c.ResolvedFormat() == FormatParquet {
		return CompressionSnappy
	}
	return CompressionNone
}

// gzipObjects reports whether plain Put calls gzip the object body. Parquet
// payloads opt out per call, so for a parquet store this only follows the
// legacy compress flag, which still applies to non-payload objects.
func (c *Config) gzipObjects() bool {
	if c.ResolvedFormat() == FormatJSON {
		return c.ResolvedCompression() == CompressionGzip
	}
	return c.Compress
}

// Validate rejects unknown formats and codecs, combinations the backend cannot
// serve, and an Azure config whose authentication cannot be resolved. It needs
// no network, so callers run it before anything that does.
func (c *Config) Validate() error {
	if c.Type == StoreTypeAzure {
		if err := c.validateAzureAuth(); err != nil {
			return err
		}
	}
	format := c.ResolvedFormat()
	compression := c.ResolvedCompression()
	switch format {
	case FormatJSON:
		if compression != CompressionNone && compression != CompressionGzip {
			return fmt.Errorf("objectstore: compression %q is not supported for json objects (use \"none\" or \"gzip\")", compression)
		}
	case FormatParquet:
		switch compression {
		case CompressionNone, CompressionGzip, CompressionSnappy, CompressionZstd:
		default:
			return fmt.Errorf("objectstore: unsupported compression %q", compression)
		}
		if c.Type == StoreTypeGCS {
			return fmt.Errorf("objectstore: parquet format is not supported for gcs yet")
		}
	default:
		return fmt.Errorf("objectstore: unsupported format %q", format)
	}
	return nil
}

// validateAzureAuth is the static part of the Azure constructor's checks: exactly one of connection_string
// and endpoint selects the authentication mode, a connection string parses (the SDK parses it without
// any network call), and an endpoint is an absolute http(s) URL. Reachability is left to the probe.
func (c *Config) validateAzureAuth() error {
	switch {
	case c.ConnectionString != nil && c.Endpoint != nil:
		return fmt.Errorf("objectstore: azure connection_string and endpoint are mutually exclusive")
	case c.ConnectionString != nil:
		connectionString := strings.TrimSpace(c.ConnectionString.GetValue())
		if connectionString == "" {
			return fmt.Errorf("objectstore: azure connection_string must resolve to a non-empty value")
		}
		if _, err := azblob.NewClientFromConnectionString(connectionString, nil); err != nil {
			return fmt.Errorf("objectstore: azure connection_string is invalid: %w", err)
		}
	case c.Endpoint != nil:
		endpoint := strings.TrimSpace(c.Endpoint.GetValue())
		if endpoint == "" {
			return fmt.Errorf("objectstore: azure endpoint must resolve to a non-empty Blob service URL when using DefaultAzureCredential")
		}
		if u, err := url.Parse(endpoint); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("objectstore: azure endpoint %q must be an absolute Blob service URL such as https://account.blob.core.windows.net", endpoint)
		}
	default:
		return fmt.Errorf("objectstore: azure needs connection_string, or endpoint for DefaultAzureCredential")
	}
	return nil
}

// NewObjectStore creates the appropriate ObjectStore implementation based on config type.
func NewObjectStore(ctx context.Context, cfg *Config, logger schemas.Logger) (ObjectStore, error) {
	if cfg == nil {
		return nil, fmt.Errorf("objectstore: config is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	switch cfg.Type {
	case StoreTypeS3:
		return NewS3ObjectStore(ctx, cfg, logger)
	case StoreTypeGCS:
		return NewGCSObjectStore(ctx, cfg, logger)
	case StoreTypeR2:
		return NewR2ObjectStore(ctx, cfg, logger)
	case StoreTypeAzure:
		return NewAzureObjectStore(ctx, cfg, logger)
	default:
		return nil, fmt.Errorf("objectstore: unsupported type %q", cfg.Type)
	}
}
