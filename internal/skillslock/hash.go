// Package skillslock reads, writes, and verifies the lockfiles of the
// vercel-labs/skills CLI: the global .skill-lock.json (version 3) and the
// project skills-lock.json (version 2), including its content hash.
package skillslock

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// HashedFile is one file that takes part in a skill content hash.
type HashedFile struct {
	// Path is relative to the skill folder and "/"-separated.
	Path    string
	Content []byte
}

const excludedFileName = "metadata.json"

var excludedDirNames = []string{".git", "__pycache__", "__pypackages__"}

func isExcluded(name string, isDir bool) bool {
	return name == excludedFileName || (isDir && slices.Contains(excludedDirNames, name))
}

// IsExcludedPath reports whether a file path relative to the skill folder is
// left out of the installed skill and its content hash.
func IsExcludedPath(relPath string) bool {
	parts := strings.FieldsFunc(relPath, func(r rune) bool { return r == '/' || r == '\\' })
	for i, part := range parts {
		if isExcluded(part, i < len(parts)-1) {
			return true
		}
	}
	return false
}

// NormalizeLineEndings turns CRLF into LF in text files. Content with a NUL
// byte is binary and is returned unchanged.
func NormalizeLineEndings(content []byte) []byte {
	if bytes.IndexByte(content, 0) >= 0 || !bytes.Contains(content, []byte("\r\n")) {
		return content
	}
	return bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
}

// HashSkillFiles hashes files sorted by the UTF-8 bytes of their paths, each
// framed as "path NUL length NUL content". The input is not modified.
func HashSkillFiles(files []HashedFile) string {
	entries := make([]HashedFile, len(files))
	for i, file := range files {
		entries[i] = HashedFile{
			Path:    strings.ReplaceAll(file.Path, `\`, "/"),
			Content: NormalizeLineEndings(file.Content),
		}
	}
	slices.SortFunc(entries, func(a, b HashedFile) int { return strings.Compare(a.Path, b.Path) })

	hash := sha256.New()
	for _, entry := range entries {
		hash.Write([]byte(entry.Path + "\x00" + strconv.Itoa(len(entry.Content)) + "\x00"))
		hash.Write(entry.Content)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// ComputeSkillFolderHash hashes the files the installer would write for the
// skill folder at skillDir. Excluded names are skipped, links count as the
// content they point to, and links that are broken, cyclic, leave rootLimit, or
// enter a .git folder are left out. An empty rootLimit means skillDir itself.
func ComputeSkillFolderHash(skillDir, rootLimit string) (string, error) {
	realDir, root, err := resolveSkillDir(skillDir, rootLimit)
	if err != nil {
		return "", fmt.Errorf("hash skill folder %s: %w", skillDir, err)
	}
	collector := folderCollector{root: root}
	if err := collector.walk(realDir, "", nil); err != nil {
		return "", fmt.Errorf("hash skill folder %s: %w", skillDir, err)
	}
	return HashSkillFiles(collector.files), nil
}

// ComputeSkillFileHash hashes a single skill entry file, defaulting to
// SKILL.md, with the same framing as the folder hash.
func ComputeSkillFileHash(skillDir, skillFileName string) (string, error) {
	if skillFileName == "" {
		skillFileName = "SKILL.md"
	}
	fail := func(err error) (string, error) {
		return "", fmt.Errorf("hash skill file %s in %s: %w", skillFileName, skillDir, err)
	}
	if !filepath.IsLocal(skillFileName) {
		return fail(fmt.Errorf("path leaves the skill folder"))
	}
	realDir, root, err := resolveSkillDir(skillDir, "")
	if err != nil {
		return fail(err)
	}
	target, err := resolveReal(filepath.Join(realDir, skillFileName))
	if err != nil {
		return fail(err)
	}
	if !allowedLinkTarget(root, target) {
		return fail(fmt.Errorf("link target is outside the skill folder or inside .git"))
	}
	content, err := os.ReadFile(target)
	if err != nil {
		return fail(err)
	}
	return HashSkillFiles([]HashedFile{{Path: skillFileName, Content: content}}), nil
}

func resolveSkillDir(skillDir, rootLimit string) (string, os.FileInfo, error) {
	realDir, err := resolveReal(skillDir)
	if err != nil {
		return "", nil, err
	}
	realRoot := realDir
	if rootLimit != "" {
		if realRoot, err = resolveReal(rootLimit); err != nil {
			return "", nil, err
		}
	}
	root, err := os.Stat(realRoot)
	if err != nil {
		return "", nil, err
	}
	return realDir, root, nil
}

type folderCollector struct {
	root  os.FileInfo
	files []HashedFile
}

// walk collects the files of realDir, a path without links. ancestors holds the
// directories on the active branch, which is what makes a link cyclic.
func (c *folderCollector) walk(realDir, prefix string, ancestors []os.FileInfo) error {
	info, err := os.Stat(realDir)
	if err != nil {
		return err
	}
	for _, ancestor := range ancestors {
		if os.SameFile(ancestor, info) {
			return nil
		}
	}
	branch := append(slices.Clip(ancestors), info)

	entries, err := os.ReadDir(realDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if isExcluded(name, entry.IsDir()) {
			continue
		}
		path := filepath.Join(realDir, name)
		isDir, isFile := entry.IsDir(), entry.Type().IsRegular()

		if entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			target := path
			if _, err := os.Readlink(path); err == nil {
				if target, err = resolveReal(path); err != nil || !allowedLinkTarget(c.root, target) {
					continue
				}
			}
			targetInfo, err := os.Stat(target)
			if err != nil {
				continue
			}
			path = target
			isDir, isFile = targetInfo.IsDir(), !targetInfo.IsDir() && targetInfo.Mode()&os.ModeType&^os.ModeIrregular == 0
			if isDir && isExcluded(name, true) {
				continue
			}
		}

		switch {
		case isDir:
			if err := c.walk(path, prefix+name+"/", branch); err != nil {
				return err
			}
		case isFile:
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			c.files = append(c.files, HashedFile{Path: prefix + name, Content: content})
		}
	}
	return nil
}
