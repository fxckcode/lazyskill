package store

import (
	"cmp"
	"os"
	"path/filepath"
	"strings"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
)

// Values of SkillProvenance.ManagedBy.
const (
	ManagedByLazyskill     = "lazyskill"
	ManagedBySkillsProject = "skills-project"
	ManagedBySkillsGlobal  = "skills-global"
	ManagedByLocal         = "local"
)

// LockSnapshot holds the skills CLI lockfiles as they were when loaded.
type LockSnapshot struct {
	Global    skillslock.GlobalLockFile
	Local     skillslock.LocalLockFile
	GlobalErr error
	LocalErr  error
}

// LoadLockSnapshot reads the global and project lockfiles without writing to
// disk. A lockfile that cannot be read is reported in its error field.
func LoadLockSnapshot(home, project string) LockSnapshot {
	var snap LockSnapshot
	if home != "" {
		snap.Global, snap.GlobalErr = skillslock.ReadGlobalLock(home)
	}
	if project != "" {
		snap.Local, snap.LocalErr = skillslock.ReadLocalLock(project)
	}
	return snap
}

// SkillProvenance tells who manages a skill and where it came from. The source
// fields come from the lockfile of LockScope.
type SkillProvenance struct {
	ManagedBy       string                    `json:"managed_by"`
	LockScope       string                    `json:"lock_scope,omitempty"`
	Source          string                    `json:"source,omitempty"`
	SourceType      string                    `json:"source_type,omitempty"`
	SourceURL       string                    `json:"source_url,omitempty"`
	Ref             string                    `json:"ref,omitempty"`
	Commit          string                    `json:"commit,omitempty"`
	SkillPath       string                    `json:"skill_path,omitempty"`
	SkillName       string                    `json:"skill_name,omitempty"`
	Version         string                    `json:"version,omitempty"`
	FolderHash      string                    `json:"folder_hash,omitempty"`
	ComputedHash    string                    `json:"computed_hash,omitempty"`
	SourceBaseURL   string                    `json:"source_base_url,omitempty"`
	WellKnownDigest string                    `json:"well_known_digest,omitempty"`
	LockState       skillslock.SkillLockState `json:"lock_state,omitempty"`
	InstallMode     string                    `json:"install_mode,omitempty"`
	LockWarning     string                    `json:"lock_warning,omitempty"`
}

// ProvenanceFor describes a scanned skill. It reads installed files to resolve
// links and compare hashes, but never writes. A skill tracked by both lockfiles
// reports the project entry, and a stored skill stays managed by lazyskill.
func (snap LockSnapshot) ProvenanceFor(home, project string, skill agents.Skill) *SkillProvenance {
	result := &SkillProvenance{ManagedBy: ManagedByLocal, Version: skill.Version}
	names := lockNames(skill)

	if key, dir, ok := matchLock(snap.Local.Skills, names, agents.CanonicalSkillsDir(home, project, agents.Project), agents.Project, skill); ok {
		entry := snap.Local.Skills[key]
		result.ManagedBy, result.LockScope = ManagedBySkillsProject, agents.Project
		result.Source, result.SourceType, result.SourceURL = entry.Source, entry.SourceType, entry.SourceURL
		result.Ref, result.Commit = entry.Ref, entry.Commit
		result.SkillPath, result.SkillName = entry.SkillPath, entry.SkillName
		result.ComputedHash, result.InstallMode = entry.ComputedHash, entry.InstallMode
		result.WellKnownDigest = entry.WellKnownDigest
		result.LockState = skillslock.GetLockedSkillState(project, key, entry, dir)
		if result.Version == "" {
			result.Version = entry.Version
		}
	} else if key, _, ok := matchLock(snap.Global.Skills, names, agents.CanonicalSkillsDir(home, project, agents.Global), agents.Global, skill); ok {
		entry := snap.Global.Skills[key]
		result.ManagedBy, result.LockScope = ManagedBySkillsGlobal, agents.Global
		result.Source, result.SourceType, result.SourceURL = entry.Source, entry.SourceType, entry.SourceURL
		result.Ref, result.Commit = entry.Ref, entry.Commit
		result.SkillPath, result.SkillName = entry.SkillPath, entry.SkillName
		result.FolderHash, result.InstallMode = entry.SkillFolderHash, entry.InstallMode
		result.SourceBaseURL, result.WellKnownDigest = entry.SourceBaseURL, entry.WellKnownDigest
	}
	if skill.InStore {
		result.ManagedBy = ManagedByLazyskill
	}

	var warnings []string
	for _, lock := range []struct {
		scope string
		err   error
	}{{agents.Project, snap.LocalErr}, {agents.Global, snap.GlobalErr}} {
		if lock.err != nil && installedIn(skill, lock.scope) {
			warnings = append(warnings, lock.err.Error())
		}
	}
	result.LockWarning = strings.Join(warnings, "; ")
	return result
}

