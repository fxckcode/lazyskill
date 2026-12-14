//go:build !windows

package store

import "os"

func scopedSymlink(root *os.Root, target, path string) error {
	return root.Symlink(target, path)
}

func scopedRemoveLink(root *os.Root, path string) error {
	return root.Remove(path)
}

func IsSymlinkPrivilegeError(err error) bool { return false }
func probeSymlinkSupport() error             { return nil }
