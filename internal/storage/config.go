package storage

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/minio/minio-go/v7/pkg/credentials"
)

// ErrInvalidConfig is returned when the blob-store URL cannot select a
// backend this package knows how to configure.
var ErrInvalidConfig = errors.New("invalid storage config")

// Config holds the blob-store settings constructors need. Source names live
// only in the config package; this type describes what each setting does.
type Config struct {
	// URL locates the blob store: file://<dir> for a directory (the path
	// after file:// is used verbatim, relative or absolute), or
	// s3://<bucket>?<query> for an S3-compatible bucket where the host is
	// the bucket and the query carries region, endpoint, force_path_style
	// and the optional access_key_id/secret_access_key credential.
	URL string
}

// parsedConfig is the internal result of parsing Config.URL: the typed
// driver the scheme names plus the backend settings that scheme carries.
// The driver enum survives only as this parse result.
type parsedConfig struct {
	driver Driver
	root   string
	// s3 holds the s3 backend settings; it is nil unless the scheme is s3.
	s3 *parsedS3
}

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

// parse splits the blob-store URL into the driver and settings the
// constructors select on. Errors never embed the raw URL: URL parse
// failures echo their input back, so they are replaced with a fixed
// message, and validation messages name only the offending shape.
func parse(raw string) (parsedConfig, error) {
	if raw == "" {
		return parsedConfig{}, fmt.Errorf("%w: url is required", ErrInvalidConfig)
	}

	const filePrefix = "file://"
	if len(raw) >= len(filePrefix) && strings.EqualFold(raw[:len(filePrefix)], filePrefix) {
		root := raw[len(filePrefix):]
		if root == "" {
			return parsedConfig{}, fmt.Errorf(
				"%w: file url requires a directory after %q",
				ErrInvalidConfig,
				filePrefix,
			)
		}
		return parsedConfig{driver: DriverFS, root: root, s3: nil}, nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		// url.Error embeds the raw URL; never surface it.
		return parsedConfig{}, fmt.Errorf("%w: malformed url", ErrInvalidConfig)
	}
	if !strings.EqualFold(u.Scheme, string(DriverS3)) {
		return parsedConfig{}, fmt.Errorf(
			"%w: unknown scheme %q (want %q or %q)",
			ErrInvalidConfig,
			u.Scheme,
			"file",
			DriverS3,
		)
	}
	if u.Host == "" {
		return parsedConfig{}, fmt.Errorf("%w: s3 url requires a bucket host", ErrInvalidConfig)
	}

	q := u.Query()
	accessKeyID := q.Get("access_key_id")
	secretAccessKey := q.Get("secret_access_key")
	if (accessKeyID == "") != (secretAccessKey == "") {
		return parsedConfig{}, fmt.Errorf(
			"%w: s3 credential query must supply both access key id and secret, or neither",
			ErrInvalidConfig,
		)
	}

	forcePathStyle := false
	if rawForcePathStyle := q.Get("force_path_style"); rawForcePathStyle != "" {
		parsed, parseErr := strconv.ParseBool(rawForcePathStyle)
		if parseErr != nil {
			return parsedConfig{}, fmt.Errorf("%w: force_path_style must be a boolean", ErrInvalidConfig)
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

	return parsedConfig{
		driver: DriverS3,
		root:   "",
		s3: &parsedS3{
			bucket:         u.Host,
			endpoint:       q.Get("endpoint"),
			region:         q.Get("region"),
			forcePathStyle: forcePathStyle,
			creds:          creds,
		},
	}, nil
}
