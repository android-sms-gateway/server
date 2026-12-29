package storage

import (
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Settings is the s3 URL parse result exposed to external tests through
// this white-box file.
type S3Settings struct {
	Bucket         string
	Prefix         string
	Endpoint       string
	Region         string
	ForcePathStyle bool
	Creds          *credentials.Credentials
}

// S3ClientOptions is the pure options-builder result exposed to external
// tests: everything minio.New needs to build a client without network I/O.
type S3ClientOptions struct {
	Endpoint string
	Secure   bool
	Region   string
	Lookup   minio.BucketLookupType
	Creds    *credentials.Credentials
}

// ParseS3URL exposes the s3 URL grammar so external tests can pin the
// bucket/query shapes, the credential-provider choice and the redaction of
// secrets from error text.
func ParseS3URL(raw string) (S3Settings, error) {
	parsed, err := parseS3(raw)
	if err != nil {
		return S3Settings{}, err
	}
	return S3Settings{
		Bucket:         parsed.bucket,
		Prefix:         parsed.prefix,
		Endpoint:       parsed.endpoint,
		Region:         parsed.region,
		ForcePathStyle: parsed.forcePathStyle,
		Creds:          parsed.creds,
	}, nil
}

// BuildS3Options exposes the pure s3 URL -> client-options builder so
// external tests can pin every branch (endpoint default, TLS derivation,
// region, bucket lookup, credential pass-through) without network access.
func BuildS3Options(raw string) (S3ClientOptions, error) {
	parsed, err := parseS3(raw)
	if err != nil {
		return S3ClientOptions{}, err
	}
	opts := buildS3Options(parsed)
	return S3ClientOptions{
		Endpoint: opts.endpoint,
		Secure:   opts.secure,
		Region:   opts.region,
		Lookup:   opts.lookup,
		Creds:    opts.creds,
	}, nil
}

// MapS3Error exposes the minio-go error mapping so external tests can pin
// the Store contract against synthetic error values: a missing key becomes
// ErrNotFound, everything else stays a plain wrapped error.
func MapS3Error(err error, op, key string) error {
	return mapS3Error(err, op, key)
}

// Root exposes the directory NewFS resolved from a blob-store URL so
// external tests can pin the file URL grammar.
func (s *FS) Root() string {
	return s.root
}

// NewS3 exposes the s3 backend constructor so external tests can pin the
// grammar-first construction contract: a valid s3 URL yields a store with
// no network I/O, a malformed one yields ErrInvalidConfig.
func NewS3(raw string) (Store, error) {
	return newS3(raw)
}
