package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/fxckcode/lazyskill/internal/skillslock"
)

func scopedSymlink(root *os.Root, target, path string) error {
	return withPinnedParent(root, path, func(full string) error {
		err := os.Symlink(target, full)
		if err != nil && !errors.Is(err, os.ErrExist) {
			if _, statErr := os.Lstat(full); statErr == nil {
				return &os.LinkError{Op: "symlink", Old: target, New: full, Err: os.ErrExist}
			}
		}
		return err
	})
}

func scopedRemoveLink(root *os.Root, path string) error {
	return withPinnedParent(root, path, func(path string) error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if _, isLink, err := skillslock.ReadLinkIfLink(info, path); err != nil {
			return err
		} else if !isLink {
			return fmt.Errorf("not a symlink: %s", path)
		}
		return os.Remove(path)
	})
}

func withPinnedParent(root *os.Root, path string, run func(string) error) error {
	if !filepath.IsLocal(path) || path == "." {
		return fmt.Errorf("path is outside the scoped root: %s", path)
	}
	scoped, err := root.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	full := filepath.Join(root.Name(), path)
	var parents []string
	for dir := filepath.Dir(full); ; dir = filepath.Dir(dir) {
		parents = append(parents, dir)
		if filepath.Dir(dir) == dir {
			break
		}
	}
	// Pin each path component against rename and reparse-point changes until the operation completes.
	for i := len(parents) - 1; i >= 0; i-- {
		dir := parents[i]
		name, err := syscall.UTF16PtrFromString(dir)
		if err != nil {
			return err
		}
		handle, err := syscall.CreateFile(name, syscall.GENERIC_READ, syscall.FILE_SHARE_READ,
			nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err != nil {
			return &os.PathError{Op: "pin directory", Path: dir, Err: err}
		}
		defer syscall.CloseHandle(handle)
		var info syscall.ByHandleFileInformation
		if err := syscall.GetFileInformationByHandle(handle, &info); err != nil {
			return err
		}
		if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 || info.FileAttributes&syscall.FILE_ATTRIBUTE_DIRECTORY == 0 {
			return fmt.Errorf("unsafe symlink parent: %s", dir)
		}
	}
	actual, err := os.Stat(filepath.Dir(full))
	if err != nil {
		return err
	}
	if !os.SameFile(scoped, actual) {
		return fmt.Errorf("scoped symlink parent changed: %s", full)
	}
	return run(full)
}

const errPrivilegeNotHeld syscall.Errno = 1314

func IsSymlinkPrivilegeError(err error) bool { return errors.Is(err, errPrivilegeNotHeld) }

func probeSymlinkSupport() error {
	tmp, err := os.MkdirTemp("", "lazyskill-symlink-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	target := filepath.Join(tmp, "target")
	if err := os.WriteFile(target, []byte("probe"), 0600); err != nil {
		return err
	}
	return os.Symlink(target, filepath.Join(tmp, "link"))
}
