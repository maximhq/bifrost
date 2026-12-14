package objectstore

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/maximhq/bifrost/core/schemas"
)

// r2MaxObjectBytes is the largest object the R2 backend writes or reads,
// applied separately to the stored body and to the uncompressed payload. Put
// rejects larger payloads so every object it stores stays readable by Get. It
// equals the hybrid log store's upload queue budget
// (defaultMaxUploadQueueBytes in framework/logstore), the largest single
// payload that path enqueues.
const r2MaxObjectBytes int64 = 1 << 30 // 1 GiB

// errR2ObjectTooLarge reports an object that exceeds r2MaxObjectBytes.
var errR2ObjectTooLarge = errors.New("object exceeds the r2 size limit")

// R2ObjectStore implements ObjectStore using Cloudflare R2's S3-compatible API.
// It owns its client and operations independently of the S3 backend.
type R2ObjectStore struct {
	client   *s3.Client
	bucket   string
	compress bool
	logger   schemas.Logger
	// maxObjectBytes overrides r2MaxObjectBytes when positive.
	maxObjectBytes int64
}

// NewR2ObjectStore creates an R2 object store with R2-compatible request settings.
func NewR2ObjectStore(ctx context.Context, cfg *Config, logger schemas.Logger) (*R2ObjectStore, error) {
	if cfg == nil {
		return nil, fmt.Errorf("objectstore: config is nil")
	}
	if cfg.Bucket.GetValue() == "" {
		return nil, fmt.Errorf("objectstore: r2 bucket is required")
	}
	if cfg.Endpoint == nil || cfg.Endpoint.GetValue() == "" {
		return nil, fmt.Errorf("objectstore: r2 endpoint is required")
	}
	endpoint := cfg.Endpoint.GetValue()
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || parsed.Scheme != "https" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("objectstore: r2 endpoint must be an HTTPS URL without credentials, query, or fragment")
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return nil, fmt.Errorf("objectstore: r2 endpoint must not include a path (got %q); remove the bucket name from the URL and set it in bucket instead", parsed.Path)
	}
	if cfg.AccessKeyID == nil || cfg.SecretAccessKey == nil || cfg.AccessKeyID.GetValue() == "" || cfg.SecretAccessKey.GetValue() == "" {
		return nil, fmt.Errorf("objectstore: r2 access_key_id and secret_access_key must resolve to non-empty values")
	}
	if cfg.RoleARN != nil && cfg.RoleARN.GetValue() != "" {
		return nil, fmt.Errorf("objectstore: r2 does not support role_arn")
	}
	region := "auto"
	if cfg.Region != nil && cfg.Region.GetValue() != "" {
		region = cfg.Region.GetValue()
	}
	sessionToken := ""
	if cfg.SessionToken != nil {
		sessionToken = cfg.SessionToken.GetValue()
	}
	client := s3.New(s3.Options{
		Region:       region,
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKeyID.GetValue(), cfg.SecretAccessKey.GetValue(), sessionToken),
		UsePathStyle: cfg.ForcePathStyle,
		// Optional checksum trailers can cause SignatureDoesNotMatch for gzip
		// uploads to R2. Required checksums (e.g. DeleteObjects) are retained.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
	})
	return &R2ObjectStore{client: client, bucket: cfg.Bucket.GetValue(), compress: cfg.gzipObjects(), logger: logger}, nil
}

// Put uploads data without tags, which R2 does not support.
// When compression is enabled, data is gzip-compressed before upload.
func (r *R2ObjectStore) Put(ctx context.Context, key string, data []byte, tags map[string]string) error {
	return r.PutWithOptions(ctx, key, data, tags, PutOptions{})
}

// PutWithOptions uploads untagged data with a caller-chosen content type and
// optional gzip bypass for formats such as parquet that compress internally.
func (r *R2ObjectStore) PutWithOptions(ctx context.Context, key string, data []byte, _ map[string]string, opts PutOptions) error {
	gzipBody := r.compress && !opts.SkipCompression
	contentType := opts.ContentType
	if contentType == "" {
		contentType = ContentTypeJSON
	}
	// Reject anything Get would refuse to read back, before the stored object
	// is replaced.
	limit := r.readLimit()
	if size := int64(len(data)); size > limit {
		return fmt.Errorf("objectstore: r2 put object %s: payload size %d bytes: %w", key, size, errR2ObjectTooLarge)
	}
	body := data
	if gzipBody {
		compressed, err := gzipCompress(data)
		if err != nil {
			return fmt.Errorf("objectstore: r2 gzip compress: %w", err)
		}
		body = compressed
	}
	if size := int64(len(body)); size > limit {
		return fmt.Errorf("objectstore: r2 put object %s: stored size %d bytes: %w", key, size, errR2ObjectTooLarge)
	}

	input := &s3.PutObjectInput{
		Bucket:      aws.String(r.bucket),
		Key:         aws.String(key),
		Body:        bytes.NewReader(body),
		ContentType: aws.String(contentType),
	}
	if gzipBody {
		input.ContentEncoding = aws.String("gzip")
	}

	_, err := r.client.PutObject(ctx, input)
	if err != nil {
		return fmt.Errorf("objectstore: r2 put object %s: %w", key, err)
	}
	return nil
}

