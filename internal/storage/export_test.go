package storage

import "github.com/minio/minio-go/v7/pkg/credentials"

// ParsedConfig is the URL parse result exposed to external tests through
// this white-box file.
type ParsedConfig struct {
	Driver         Driver
	Root           string
	Bucket         string
	Endpoint       string
	Region         string
	ForcePathStyle bool
	Creds          *credentials.Credentials
}

// ParseConfigURL exposes the blob-store URL parser so external tests can
// pin the file/s3 shapes, the credential-provider choice and the
// redaction of secrets from error text.
func ParseConfigURL(raw string) (ParsedConfig, error) {
	parsed, err := parse(raw)
	if err != nil {
		return ParsedConfig{}, err
	}
	out := ParsedConfig{
		Driver: parsed.driver,
		Root:   parsed.root,
	}
	if parsed.s3 != nil {
		out.Bucket = parsed.s3.bucket
		out.Endpoint = parsed.s3.endpoint
		out.Region = parsed.s3.region
		out.ForcePathStyle = parsed.s3.forcePathStyle
		out.Creds = parsed.s3.creds
	}
	return out, nil
}
