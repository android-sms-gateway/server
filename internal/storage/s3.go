package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// defaultS3Endpoint is the AWS S3 API endpoint used when the URL carries
// no endpoint parameter; BucketLookupAuto then resolves virtual-host
// style addressing for it.
const defaultS3Endpoint = "s3.amazonaws.com"

// parsedS3 holds the s3 backend settings the URL encodes. Creds is always
// non-nil for a parsed s3 URL: static from the URL when the credential
// query parameters are present, otherwise the minio-go environment
// providers - this package never reads the environment itself.
type parsedS3 struct {
	bucket         string
	prefix         string
	endpoint       string
	region         string
	forcePathStyle bool
	creds          *credentials.Credentials
}

// s3ClientOptions is the pure result of buildS3Options: everything the
// minio client constructor needs, derived only from the parsed URL and
// never from the network.
type s3ClientOptions struct {
	endpoint string
	secure   bool
	region   string
	lookup   minio.BucketLookupType
	creds    *credentials.Credentials
}

// s3Store is a Store backed by one S3-compatible bucket. prefix is the
// normalized key prefix ("" or "a/b/") every logical key is stored under.
type s3Store struct {
	client *minio.Client
	bucket string
	prefix string
}

// newS3 builds the s3-backed Store from a blob-store URL. Construction
// performs no network I/O: the URL grammar is validated, the client
// options are derived by buildS3Options, and minio.New only assembles
// the client. Errors from client assembly are wrapped and never embed
// the raw URL, so credentials in the query stay out of logs.
func newS3(raw string) (Store, error) {
	parsed, err := parseS3(raw)
	if err != nil {
		return nil, err
	}
	opts := buildS3Options(parsed)
	client, err := minio.New(opts.endpoint, &minio.Options{
		Creds:        opts.creds,
		Secure:       opts.secure,
		Region:       opts.region,
		BucketLookup: opts.lookup,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create s3 store: %w", err)
	}
	return &s3Store{client: client, bucket: parsed.bucket, prefix: parsed.prefix}, nil
}

// Put stores data under key, replacing any existing object.
func (s *s3Store) Put(ctx context.Context, key string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("put canceled: %w", err)
	}
	if err := ValidateKey(key); err != nil {
		return err
	}
	_, err := s.client.PutObject(
		ctx, s.bucket, s.fullKey(key), bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{},
	)
	if err != nil {
		return mapS3Error(err, "put", key)
	}
	return nil
}

// Open returns a reader over the object at key, or ErrNotFound when the
// key is missing. minio-go's GetObject defers its HTTP round-trip to the
// first Read, so the object is stat-ed before it is handed out: that
// extra round-trip buys the synchronous ErrNotFound the Store contract
// requires.
func (s *s3Store) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("open canceled: %w", err)
	}
	if err := ValidateKey(key); err != nil {
		return nil, err
	}
	obj, err := s.client.GetObject(ctx, s.bucket, s.fullKey(key), minio.GetObjectOptions{})
	if err != nil {
		return nil, mapS3Error(err, "open", key)
	}
	_, statErr := obj.Stat()
	if statErr != nil {
		_ = obj.Close()
		return nil, mapS3Error(statErr, "open", key)
	}
	return obj, nil
}

// Delete removes the object at key. S3 delete is idempotent: removing a
// missing key succeeds as a no-op.
func (s *s3Store) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("delete canceled: %w", err)
	}
	if err := ValidateKey(key); err != nil {
		return err
	}
	if err := s.client.RemoveObject(ctx, s.bucket, s.fullKey(key), minio.RemoveObjectOptions{}); err != nil {
		return mapS3Error(err, "delete", key)
	}
	return nil
}

