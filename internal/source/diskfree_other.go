//go:build !windows

package source

// freeSpace is not known off Windows.
func freeSpace(dir string) (int64, error) { return -1, nil }
