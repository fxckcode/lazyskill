package skillslock

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	localLockVersion       = 2
	legacyLocalLockVersion = 1
	localSourceType        = "local"
	skillFileScope         = "skill-file"
	maxSkillDirName        = 255
)

// LocalLockEntry is one skill of the project lockfile. It has no timestamps so
// that parallel branches produce mergeable diffs.
type LocalLockEntry struct {
	Source            string   `json:"source"`
	SourceURL         string   `json:"sourceUrl,omitzero"`
	Ref               string   `json:"ref,omitzero"`
	Commit            string   `json:"commit,omitzero"`
	SourceType        string   `json:"sourceType"`
	SkillPath         string   `json:"skillPath,omitzero"`
	SkillName         string   `json:"skillName,omitzero"`
	Version           string   `json:"version,omitzero"`
	Via               string   `json:"via,omitzero"`
	ComputedHash      string   `json:"computedHash"`
	ComputedHashScope string   `json:"computedHashScope,omitzero"`
	Subagents         []string `json:"subagents,omitzero"`
	EveHash           string   `json:"eveHash,omitzero"`
	WellKnownDigest   string   `json:"wellKnownDigest,omitzero"`
	InstallMode       string   `json:"installMode,omitzero"`
	// Extra keeps fields this version does not know, so writes do not drop them.
	Extra map[string]json.RawMessage `json:"-"`
}

// MarshalJSON includes the unknown fields kept in Extra.
func (e LocalLockEntry) MarshalJSON() ([]byte, error) { return encodeFields(e, e.Extra) }

// UnmarshalJSON keeps unknown fields in Extra.
func (e *LocalLockEntry) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var decoded LocalLockEntry
	extra, err := decodeFields(raw, &decoded)
	if err != nil {
		return err
	}
	decoded.Extra = extra
	*e = decoded
	return nil
}

// LocalLockFile is the content of <project>/skills-lock.json.
type LocalLockFile struct {
	Version int                       `json:"version"`
	Skills  map[string]LocalLockEntry `json:"skills"`
	// Extra keeps fields this version does not know, so writes do not drop them.
	Extra map[string]json.RawMessage `json:"-"`
}

// MarshalJSON includes the unknown fields kept in Extra.
func (f LocalLockFile) MarshalJSON() ([]byte, error) { return encodeFields(f, f.Extra) }

// SkillLockState compares an installed skill against its lock entry.
type SkillLockState string

const (
	// StateTracked means the files match the locked hash.
	StateTracked SkillLockState = "tracked"
	// StateModified means the files differ or no hash can verify them.
	StateModified SkillLockState = "modified"
	// StateMissing means there is no SKILL.md.
	StateMissing SkillLockState = "missing"
)

var (
	unsafeNameRunes    = regexp.MustCompile(`[^a-z0-9._]+`)
	nonLetterRunes     = regexp.MustCompile(`[^\p{L}\p{M}\p{N}]+`)
	orphanMarks        = regexp.MustCompile(`(^|-)[\p{M}-]+`)
	asciiLetterOrDigit = regexp.MustCompile(`[a-z0-9]`)
)

// SanitizeName turns a skill name into the directory name the skills CLI uses,
// safe against path traversal. It does not apply Unicode NFC normalization, so
// decomposed (NFD) names can differ from the CLI.
func SanitizeName(name string) string {
	lower := strings.ToLower(name)
	sanitized := strings.Trim(unsafeNameRunes.ReplaceAllString(lower, "-"), ".-")
	short := sanitized[:min(len(sanitized), maxSkillDirName)]
	if asciiLetterOrDigit.MatchString(sanitized) {
		return short
	}
	// Names in other scripts keep their letters so they do not share a folder.
	cleaned := orphanMarks.ReplaceAllString(nonLetterRunes.ReplaceAllString(lower, "-"), "${1}")
	if result := strings.TrimRight(truncateClusters(cleaned, maxSkillDirName), "-"); result != "" {
		return result
	}
	if short != "" {
		return short
	}
	return "unnamed-skill"
}

// truncateClusters cuts text to at most limit bytes without separating a letter
// from its combining marks.
func truncateClusters(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	end := limit
	for end > 0 {
		r, _ := utf8.DecodeRuneInString(text[end:])
		if utf8.RuneStart(text[end]) && !unicode.IsMark(r) {
			break
		}
		end--
	}
	return text[:end]
}

