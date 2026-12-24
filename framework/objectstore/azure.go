package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
)

// AzureObjectStore implements ObjectStore using an existing Azure Blob container.
// Client authentication is resolved once, not on each object operation.
type AzureObjectStore struct {
	client    *azblob.Client
	container string
	compress  bool
}

var (
	_ ObjectStore   = (*AzureObjectStore)(nil)
	_ OptionsPutter = (*AzureObjectStore)(nil)
)

// AzureServiceURL returns the Blob service URL a connection string selects,
// which is what names the storage account. It is parsed locally, with no
// network call.
func AzureServiceURL(connectionString string) (string, error) {
	client, err := azblob.NewClientFromConnectionString(strings.TrimSpace(connectionString), nil)
	if err != nil {
		return "", err
	}
	return client.URL(), nil
}

// NewAzureObjectStore uses an explicit connection string or the default Azure
// credential chain with a Blob service endpoint. It never creates containers.
func NewAzureObjectStore(_ context.Context, cfg *Config, _ schemas.Logger) (*AzureObjectStore, error) {
	if cfg == nil {
		return nil, fmt.Errorf("objectstore: config is nil")
	}
	container := strings.TrimSpace(cfg.Bucket.GetValue())
	if container == "" {
		return nil, fmt.Errorf("objectstore: azure container (bucket) is required")
	}
	if err := cfg.validateAzureAuth(); err != nil {
		return nil, err
	}

	var client *azblob.Client
	var err error
	if cfg.ConnectionString != nil {
		client, err = azblob.NewClientFromConnectionString(strings.TrimSpace(cfg.ConnectionString.GetValue()), nil)
	} else {
		credential, credentialErr := azidentity.NewDefaultAzureCredential(nil)
		if credentialErr != nil {
			return nil, fmt.Errorf("objectstore: create azure default credential: %w", credentialErr)
		}
		client, err = azblob.NewClient(strings.TrimSpace(cfg.Endpoint.GetValue()), credential, nil)
	}
	if err != nil {
		return nil, fmt.Errorf("objectstore: create azure client: %w", err)
	}
	return &AzureObjectStore{client: client, container: container, compress: cfg.gzipObjects()}, nil
}

// Put uploads a block blob, overwriting any object at the same key.
func (a *AzureObjectStore) Put(ctx context.Context, key string, data []byte, tags map[string]string) error {
	return a.PutWithOptions(ctx, key, data, tags, PutOptions{})
}

// PutWithOptions preserves per-object content types and can bypass whole-object
// gzip for Parquet, whose compression is internal to its pages.
func (a *AzureObjectStore) PutWithOptions(ctx context.Context, key string, data []byte, tags map[string]string, opts PutOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	contentType := opts.ContentType
	if contentType == "" {
		contentType = ContentTypeJSON
	}
	headers := &blob.HTTPHeaders{BlobContentType: &contentType}
	body := data
	if a.compress && !opts.SkipCompression {
		var err error
		body, err = gzipCompress(data)
		if err != nil {
			return fmt.Errorf("objectstore: gzip compress: %w", err)
		}
		encoding := "gzip"
		headers.BlobContentEncoding = &encoding
	}
	_, err := a.client.UploadBuffer(ctx, a.container, key, body, &azblob.UploadBufferOptions{
		HTTPHeaders: headers,
		Metadata:    azureMetadata(tags),
	})
	if err != nil {
		return fmt.Errorf("objectstore: azure put %s: %w", key, err)
	}
	return nil
}

