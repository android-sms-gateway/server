package storage

import "github.com/minio/minio-go/v7/pkg/credentials"

// S3Settings is the s3 URL parse result exposed to external tests through
// this white-box file.
type S3Settings struct {
	Bucket         string
	Endpoint       string
	Region         string
	ForcePathStyle bool
	Creds          *credentials.Credentials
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
		Endpoint:       parsed.endpoint,
		Region:         parsed.region,
		ForcePathStyle: parsed.forcePathStyle,
		Creds:          parsed.creds,
	}, nil
}

// Root exposes the directory NewFS resolved from a blob-store URL so
// external tests can pin the file URL grammar.
func (s *FS) Root() string {
	return s.root
}

// NewS3 exposes the s3 backend constructor so external tests can pin the
// grammar-first not-implemented contract: a valid s3 URL yields
// ErrUnsupportedDriver with a nil store, a malformed one yields
// ErrInvalidConfig.
func NewS3(raw string) (Store, error) {
	return newS3(raw)
}
