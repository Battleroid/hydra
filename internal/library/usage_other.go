//go:build !unix

package library

// Usage is a no-op where statfs is unavailable (Windows dev builds).
func (f *FS) Usage() (used, free int64, err error) { return 0, 0, nil }
