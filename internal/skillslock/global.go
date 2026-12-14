package skillslock

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const (
	globalLockVersion = 3
	globalLockName    = ".skill-lock.json"
	// timestampLayout matches the ISO timestamps written by the skills CLI.
	timestampLayout = "2006-01-02T15:04:05.000Z"
)

// GlobalLockEntry is one skill of the global lockfile.
type GlobalLockEntry struct {
	Source     string `json:"source"`
	SourceType string `json:"sourceType"`
	SourceURL  string `json:"sourceUrl"`
	Ref        string `json:"ref,omitzero"`
	Commit     string `json:"commit,omitzero"`
	SkillPath  string `json:"skillPath,omitzero"`
	SkillName  string `json:"skillName,omitzero"`
	// SkillFolderHash is the GitHub tree SHA of the skill folder, or empty.
	SkillFolderHash string `json:"skillFolderHash"`
	InstalledAt     string `json:"installedAt"`
	UpdatedAt       string `json:"updatedAt"`
	PluginName      string `json:"pluginName,omitzero"`
	SourceBaseURL   string `json:"sourceBaseUrl,omitzero"`
	WellKnownDigest string `json:"wellKnownDigest,omitzero"`
	InstallMode     string `json:"installMode,omitzero"`
	// Extra keeps fields this version does not know, so writes do not drop them.
	Extra map[string]json.RawMessage `json:"-"`
}

// MarshalJSON includes the unknown fields kept in Extra.
func (e GlobalLockEntry) MarshalJSON() ([]byte, error) { return encodeFields(e, e.Extra) }

// UnmarshalJSON keeps unknown fields in Extra.
func (e *GlobalLockEntry) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var decoded GlobalLockEntry
	extra, err := decodeFields(raw, &decoded)
	if err != nil {
		return err
	}
	decoded.Extra = extra
	*e = decoded
	return nil
}

// GlobalLockFile is the content of .skill-lock.json.
type GlobalLockFile struct {
	Version            int                        `json:"version"`
	Skills             map[string]GlobalLockEntry `json:"skills"`
	Dismissed          map[string]bool            `json:"dismissed,omitzero"`
	LastSelectedAgents []string                   `json:"lastSelectedAgents,omitzero"`
	// Extra keeps fields this version does not know, so writes do not drop them.
	Extra map[string]json.RawMessage `json:"-"`
}

// MarshalJSON includes the unknown fields kept in Extra.
func (f GlobalLockFile) MarshalJSON() ([]byte, error) { return encodeFields(f, f.Extra) }

// GlobalLockPath returns $XDG_STATE_HOME/skills/.skill-lock.json when the
// variable is set, and <home>/.agents/.skill-lock.json otherwise.
func GlobalLockPath(home string) string {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "skills", globalLockName)
	}
	return filepath.Join(home, ".agents", globalLockName)
}

// ReadGlobalLock reads the global lockfile of home without writing to disk.
func ReadGlobalLock(home string) (GlobalLockFile, error) {
	return ReadGlobalLockFile(GlobalLockPath(home))
}

// ReadGlobalLockFile reads a global lockfile. A missing file is an empty lock,
// and entries older than version 3 are upgraded in memory only.
func ReadGlobalLockFile(path string) (GlobalLockFile, error) {
	empty := GlobalLockFile{Version: globalLockVersion, Skills: map[string]GlobalLockEntry{}}
	document, err := readLockDocument(path)
	if err != nil {
		return GlobalLockFile{}, err
	}
	if document == nil {
		return empty, nil
	}

	if document.version < globalLockVersion {
		for _, entry := range document.skills {
			var hash *string
			if json.Unmarshal(entry["skillFolderHash"], &hash) != nil || hash == nil {
				entry["skillFolderHash"] = json.RawMessage(`""`)
			}
			delete(entry, "contentHash")
		}
		document.version = globalLockVersion
		upgraded, err := json.Marshal(document.skills)
		if err != nil {
			return GlobalLockFile{}, invalidLock(path, "%v", err)
		}
		document.fields["skills"] = upgraded
	}

	var lock GlobalLockFile
	if lock.Extra, err = decodeFields(document.fields, &lock); err != nil {
		return GlobalLockFile{}, invalidLock(path, "%v", err)
	}
	lock.Version = document.version
	return lock, nil
}

// WriteGlobalLock replaces the global lockfile at path under its mutex. To
// change single entries use UpsertGlobalLockEntries, which reads the latest
// content first.
func WriteGlobalLock(path string, lock GlobalLockFile) error {
	if lock.Version < globalLockVersion {
		lock.Version = globalLockVersion
	}
	if lock.Skills == nil {
		lock.Skills = map[string]GlobalLockEntry{}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return WithFileLock(path, func() error { return writeLockUnlocked(path, lock) })
}

// UpsertGlobalLockEntries adds or replaces entries keyed by skill name.
// InstalledAt is kept from an existing entry and UpdatedAt is set to now; the
// values passed by the caller for both are ignored.
func UpsertGlobalLockEntries(home string, entries map[string]GlobalLockEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if _, ok := entries[""]; ok {
		return errors.New("update global skills lockfile: skill name is empty")
	}
	path := GlobalLockPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("update global skills lockfile: %w", err)
	}
	return WithFileLock(path, func() error {
		lock, err := ReadGlobalLockFile(path)
		if err != nil {
			return err
		}
		now := time.Now().UTC().Format(timestampLayout)
		for name, entry := range entries {
			entry.InstalledAt = now
			if existing, ok := lock.Skills[name]; ok && existing.InstalledAt != "" {
				entry.InstalledAt = existing.InstalledAt
			}
			entry.UpdatedAt = now
			lock.Skills[name] = entry
		}
		return writeLockUnlocked(path, lock)
	})
}

// RemoveGlobalLockEntry deletes a skill and reports whether it was present.
func RemoveGlobalLockEntry(home, skillName string) (bool, error) {
	path := GlobalLockPath(home)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	removed := false
	err := WithFileLock(path, func() error {
		lock, err := ReadGlobalLockFile(path)
		if err != nil {
			return err
		}
		if _, ok := lock.Skills[skillName]; !ok {
			return nil
		}
		delete(lock.Skills, skillName)
		if err := writeLockUnlocked(path, lock); err != nil {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}
