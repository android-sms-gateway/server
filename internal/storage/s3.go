package storage

import (
	"fmt"
	"net/url"
	"strconv"

	"github.com/minio/minio-go/v7/pkg/credentials"
)

// parsedS3 holds the s3 backend settings the URL encodes. Creds is always
// non-nil for a parsed s3 URL: static from the URL when the credential
// query parameters are present, otherwise the minio-go environment
// providers - this package never reads the environment itself.
type parsedS3 struct {
	bucket         string
	endpoint       string
	region         string
	forcePathStyle bool
	creds          *credentials.Credentials
}

// newS3 validates the s3 URL grammar, then reports that the backend is not
// implemented yet: the driver body lands in T3, which replaces the stub
// below with the minio-backed constructor.
func newS3(raw string) (Store, error) {
	if _, err := parseS3(raw); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf(
		"%w: %q (only %q is implemented)",
		ErrUnsupportedDriver,
		DriverS3,
		DriverFS,
	)
}

// parseS3 validates the s3 URL grammar and returns the settings the s3
// backend needs: the host is the bucket, the query carries the endpoint,
// region, force_path_style and the optional credential pair. Errors never
// embed the raw URL: URL parse failures echo their input back, so they are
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
		endpoint:       q.Get("endpoint"),
		region:         q.Get("region"),
		forcePathStyle: forcePathStyle,
		creds:          creds,
	}, nil
}