// LockKey returns the name under which the lockfile of the provenance scope
// tracks a scanned skill, or "" when none does.
func (snap LockSnapshot) LockKey(home, project string, skill agents.Skill) string {
	names := lockNames(skill)
	if key, _, ok := matchLock(snap.Local.Skills, names, agents.CanonicalSkillsDir(home, project, agents.Project), agents.Project, skill); ok {
		return key
	}
	key, _, _ := matchLock(snap.Global.Skills, names, agents.CanonicalSkillsDir(home, project, agents.Global), agents.Global, skill)
	return key
}

func installedIn(skill agents.Skill, scope string) bool {
	for _, inst := range skill.Installations {
		if inst.Scope == scope {
			return true
		}
	}
	return false
}

// lockNames lists the names a lockfile may use for the skill, best first.
func lockNames(skill agents.Skill) []string {
	names := []string{skill.Name}
	if skill.InStore {
		names = append(names, filepath.Base(skill.StorePath))
	}
	names = append(names, skillslock.SanitizeName(skill.Name))
	for _, inst := range skill.Installations {
		name := filepath.Base(inst.Path)
		if strings.EqualFold(name, "SKILL.md") {
			name = filepath.Base(filepath.Dir(inst.Path))
		} else if ext := filepath.Ext(name); strings.EqualFold(ext, ".md") {
			name = strings.TrimSuffix(name, ext)
		}
		names = append(names, name)
	}
	return names
}

// matchLock finds the lock entry that describes the installations of a skill in
// one scope. When the canonical directory of an entry exists, an installation
// must resolve to it, so an unrelated copy with the same name is not attributed.
// Without it (copy installs, removed files) the name is enough. It returns the
// entry key and the directory to verify, or "" for the canonical one.
//
// An installation without a scope comes from an explicit path and only matches
// through the canonical directory.
func matchLock[E any](entries map[string]E, names []string, canonicalRoot, scope string, skill agents.Skill) (key, dir string, ok bool) {
	if canonicalRoot == "" {
		return "", "", false
	}
	for _, name := range names {
		if _, found := entries[name]; !found {
			continue
		}
		canonical := filepath.Join(canonicalRoot, skillslock.SanitizeName(name))
		info, err := resolvedInfo(canonical)
		installed := false
		for _, inst := range skill.Installations {
			switch {
			case inst.Scope != scope && inst.Scope != "":
			case err == nil:
				if resolvesTo(inst.Path, info) {
					return name, canonical, true
				}
			case inst.Scope == scope:
				if stat, statErr := os.Stat(inst.Path); statErr == nil && stat.IsDir() {
					return name, inst.Path, true
				}
				installed = true
			}
		}
		if installed {
			return name, "", true
		}
	}
	return "", "", false
}

func resolvedInfo(path string) (os.FileInfo, error) {
	resolved, err := skillslock.ResolveReal(path)
	if err != nil {
		return nil, err
	}
	return os.Stat(resolved)
}

