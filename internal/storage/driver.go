package storage

import "errors"

// Driver selects which blob store backend a [Config] describes.
type Driver string

const (
	// DriverFS names the filesystem blob store backend.
	DriverFS Driver = "fs"
	// DriverS3 names the S3-compatible blob store backend.
	DriverS3 Driver = "s3"
)

// ErrUnsupportedDriver is returned when the configured blob store backend has
// no implementation yet.
var ErrUnsupportedDriver = errors.New("unsupported blob store driver")
