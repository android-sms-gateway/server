package storage

import "errors"

// ErrInvalidConfig is returned when the blob-store URL cannot select a
// backend this package knows how to configure.
var ErrInvalidConfig = errors.New("invalid storage config")

// Config holds the blob-store settings constructors need. Source names live
// only in the config package; this type describes what each setting does.
type Config struct {
	// URL locates the blob store: file://<dir> for a directory (the path
	// after file:// is used verbatim, relative or absolute), or
	// s3://<bucket>[/<prefix>]?<query> for an S3-compatible bucket where
	// the host is the bucket, the optional path is a key prefix every
	// object is stored under, and the query carries region, endpoint,
	// force_path_style and the optional
	// access_key_id/secret_access_key credential. An empty URL leaves
	// external storage unconfigured: every attachment payload stays
	// inline in the database.
	URL string
}