// Get decompresses only objects whose response still declares gzip encoding.
func (a *AzureObjectStore) Get(ctx context.Context, key string) ([]byte, error) {
	response, err := a.client.DownloadStream(ctx, a.container, key, nil)
	if err != nil {
		if bloberror.HasCode(err, bloberror.BlobNotFound) {
			return nil, fmt.Errorf("objectstore: azure get %s: %w", key, ErrNotFound)
		}
		return nil, fmt.Errorf("objectstore: azure get %s: %w", key, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("objectstore: azure read body %s: %w", key, err)
	}
	// Go's HTTP transport removes Content-Encoding when it transparently
	// decompresses a response, so ContentEncoding is nil in that case.
	if response.ContentEncoding != nil && strings.EqualFold(*response.ContentEncoding, "gzip") {
		body, err = gzipDecompress(body)
		if err != nil {
			return nil, fmt.Errorf("objectstore: azure gzip decompress %s: %w", key, err)
		}
	}
	return body, nil
}

// ListByPrefix follows all service continuation markers and preserves timestamps.
func (a *AzureObjectStore) ListByPrefix(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	pager := a.client.NewListBlobsFlatPager(a.container, &azblob.ListBlobsFlatOptions{Prefix: &prefix})
	objects := make([]ObjectInfo, 0)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("objectstore: azure list prefix %s: %w", prefix, err)
		}
		if page.Segment == nil {
			continue
		}
		for _, item := range page.Segment.BlobItems {
			if item == nil || item.Name == nil || *item.Name == "" {
				continue
			}
			info := ObjectInfo{Key: *item.Name}
			if item.Properties != nil && item.Properties.LastModified != nil {
				info.LastModified = *item.Properties.LastModified
			}
			objects = append(objects, info)
		}
	}
	return objects, nil
}

// Delete is idempotent for missing blobs, but not missing containers.
func (a *AzureObjectStore) Delete(ctx context.Context, key string) error {
	_, err := a.client.DeleteBlob(ctx, a.container, key, nil)
	if err != nil && !bloberror.HasCode(err, bloberror.BlobNotFound) {
		return fmt.Errorf("objectstore: azure delete %s: %w", key, err)
	}
	return nil
}

// DeleteBatch uses individual deletes, like GCS, avoiding a separate batch
// authorization path. All keys are attempted and failures are aggregated.
func (a *AzureObjectStore) DeleteBatch(ctx context.Context, keys []string) error {
	var errs []error
	for _, key := range keys {
		if err := a.Delete(ctx, key); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Ping proves upload and delete access without provisioning a container.
func (a *AzureObjectStore) Ping(ctx context.Context) error {
	key := "__bifrost_ping__/" + uuid.NewString()
	if err := a.PutWithOptions(ctx, key, []byte("ping"), nil, PutOptions{SkipCompression: true}); err != nil {
		return fmt.Errorf("objectstore: azure ping write: %w", err)
	}
	if err := a.Delete(ctx, key); err != nil {
		return fmt.Errorf("objectstore: azure ping cleanup: %w", err)
	}
	return nil
}

// Close is a no-op; the Azure SDK client has no resources requiring closure.
func (a *AzureObjectStore) Close() error {
	return nil
}

// azureMetadataLimit is the most bytes of metadata names and values Azure accepts on one blob (8 KiB).
const azureMetadataLimit = 8 * 1024

// azureMetadata turns tags into blob metadata. Metadata avoids index-tag permissions and character
// restrictions; values are query-escaped because HTTP header values must be ASCII. Azure compares names
// case-insensitively and rejects duplicates, so when two keys map to the same name the key sorting first is
// kept and the others are dropped. Azure also caps the metadata of one blob at azureMetadataLimit, which
// escaped non-ASCII values can reach well within the per-tag limits, so a tag that does not fit the remaining
// budget is dropped and the walk goes on in key order, rather than failing the upload and leaving the row
// without its payload. The same tags are dropped on every object with the same tag set.
func azureMetadata(tags map[string]string) map[string]*string {
	if len(tags) == 0 {
		return nil
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	metadata := make(map[string]*string, len(tags))
	used := make(map[string]struct{}, len(tags))
	size := 0
	for _, k := range keys {
		name := azureMetadataName(k)
		folded := strings.ToLower(name)
		if _, dup := used[folded]; dup {
			continue
		}
		used[folded] = struct{}{}
		encoded := url.QueryEscape(tags[k])
		if size+len(name)+len(encoded) > azureMetadataLimit {
			continue
		}
		size += len(name) + len(encoded)
		metadata[name] = &encoded
	}
	return metadata
}

// AzureMetadataName is the metadata name an Azure store writes a tag key under. Azure compares names case-insensitively.
func AzureMetadataName(key string) string {
	return azureMetadataName(key)
}

// azureMetadataName turns a tag key into a valid Azure metadata name (a C# identifier).
func azureMetadataName(key string) string {
	if key == "" {
		return "_"
	}
	var b strings.Builder
	for i, r := range key {
		switch {
		case r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			if i == 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}