// List streams every object under the store prefix to fn, with the prefix
// stripped so callers see logical keys. minio-go yields results on a
// channel: an error entry ends the listing, and entries already streamed
// stay processed - a partial listing is a valid outcome for callers that
// only act on what they saw. A failing fn aborts and is returned as-is.
// Recursive:true is required: the zero value uses delimiter '/' and only
// yields CommonPrefix placeholders (zero ModTime/Size) instead of the
// nested inbox/{id}/{part} objects. The derived ctx is canceled on every
// return path so minio-go's producer goroutine never blocks on the channel
// send after an early (fn-error) exit.
func (s *s3Store) List(ctx context.Context, fn func(ObjectInfo) error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("list canceled: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	opts := minio.ListObjectsOptions{Recursive: true, Prefix: s.prefix}
	for obj := range s.client.ListObjects(ctx, s.bucket, opts) {
		if obj.Err != nil {
			return fmt.Errorf("s3 list failed: %w", obj.Err)
		}
		if !strings.HasPrefix(obj.Key, s.prefix) {
			continue
		}
		if err := fn(ObjectInfo{
			Key:     strings.TrimPrefix(obj.Key, s.prefix),
			ModTime: obj.LastModified,
			Size:    obj.Size,
		}); err != nil {
			return err
		}
	}
	return nil
}

// Stat returns the size of the object at key, or ErrNotFound when the
// key is missing.
func (s *s3Store) Stat(ctx context.Context, key string) (Stat, error) {
	if err := ctx.Err(); err != nil {
		return Stat{}, fmt.Errorf("stat canceled: %w", err)
	}
	if err := ValidateKey(key); err != nil {
		return Stat{}, err
	}
	info, err := s.client.StatObject(ctx, s.bucket, s.fullKey(key), minio.StatObjectOptions{})
	if err != nil {
		return Stat{}, mapS3Error(err, "stat", key)
	}
	return Stat{Size: info.Size}, nil
}

// fullKey maps a logical storage key to its physical object key under the
// configured prefix. The prefix is normalized to "" or a trailing-slash
// form at parse time, so this is a plain concatenation.
func (s *s3Store) fullKey(key string) string {
	return s.prefix + key
}

// parseS3 validates the s3 URL grammar and returns the settings the s3
// backend needs: the host is the bucket, the path is the key prefix every
// object is stored under, and the query carries the endpoint, region,
// force_path_style and the optional credential pair. Errors never embed
// the raw URL: URL parse failures echo their input back, so they are
// replaced with a fixed message, and validation messages name only the
// offending shape. Scheme selection belongs to NewStore's dispatch; only
// s3-scheme URLs reach this parser in production.
func parseS3(raw string) (*parsedS3, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// url.Error embeds the raw URL; never surface it.
		return nil, fmt.Errorf("%w: malformed url", ErrInvalidConfig)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%w: s3 url requires a bucket host", ErrInvalidConfig)
	}

	prefix, err := parseS3Prefix(u.Path)
	if err != nil {
		return nil, err
	}

	q := u.Query()
	accessKeyID := q.Get("access_key_id")
	secretAccessKey := q.Get("secret_access_key")
	if (accessKeyID == "") != (secretAccessKey == "") {
		return nil, fmt.Errorf(
			"%w: s3 credential query must supply both access key id and secret, or neither",
			ErrInvalidConfig,
		)
	}

	forcePathStyle := false
	if rawForcePathStyle := q.Get("force_path_style"); rawForcePathStyle != "" {
		parsed, parseErr := strconv.ParseBool(rawForcePathStyle)
		if parseErr != nil {
			return nil, fmt.Errorf("%w: force_path_style must be a boolean", ErrInvalidConfig)
		}
		forcePathStyle = parsed
	}

	var creds *credentials.Credentials
	if accessKeyID != "" {
		creds = credentials.NewStaticV4(accessKeyID, secretAccessKey, "")
	} else {
		// Library-native environment fallback: the minio-go providers
		// read their own env vars; this package never does.
		creds = credentials.NewChainCredentials([]credentials.Provider{
			&credentials.EnvAWS{},
			&credentials.EnvMinio{},
		})
	}

	return &parsedS3{
		bucket:         u.Host,
		prefix:         prefix,
		endpoint:       q.Get("endpoint"),
		region:         q.Get("region"),
		forcePathStyle: forcePathStyle,
		creds:          creds,
	}, nil
}

// buildS3Options derives the minio client settings from the parsed URL
// without touching the network: an empty endpoint becomes the AWS
// default, TLS is derived from an explicit http:// scheme (https and
// scheme-less endpoints stay TLS-on), and force_path_style selects
// path-style bucket addressing over the auto (virtual-host) lookup.
func buildS3Options(parsed *parsedS3) s3ClientOptions {
	endpoint := parsed.endpoint
	if endpoint == "" {
		endpoint = defaultS3Endpoint
	}
	lookup := minio.BucketLookupAuto
	if parsed.forcePathStyle {
		lookup = minio.BucketLookupPath
	}
	return s3ClientOptions{
		endpoint: endpoint,
		secure:   !strings.HasPrefix(strings.ToLower(endpoint), "http://"),
		region:   parsed.region,
		lookup:   lookup,
		creds:    parsed.creds,
	}
}

// parseS3Prefix normalizes the s3 URL path into the key prefix objects are
// stored under: "" and "/" mean no prefix, any other path must be a clean
// slash-separated chain (the same rule ValidateKey applies to storage
// keys) and gains a trailing slash, so "key/prefix" and "key/prefix/"
// both normalize to "key/prefix/".
func parseS3Prefix(rawPath string) (string, error) {
	trimmed := strings.Trim(rawPath, "/")
	if trimmed == "" {
		return "", nil
	}
	if err := ValidateKey(trimmed); err != nil {
		return "", fmt.Errorf("%w: s3 url path must be a clean key prefix", ErrInvalidConfig)
	}
	return trimmed + "/", nil
}

// mapS3Error translates a minio-go failure into the Store contract. A
// missing key (HTTP 404 / NoSuchKey) becomes ErrNotFound so callers can
// [errors.Is] it; a missing bucket stays a plain wrapped error because it
// is a configuration fault and must surface as a 5xx, never a clean 404.
// Caveat: minio-go classifies a body-less HEAD 404 by object name, so on
// Stat/Open a missing bucket is only told apart when the server reports
// it (MinIO's x-minio-error-code header, the XML body of a non-HEAD
// request such as Put, or the bucket location probe when no region is
// configured).
func mapS3Error(err error, op, key string) error {
	if err == nil {
		return nil
	}
	resp := minio.ToErrorResponse(err)
	if resp.StatusCode == http.StatusNotFound && resp.Code == minio.NoSuchKey {
		return fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return fmt.Errorf("s3 %s failed: %w", op, err)
}
