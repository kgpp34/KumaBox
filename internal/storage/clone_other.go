//go:build !linux

package storage

// CloneFile falls back to sparse copying on platforms without Linux reflinks.
func CloneFile(destination, source string) error { return CopySparse(destination, source) }

// CloneFileNoSync falls back to an unsynced sparse copy on non-Linux hosts.
func CloneFileNoSync(destination, source string) error { return CopySparseNoSync(destination, source) }