// LocalLockPath returns <project>/skills-lock.json.
func LocalLockPath(project string) string {
	return filepath.Join(project, "skills-lock.json")
}

// InstalledSkillDir returns <project>/.agents/skills/<sanitized name>.
func InstalledSkillDir(project, skillName string) string {
	return filepath.Join(project, ".agents", "skills", SanitizeName(skillName))
}

// ReadLocalLock reads the lockfile of a project without writing to disk.
func ReadLocalLock(project string) (LocalLockFile, error) {
	return ReadLocalLockFile(LocalLockPath(project), project)
}

// ReadLocalLockFile reads a project lockfile, resolving local sources against
// projectDir. A missing file is an empty lock. Version 1 is migrated in memory:
// ComputedHash is recomputed only when the installed files still match the old
// hash, and is left empty otherwise.
func ReadLocalLockFile(path, projectDir string) (LocalLockFile, error) {
	document, err := readLockDocument(path)
	if err != nil {
		return LocalLockFile{}, err
	}
	if document == nil {
		return LocalLockFile{Version: localLockVersion, Skills: map[string]LocalLockEntry{}}, nil
	}
	if document.version != localLockVersion && document.version != legacyLocalLockVersion {
		return LocalLockFile{}, invalidLock(path, "unsupported lock version %d (expected %d)", document.version, localLockVersion)
	}
	var lock LocalLockFile
	if lock.Extra, err = decodeFields(document.fields, &lock); err != nil {
		return LocalLockFile{}, invalidLock(path, "%v", err)
	}
	lock.Version = localLockVersion

	projectDir, err = filepath.Abs(projectDir)
	if err != nil {
		return LocalLockFile{}, err
	}
	for name, entry := range lock.Skills {
		if entry.SourceType == localSourceType && entry.Source != "" {
			entry.Source = resolveSource(projectDir, entry.Source)
		}
		if document.version == legacyLocalLockVersion {
			entry.ComputedHash = migrateLegacyHash(InstalledSkillDir(projectDir, name), entry.ComputedHash)
		}
		lock.Skills[name] = entry
	}
	return lock, nil
}