// resolvesTo reports whether path, or the folder of the SKILL.md it names, is
// the file described by want.
func resolvesTo(path string, want os.FileInfo) bool {
	resolved, err := skillslock.ResolveReal(path)
	if err != nil {
		return false
	}
	if info, err := os.Stat(resolved); err == nil && os.SameFile(info, want) {
		return true
	}
	if !strings.EqualFold(filepath.Base(resolved), "SKILL.md") {
		return false
	}
	info, err := os.Stat(filepath.Dir(resolved))
	return err == nil && os.SameFile(info, want)
}

// lockedUpstream returns the Git or well-known source a skills lockfile records
// for the skill folder at sourcePath.
func lockedUpstream(home, project, sourcePath string) (Upstream, bool) {
	folder, err := filepath.Abs(sourcePath)
	if err != nil {
		return Upstream{}, false
	}
	if info, err := os.Stat(folder); err != nil || !info.IsDir() {
		return Upstream{}, false
	}
	skill, err := agents.ReadSkillPath(folder)
	if err != nil {
		return Upstream{}, false
	}
	// A lockfile only describes installations of its scope, so name the scopes
	// whose agent directories hold the folder.
	var installations []agents.Installation
	if parent, err := resolvedInfo(filepath.Dir(folder)); err == nil {
		for _, scope := range []string{agents.Project, agents.Global} {
			for _, agent := range agents.Supported {
				dir := agent.SkillDir(home, project, scope)
				if dir == "" {
					continue
				}
				if info, err := resolvedInfo(dir); err == nil && os.SameFile(info, parent) {
					installations = append(installations, agents.Installation{AgentID: agent.ID, Scope: scope, Path: folder})
					break
				}
			}
		}
	}
	if len(installations) != 0 {
		skill.Installations = installations
	}
	entry := LoadLockSnapshot(home, project).ProvenanceFor(home, project, skill)
	if entry.LockScope == "" {
		return Upstream{}, false
	}
	if entry.SourceType == SourceWellKnown {
		baseURL := entry.SourceBaseURL
		if entry.LockScope == agents.Project {
			baseURL = entry.SourceURL
		}
		if baseURL == "" || entry.WellKnownDigest == "" {
			return Upstream{}, false
		}
		base, _, err := normalizeWellKnownURL(baseURL)
		if err != nil {
			return Upstream{}, false
		}
		return Upstream{
			URL: base, Source: entry.Source, SourceType: SourceWellKnown,
			SkillName:    cmp.Or(entry.SkillName, skill.Name),
			ComputedHash: entry.ComputedHash, WellKnownDigest: entry.WellKnownDigest,
		}, true
	}
	remote, ok := lockedRemote(entry.SourceType, entry.Source, entry.SourceURL)
	if !ok {
		return Upstream{}, false
	}
	skillPath, err := lockedSkillPath(entry.SkillPath)
	if err != nil {
		return Upstream{}, false
	}
	return Upstream{
		URL: remote, Ref: entry.Ref, Commit: entry.Commit,
		Pinned: refSuffix.MatchString(entry.Ref) || commitSuffix.MatchString(entry.Ref),
		Source: entry.Source, SourceType: entry.SourceType,
		SkillPath: skillPath, SkillName: cmp.Or(entry.SkillName, skill.Name),
		FolderHash: entry.FolderHash, ComputedHash: entry.ComputedHash,
	}, true
}

// linksIntoCanonical reports whether a link resolves to a direct child of the
// .agents/skills directory of its scope, which is how the skills CLI installs.
func linksIntoCanonical(home, project string, inst agents.Installation) bool {
	root := agents.CanonicalSkillsDir(home, project, inst.Scope)
	if root == "" {
		return false
	}
	rootInfo, err := resolvedInfo(root)
	if err != nil {
		return false
	}
	target, err := skillslock.ResolveReal(inst.Path)
	if err != nil || strings.EqualFold(filepath.Base(target), ".git") {
		return false
	}
	parent, err := os.Stat(filepath.Dir(target))
	return err == nil && os.SameFile(parent, rootInfo)
}