// readLimit returns the per-object size limit shared by Put and Get.
func (r *R2ObjectStore) readLimit() int64 {
	if r.maxObjectBytes > 0 {
		return r.maxObjectBytes
	}
	return r2MaxObjectBytes
}

// r2ReadAllLimited reads r fully and fails once it yields more than limit bytes.
// The size is checked before the read error, so output over the limit is
// refused as too large even when the reader also failed.
func r2ReadAllLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return nil, errR2ObjectTooLarge
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

// r2GzipDecompress decompresses gzip data, failing with errR2ObjectTooLarge
// once the output exceeds limit so a small body cannot expand without bound.
func r2GzipDecompress(data []byte, limit int64) ([]byte, error) {
	reader, _ := gzipReaderPool.Get().(*gzip.Reader)
	if reader == nil {
		reader = new(gzip.Reader)
	}
	if err := reader.Reset(bytes.NewReader(data)); err != nil {
		return nil, err
	}
	result, err := r2ReadAllLimited(reader, limit)
	_ = reader.Close()
	if err != nil {
		return nil, err
	}
	gzipReaderPool.Put(reader)
	return result, nil
}

// Get retrieves and decompresses an object by key. The stored body and the
// decompressed payload are each limited to r2MaxObjectBytes.
func (r *R2ObjectStore) Get(ctx context.Context, key string) ([]byte, error) {
	output, err := r.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		var noSuchKey *types.NoSuchKey
		if errors.As(err, &noSuchKey) {
			return nil, fmt.Errorf("objectstore: r2 get object %s: %w", key, ErrNotFound)
		}
		return nil, fmt.Errorf("objectstore: r2 get object %s: %w", key, err)
	}
	defer output.Body.Close()

	limit := r.readLimit()
	if size := aws.ToInt64(output.ContentLength); size > limit {
		return nil, fmt.Errorf("objectstore: r2 get object %s: stored size %d bytes: %w", key, size, errR2ObjectTooLarge)
	}
	body, err := r2ReadAllLimited(output.Body, limit)
	if err != nil {
		return nil, fmt.Errorf("objectstore: r2 read body %s: %w", key, err)
	}

	// Only attempt decompression when the object was stored with gzip encoding.
	if aws.ToString(output.ContentEncoding) == "gzip" {
		decompressed, err := r2GzipDecompress(body, limit)
		if errors.Is(err, errR2ObjectTooLarge) {
			return nil, fmt.Errorf("objectstore: r2 decompress object %s: %w", key, err)
		}
		if err != nil {
			if r.logger != nil {
				r.logger.Warn("objectstore: r2 gzip decompress failed for %s: %v, returning raw bytes", key, err)
			}
			return body, nil
		}
		return decompressed, nil
	}

	return body, nil
}

// Delete removes a single object by key.
func (r *R2ObjectStore) Delete(ctx context.Context, key string) error {
	_, err := r.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(r.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("objectstore: r2 delete object %s: %w", key, err)
	}
	return nil
}

// DeleteBatch removes multiple objects. It uses the S3 DeleteObjects API
// which supports up to 1000 keys per call.
func (r *R2ObjectStore) DeleteBatch(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}

	const maxBatchSize = 1000
	for i := 0; i < len(keys); i += maxBatchSize {
		end := i + maxBatchSize
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[i:end]

		objects := make([]types.ObjectIdentifier, len(batch))
		for j, key := range batch {
			objects[j] = types.ObjectIdentifier{Key: aws.String(key)}
		}

		output, err := r.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(r.bucket),
			Delete: &types.Delete{
				Objects: objects,
				Quiet:   aws.Bool(true),
			},
		})
		if err != nil {
			return fmt.Errorf("objectstore: r2 delete objects batch starting at index %d: %w", i, err)
		}
		if len(output.Errors) > 0 {
			first := output.Errors[0]
			return fmt.Errorf("objectstore: r2 %d objects failed to delete in batch starting at index %d (first: key=%s code=%s message=%s)",
				len(output.Errors), i, aws.ToString(first.Key), aws.ToString(first.Code), aws.ToString(first.Message))
		}
	}
	return nil
}

// ListByPrefix returns all non-empty object keys matching the given prefix.
func (r *R2ObjectStore) ListByPrefix(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	paginator := s3.NewListObjectsV2Paginator(r.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(r.bucket),
		Prefix: aws.String(prefix),
	})

	objects := make([]ObjectInfo, 0)
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("objectstore: r2 list objects with prefix %s: %w", prefix, err)
		}
		for _, object := range page.Contents {
			key := aws.ToString(object.Key)
			if key != "" {
				info := ObjectInfo{Key: key}
				if object.LastModified != nil {
					info.LastModified = *object.LastModified
				}
				objects = append(objects, info)
			}
		}
	}

	return objects, nil
}

// Ping checks connectivity by performing a HeadBucket call.
func (r *R2ObjectStore) Ping(ctx context.Context) error {
	_, err := r.client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(r.bucket),
	})
	if err != nil {
		return fmt.Errorf("objectstore: r2 head bucket %s: %w", r.bucket, err)
	}
	return nil
}

// Close is a no-op; the SDK manages the HTTP connection pool.
func (r *R2ObjectStore) Close() error {
	return nil
}
