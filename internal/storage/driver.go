package storage

// Driver selects which blob store backend a [Config] describes.
type Driver string

const (
	// DriverFS names the filesystem blob store backend.
	DriverFS Driver = "file"
	// DriverS3 names the S3-compatible blob store backend.
	DriverS3 Driver = "s3"
)