// resolveSource makes a lockfile path absolute. A rooted path without a volume,
// such as "/opt/skill" on Windows, takes the volume of the project.
func resolveSource(projectDir, source string) string {
	switch {
	case filepath.IsAbs(source):
		return filepath.Clean(source)
	case strings.HasPrefix(source, "/") || strings.HasPrefix(source, `\`):
		return filepath.Clean(filepath.VolumeName(projectDir) + filepath.FromSlash(source))
	default:
		return filepath.Join(projectDir, filepath.FromSlash(source))
	}
}

// portableSource turns a local source into the "/"-separated form stored in the
// lockfile: relative to the project, or absolute across Windows drives.
func portableSource(projectDir, source string) string {
	absolute := resolveSource(projectDir, source)
	relative, err := filepath.Rel(projectDir, absolute)
	if err != nil {
		return filepath.ToSlash(absolute)
	}
	relative = filepath.ToSlash(relative)
	if relative == "." || relative == ".." || strings.HasPrefix(relative, "../") {
		return relative
	}
	return "./" + relative
}

// GetLockedSkillState compares the installed skill, or dirOverride when given,
// against its lock entry.
func GetLockedSkillState(project, skillName string, entry LocalLockEntry, dirOverride string) SkillLockState {
	dir := dirOverride
	if dir == "" {
		dir = InstalledSkillDir(project, skillName)
	}
	skillFile := findSkillFile(dir)
	if skillFile == "" {
		return StateMissing
	}
	if entry.ComputedHash == "" {
		return StateModified
	}
	var hash string
	var err error
	if entry.ComputedHashScope == skillFileScope {
		hash, err = ComputeSkillFileHash(dir, skillFile)
	} else {
		hash, err = ComputeSkillFolderHash(dir, "")
	}
	if err != nil || hash != entry.ComputedHash {
		return StateModified
	}
	return StateTracked
}

// findSkillFile returns the name of SKILL.md in dir ignoring case, preferring
// the canonical spelling, or "" when there is none.
func findSkillFile(dir string) string {
	realDir, err := resolveReal(dir)
	if err != nil {
		return ""
	}
	entries, err := os.ReadDir(realDir)
	if err != nil {
		return ""
	}
	found := ""
	for _, entry := range entries {
		name := entry.Name()
		if !strings.EqualFold(name, "SKILL.md") {
			continue
		}
		if info, err := os.Stat(filepath.Join(realDir, name)); err != nil || info.IsDir() {
			continue
		}
		if name == "SKILL.md" {
			return name
		}
		found = name
	}
	return found
}

// WriteLocalLock replaces the project lockfile at path under its mutex, storing
// local sources relative to the directory of path. To change single entries use
// UpsertLocalLockEntries, which reads the latest content first.
func WriteLocalLock(path string, lock LocalLockFile) error {
	if lock.Version > localLockVersion {
		return fmt.Errorf("write %s: unsupported lock version %d", path, lock.Version)
	}
	return WithFileLock(path, func() error { return writeLocalLockUnlocked(path, lock) })
}

func writeLocalLockUnlocked(path string, lock LocalLockFile) error {
	projectDir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return err
	}
	skills := make(map[string]LocalLockEntry, len(lock.Skills))
	for name, entry := range lock.Skills {
		if entry.SourceType == localSourceType && entry.Source != "" {
			entry.Source = portableSource(projectDir, entry.Source)
		}
		skills[name] = entry
	}
	lock.Version = localLockVersion
	lock.Skills = skills
	return writeLockUnlocked(path, lock)
}

// UpsertLocalLockEntries adds or replaces entries keyed by skill name. Relative
// local sources are relative to the project.
func UpsertLocalLockEntries(project string, entries map[string]LocalLockEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if _, ok := entries[""]; ok {
		return errors.New("update project skills lockfile: skill name is empty")
	}
	path := LocalLockPath(project)
	return WithFileLock(path, func() error {
		lock, err := ReadLocalLockFile(path, project)
		if err != nil {
			return err
		}
		for name, entry := range entries {
			lock.Skills[name] = entry
		}
		return writeLocalLockUnlocked(path, lock)
	})
}

// RemoveLocalLockEntry deletes a skill and reports whether it was present.
func RemoveLocalLockEntry(project, skillName string) (bool, error) {
	path := LocalLockPath(project)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	removed := false
	err := WithFileLock(path, func() error {
		lock, err := ReadLocalLockFile(path, project)
		if err != nil {
			return err
		}
		if _, ok := lock.Skills[skillName]; !ok {
			return nil
		}
		delete(lock.Skills, skillName)
		if err := writeLocalLockUnlocked(path, lock); err != nil {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}

// migrateLegacyHash returns the current folder hash of dir when its files still
// match the version 1 hash, and "" when they cannot be verified.
func migrateLegacyHash(dir, legacy string) string {
	if legacy == "" || findSkillFile(dir) == "" {
		return ""
	}
	if hash, err := legacySkillFolderHash(dir); err != nil || hash != legacy {
		return ""
	}
	hash, err := ComputeSkillFolderHash(dir, "")
	if err != nil {
		return ""
	}
	return hash
}

// legacySkillFolderHash is the version 1 hash: regular files outside .git and
// node_modules, in locale order, as path then content without framing.
func legacySkillFolderHash(dir string) (string, error) {
	realDir, err := resolveReal(dir)
	if err != nil {
		return "", err
	}
	var files []HashedFile
	err = filepath.WalkDir(realDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != realDir && (entry.Name() == ".git" || entry.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		relative, err := filepath.Rel(realDir, path)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files = append(files, HashedFile{Path: filepath.ToSlash(relative), Content: content})
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.SortFunc(files, func(a, b HashedFile) int { return localeCompare(a.Path, b.Path) })

	hash := sha256.New()
	for _, file := range files {
		hash.Write([]byte(file.Path))
		hash.Write(file.Content)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// collationOrder is the order of printable ASCII in the root locale collation.
const collationOrder = " _-,;:!?.'\"()[]{}@*/\\&#%`^+<=>|~$0123456789abcdefghijklmnopqrstuvwxyz"

// localeCompare approximates JavaScript's String.localeCompare: exact for ASCII
// paths, by code point for other scripts. A wrong order can only make a version
// 1 entry unverifiable, never verify changed files.
func localeCompare(a, b string) int {
	weight := func(r rune) int {
		if i := strings.IndexRune(collationOrder, unicode.ToLower(r)); i >= 0 {
			return i
		}
		return len(collationOrder) + int(r)
	}
	if order := slices.CompareFunc([]rune(a), []rune(b), func(x, y rune) int { return weight(x) - weight(y) }); order != 0 {
		return order
	}
	// Lowercase sorts before uppercase when the letters are otherwise equal.
	return strings.Compare(b, a)
}
