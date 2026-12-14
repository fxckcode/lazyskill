package skillslock

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const maxLinkHops = 255

// ResolveReal returns the absolute path of an existing file with every symlink
// and Windows junction resolved, spelled as filepath.EvalSymlinks would.
func ResolveReal(path string) (string, error) {
	resolved, err := resolveReal(path)
	if err != nil {
		return "", err
	}
	// The path has no links left, so this only normalizes letter case and short
	// names, which callers compare as strings.
	if spelled, err := filepath.EvalSymlinks(resolved); err == nil {
		return spelled, nil
	}
	return resolved, nil
}

// ReadLinkIfLink reports whether path, described by its os.Lstat result, is a
// symlink or a Windows junction, and returns the link target. Go reports
// junctions as irregular files rather than symlinks. The target may be missing.
func ReadLinkIfLink(info os.FileInfo, path string) (target string, isLink bool, err error) {
	if info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
		return "", false, nil
	}
	target, err = os.Readlink(path)
	if err != nil {
		// Irregular entries that are not links, such as cloud placeholders.
		if info.Mode()&os.ModeSymlink == 0 {
			return "", false, nil
		}
		return "", true, err
	}
	return target, true, nil
}

// resolveReal returns the absolute path of an existing file with every symlink
// resolved. Unlike filepath.EvalSymlinks it also follows Windows junctions,
// which the skills CLI uses to link installed skills.
func resolveReal(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	volume := filepath.VolumeName(abs)
	current := volume + string(filepath.Separator)
	pending := splitPath(abs[len(volume):])
	hops := 0

	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case ".":
			continue
		case "..":
			current = filepath.Dir(current)
			continue
		}

		next := filepath.Join(current, part)
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		target, isLink, err := ReadLinkIfLink(info, next)
		if err != nil {
			return "", err
		}
		if !isLink {
			current = next
			continue
		}
		if hops++; hops > maxLinkHops {
			return "", fmt.Errorf("resolve %s: too many levels of symbolic links", path)
		}
		switch {
		case filepath.IsAbs(target):
			volume = filepath.VolumeName(target)
			current = volume + string(filepath.Separator)
			target = target[len(volume):]
		case target != "" && os.IsPathSeparator(target[0]):
			current = filepath.VolumeName(current) + string(filepath.Separator)
		}
		pending = append(splitPath(target), pending...)
	}
	return current, nil
}

func splitPath(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool {
		return r < 0x80 && os.IsPathSeparator(uint8(r))
	})
}

// allowedLinkTarget reports whether a resolved target is the root itself or
// lives inside it, outside any .git folder. Directories are compared by file
// identity so that letter case and short names cannot defeat the check.
func allowedLinkTarget(root os.FileInfo, target string) bool {
	insideGit := false
	for current := target; ; {
		info, err := os.Stat(current)
		if err != nil {
			return false
		}
		if os.SameFile(info, root) {
			return !insideGit
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
		if strings.EqualFold(filepath.Base(current), ".git") {
			insideGit = true
		}
		current = parent
	}
}
