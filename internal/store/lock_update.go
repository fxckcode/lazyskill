package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
)

const (
	skillFileHashScope = "skill-file"
	copyInstallMode    = "copy"
)

// UpdateTarget names one skill to update. An empty ManagedBy is a stored skill.
type UpdateTarget struct {
	Key, ManagedBy, LockScope string
}

// lockedSkill is one entry of a skills lockfile. Only the entry of its scope,
// local or global, is set.
type lockedSkill struct {
	key, scope, managedBy               string
	sourceType, source, sourceURL       string
	ref, commit, skillPath, skillName   string
	folderHash, computedHash, hashScope string
	installMode                         string
	// baseURL and digest locate and identify a well-known skill.
	baseURL, digest string
	local           skillslock.LocalLockEntry
	global          skillslock.GlobalLockEntry
}

func projectSkill(key string, entry skillslock.LocalLockEntry) lockedSkill {
	return lockedSkill{
		key: key, scope: agents.Project, managedBy: ManagedBySkillsProject,
		sourceType: entry.SourceType, source: entry.Source, sourceURL: entry.SourceURL,
		ref: entry.Ref, commit: entry.Commit, skillPath: entry.SkillPath, skillName: entry.SkillName,
		computedHash: entry.ComputedHash, hashScope: entry.ComputedHashScope,
		installMode: entry.InstallMode, baseURL: entry.SourceURL, digest: entry.WellKnownDigest, local: entry,
	}
}

func globalSkill(key string, entry skillslock.GlobalLockEntry) lockedSkill {
	return lockedSkill{
		key: key, scope: agents.Global, managedBy: ManagedBySkillsGlobal,
		sourceType: entry.SourceType, source: entry.Source, sourceURL: entry.SourceURL,
		ref: entry.Ref, commit: entry.Commit, skillPath: entry.SkillPath, skillName: entry.SkillName,
		folderHash: entry.SkillFolderHash, installMode: entry.InstallMode,
		baseURL: entry.SourceBaseURL, digest: entry.WellKnownDigest, global: entry,
	}
}

// lockedSkills lists the project entries and then the global ones, by name.
func lockedSkills(snap LockSnapshot) []lockedSkill {
	var result []lockedSkill
	for _, key := range slices.Sorted(maps.Keys(snap.Local.Skills)) {
		result = append(result, projectSkill(key, snap.Local.Skills[key]))
	}
	for _, key := range slices.Sorted(maps.Keys(snap.Global.Skills)) {
		result = append(result, globalSkill(key, snap.Global.Skills[key]))
	}
	return result
}

func validateLockName(name string) error {
	if err := validateName(name); err != nil {
		return err
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("%w %q", ErrInvalidSkillName, name)
	}
	return nil
}

// findLocked reads the lockfile of a scope and returns the entry called name, or
// the only one whose directory name matches it.
func findLocked(home, project, scope, name string) (lockedSkill, error) {
	if err := validateLockName(name); err != nil {
		return lockedSkill{}, err
	}
	var snap LockSnapshot
	var err error
	switch {
	case scope == agents.Project && project != "":
		snap.Local, err = skillslock.ReadLocalLock(project)
	case scope == agents.Global && home != "":
		snap.Global, err = skillslock.ReadGlobalLock(home)
	default:
		return lockedSkill{}, fmt.Errorf("invalid lockfile scope %q", scope)
	}
	if err != nil {
		return lockedSkill{}, err
	}
	var matches []lockedSkill
	for _, locked := range lockedSkills(snap) {
		if locked.key == name {
			return locked, nil
		}
		if skillslock.SanitizeName(locked.key) == skillslock.SanitizeName(name) {
			matches = append(matches, locked)
		}
	}
	if len(matches) != 1 {
		return lockedSkill{}, fmt.Errorf("%w: %q is not tracked by the %s skills lockfile", ErrNoUpstream, name, scope)
	}
	return matches[0], nil
}

// lockedRemote returns the Git location a lock entry names, if it has one.
func lockedRemote(sourceType, source, sourceURL string) (string, bool) {
	switch sourceType {
	case SourceGitHub, SourceGitLab, SourceGit:
	default:
		return "", false
	}
	location := sourceURL
	if location == "" && sourceType == SourceGitHub {
		if parsed, err := ParseSource("https://github.com/" + source); err == nil && parsed.Source == source {
			location = parsed.URL
		}
	}
	// A relative path would depend on the working directory.
	if !filepath.IsAbs(location) && !strings.HasPrefix(location, "https://") &&
		!strings.HasPrefix(location, "ssh://") && !strings.HasPrefix(location, "git@") {
		return "", false
	}
	remote, err := gitRemote(location)
	return remote, err == nil
}

// lockedSkillPath normalizes a recorded skill path to the path of its SKILL.md.
func lockedSkillPath(skillPath string) (string, error) {
	return cleanSubpath(joinSkillFile(strings.ReplaceAll(skillPath, `\`, "/")))
}

func joinSkillFile(skillPath string) string {
	if strings.EqualFold(skillPath[strings.LastIndex(skillPath, "/")+1:], "SKILL.md") {
		return skillPath
	}
	if skillPath == "" {
		return "SKILL.md"
	}
	return strings.TrimSuffix(skillPath, "/") + "/SKILL.md"
}

// gitSource returns what is needed to fetch the skill again, if the entry has it.
func (l lockedSkill) gitSource() (remote, skillPath string, ok bool) {
	remote, ok = lockedRemote(l.sourceType, l.source, l.sourceURL)
	if !ok || l.skillPath == "" || strings.HasPrefix(l.ref, "-") {
		return "", "", false
	}
	skillPath, err := lockedSkillPath(l.skillPath)
	return remote, skillPath, err == nil
}

// wellKnownSource returns where a well-known entry is published. As the skills
// CLI does, only an entry that records its address and digest is followed.
func (l lockedSkill) wellKnownSource() (string, bool) {
	if l.sourceType != SourceWellKnown || l.baseURL == "" || l.digest == "" {
		return "", false
	}
	base, _, err := normalizeWellKnownURL(l.baseURL)
	return base, err == nil
}

// updatable reports whether the entry names a source that can be fetched again.
func (l lockedSkill) updatable() bool {
	if _, _, ok := l.gitSource(); ok {
		return true
	}
	_, ok := l.wellKnownSource()
	return ok
}

// installDirs returns the directories holding the files of the skill: the
// canonical one, or the copies of a copy install that has no canonical one.
func (l lockedSkill) installDirs(home, project string) []string {
	root := agents.CanonicalSkillsDir(home, project, l.scope)
	leaf := skillslock.SanitizeName(l.key)
	canonical := filepath.Join(root, leaf)
	if l.installMode != copyInstallMode {
		return []string{canonical}
	}
	if _, err := os.Lstat(canonical); !errors.Is(err, os.ErrNotExist) {
		return []string{canonical}
	}
	var copies []string
	var seen []os.FileInfo
	for _, agent := range agents.Supported {
		parent := agent.SkillDir(home, project, l.scope)
		if parent == "" {
			continue
		}
		dir := filepath.Join(parent, leaf)
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || slices.ContainsFunc(seen, func(known os.FileInfo) bool { return os.SameFile(known, info) }) {
			continue
		}
		seen = append(seen, info)
		copies = append(copies, dir)
	}
	if len(copies) == 0 {
		return []string{canonical}
	}
	return copies
}

// lockState compares the installed directories with a project entry.
func (l lockedSkill) lockState(project string, dirs []string) skillslock.SkillLockState {
	state := skillslock.StateMissing
	for _, dir := range dirs {
		switch skillslock.GetLockedSkillState(project, l.key, l.local, dir) {
		case skillslock.StateModified:
			return skillslock.StateModified
		case skillslock.StateTracked:
			state = skillslock.StateTracked
		}
	}
	return state
}

// hasEntry reports whether dir holds a file or folder called name, ignoring case.
func hasEntry(dir, name string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return strings.EqualFold(entry.Name(), name) })
}

// hasUnlockedContent reports a directory holding work the lockfile state does not
// see: a Git repository, or files without a SKILL.md.
func hasUnlockedContent(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) != 0 && (hasEntry(dir, ".git") || !hasEntry(dir, "SKILL.md"))
}

// lockfileName is the lockfile of a scope as users know it.
func lockfileName(scope string) string {
	if scope == agents.Global {
		return ".skill-lock.json"
	}
	return "skills-lock.json"
}

func installedHash(dir, hashScope string) (string, error) {
	if hashScope == skillFileHashScope {
		return skillslock.ComputeSkillFileHash(dir, "")
	}
	return skillslock.ComputeSkillFolderHash(dir, "")
}

// storeOwner returns the stored skill that owns the files of a locked skill: the
// one its canonical directory resolves into. A stored skill that merely has the
// same name is another skill.
func (s *Store) storeOwner(home, project string, locked lockedSkill) (string, bool) {
	canonical := filepath.Join(agents.CanonicalSkillsDir(home, project, locked.scope), skillslock.SanitizeName(locked.key))
	target, err := skillslock.ResolveReal(canonical)
	if err != nil {
		return "", false
	}
	key := agents.StoreKeyForTarget(s.Path, target)
	return key, key != ""
}

// covers reports whether the store already owns a locked skill.
func (s *Store) covers(home, project string, locked lockedSkill) bool {
	_, ok := s.storeOwner(home, project, locked)
	return ok
}

func (b *checkBatch) checkLocked(ctx context.Context, home, project string, locked lockedSkill) (result UpstreamCheckResult, err error) {
	result = UpstreamCheckResult{
		Key: locked.key, ManagedBy: locked.managedBy, LockScope: locked.scope,
		Ref: locked.ref, SkillPath: locked.skillPath, CurrentCommit: locked.commit,
	}
	defer func() {
		if err != nil {
			result.State = CheckError
			result.Error = err.Error()
		}
	}()
	if err := validateLockName(locked.key); err != nil {
		return result, err
	}
	dirs := locked.installDirs(home, project)
	if locked.scope == agents.Project {
		result.LockState = locked.lockState(project, dirs)
		result.Dirty = result.LockState == skillslock.StateModified
	}
	if base, ok := locked.wellKnownSource(); ok {
		result.URL, result.CurrentFolderHash = base, locked.digest
		digest, err := b.wellKnownDigest(ctx, base, cmp.Or(locked.skillName, locked.key))
		if err != nil {
			return result, err
		}
		result.RemoteFolderHash, result.State = digest, CheckUpdateAvailable
		if digest == locked.digest {
			result.State = CheckUpToDate
		}
		return result, nil
	}
	remote, skillPath, ok := locked.gitSource()
	if !ok {
		result.State = CheckNoSource
		return result, nil
	}
	result.URL = remote
	if commitSuffix.MatchString(locked.ref) {
		result.State = CheckPinned
		return result, nil
	}
	if result.RemoteCommit, err = b.remoteCommit(ctx, remote, locked.ref); err != nil {
		return result, err
	}
	unchanged := locked.commit != "" && result.RemoteCommit == locked.commit
	if !unchanged {
		if unchanged, err = b.lockedFolderUnchanged(ctx, remote, skillPath, locked, dirs, &result); err != nil {
			return result, err
		}
	}
	if unchanged {
		result.State = CheckUpToDate
		return result, nil
	}
	result.State = CheckUpdateAvailable
	result.CompareURL = BuildGitHubCompareURL(locked.source, remote, locked.commit, result.RemoteCommit)
	return result, nil
}

// lockedFolderUnchanged compares the skill folder at the remote with what the
// lockfile recorded: a Git tree SHA for global GitHub entries, and otherwise the
// content hash.
func (b *checkBatch) lockedFolderUnchanged(ctx context.Context, remote, skillPath string, locked lockedSkill, dirs []string, result *UpstreamCheckResult) (bool, error) {
	github := locked.sourceType == SourceGitHub && validOwnerRepo(locked.source)
	treeBaseline := locked.scope == agents.Global && commitSuffix.MatchString(locked.folderHash)
	if treeBaseline {
		result.CurrentFolderHash = locked.folderHash
		if github {
			if hash, ok := b.apiFolderHash(ctx, locked.source, locked.ref, skillPath, false); ok {
				result.RemoteFolderHash = hash
				return hash == locked.folderHash, nil
			}
		}
	} else if github && locked.commit != "" {
		// An equal tree proves there is nothing new; a different one may only
		// change files that are not installed, so the content decides.
		before, known := b.apiFolderHash(ctx, locked.source, locked.commit, skillPath, true)
		if known {
			if after, ok := b.apiFolderHash(ctx, locked.source, locked.ref, skillPath, true); ok && after == before {
				result.CurrentFolderHash, result.RemoteFolderHash = before, after
				return true, nil
			}
		}
	}
	candidate, err := b.stageLocked(ctx, locked, remote, skillPath)
	if err != nil {
		return false, err
	}
	result.RemoteFolderHash = candidate.folderHash
	if !strings.EqualFold(candidate.skillPath, skillPath) {
		return false, nil
	}
	if treeBaseline {
		return candidate.folderHash == locked.folderHash, nil
	}
	baseline := cmp.Or(locked.computedHash, locked.folderHash)
	if baseline == "" {
		// Without a recorded hash only the installed files can be compared.
		if baseline, err = installedHash(dirs[0], locked.hashScope); err != nil {
			return false, nil
		}
	}
	return candidate.computed == baseline, nil
}

// lockedCandidate is what an update would install.
type lockedCandidate struct {
	dir, commit, skillPath, version string
	folderHash, computed            string
	// digest and sourceURL are set for well-known skills.
	digest, sourceURL string
}

// stageLocked builds the files the skills CLI would install from the remote.
func (b *checkBatch) stageLocked(ctx context.Context, locked lockedSkill, remote, skillPath string) (lockedCandidate, error) {
	var none lockedCandidate
	found, err := b.remoteSkill(ctx, remote, locked.ref, skillPath, cmp.Or(locked.skillName, locked.key))
	if err != nil {
		return none, err
	}
	candidate := lockedCandidate{commit: found.revision, skillPath: found.skill.SkillPath, version: found.skill.Version}
	if candidate.folderHash, err = found.repo.treeHash(found.revision, found.skill.FolderPath); err != nil {
		return none, err
	}
	tmp, err := b.tempDir("stage-")
	if err != nil {
		return none, err
	}
	// The export refuses links that leave the repository; the install then takes
	// only what the skills CLI would.
	if err := exportSkillFolder(found.work, found.skill.FolderPath, filepath.Join(tmp, "exported")); err != nil {
		return none, err
	}
	candidate.dir = filepath.Join(tmp, "skill")
	if err := materializeSkill(found.skill.AbsDir, candidate.dir); err != nil {
		return none, err
	}
	if locked.skillName != "" && locked.skillName != locked.key {
		if err := renameStagedSkill(candidate.dir, locked.key); err != nil {
			return none, err
		}
	}
	candidate.computed, err = installedHash(candidate.dir, locked.hashScope)
	return candidate, err
}

// stageWellKnown builds the files of the published version of a well-known skill.
func (b *checkBatch) stageWellKnown(ctx context.Context, locked lockedSkill, base string) (lockedCandidate, error) {
	var none lockedCandidate
	entry, err := b.wellKnownSkill(ctx, base, cmp.Or(locked.skillName, locked.key))
	if err != nil {
		return none, err
	}
	tmp, err := b.tempDir("stage-")
	if err != nil {
		return none, err
	}
	candidate := lockedCandidate{dir: filepath.Join(tmp, "skill"), sourceURL: entry.sourceURL()}
	if candidate.digest, err = entry.materialize(ctx, candidate.dir); err != nil {
		return none, err
	}
	candidate.computed, err = installedHash(candidate.dir, locked.hashScope)
	return candidate, err
}

// materializeSkill copies a skill folder as the skills CLI installs it: without
// excluded files, with links inside the folder replaced by their content, and
// without links that are broken or leave the folder.
func materializeSkill(source, dest string) error {
	root, err := skillslock.ResolveReal(source)
	if err != nil {
		return err
	}
	var walk func(dir, dest string, ancestors []os.FileInfo) error
	walk = func(dir, dest string, ancestors []os.FileInfo) error {
		info, err := os.Stat(dir)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(ancestors, func(ancestor os.FileInfo) bool { return os.SameFile(ancestor, info) }) {
			return nil
		}
		ancestors = append(slices.Clip(ancestors), info)
		if err := os.Mkdir(dest, 0755); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			path, target := filepath.Join(dir, name), filepath.Join(dest, name)
			if strings.EqualFold(name, ".git") {
				continue
			}
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			_, isLink, err := skillslock.ReadLinkIfLink(info, path)
			if err != nil {
				return err
			}
			if isLink {
				resolved, err := skillslock.ResolveReal(path)
				if err != nil || !insideRepository(root, resolved) {
					continue
				}
				if info, err = os.Stat(resolved); err != nil {
					continue
				}
				path = resolved
			}
			switch {
			case info.IsDir():
				if !skillslock.IsExcludedPath(name + "/_") {
					err = walk(path, target, ancestors)
				}
			case info.Mode().IsRegular():
				if !skillslock.IsExcludedPath(name) {
					err = copyFile(path, target)
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, dest, nil)
}

var (
	frontmatterBlock = regexp.MustCompile(`\A(\x{FEFF}?---(\r?\n))([\s\S]*?)(\r?\n---(?:\r?\n|\z))`)
	frontmatterName  = regexp.MustCompile(`^name\s*:`)
)

// setFrontmatterName rewrites the name of a manifest the way the skills CLI does
// for a skill installed under another name, so that both compute the same hash.
func setFrontmatterName(content, name string) (string, error) {
	match := frontmatterBlock.FindStringSubmatch(content)
	if match == nil {
		return content, nil
	}
	whole, open, eol, body, end := match[0], match[1], match[2], match[3], match[4]
	encoded, err := yaml.Marshal(map[string]string{"name": name})
	if err != nil {
		return "", err
	}
	line := strings.TrimRight(string(encoded), "\n")
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	index := slices.IndexFunc(lines, frontmatterName.MatchString)
	if index < 0 {
		lines = slices.Insert(lines, 0, line)
	} else {
		next := index + 1
		for next < len(lines) && (strings.HasPrefix(lines[next], " ") || strings.HasPrefix(lines[next], "\t")) {
			next++
		}
		lines = slices.Replace(lines, index, next, line)
	}
	return open + strings.Join(lines, eol) + end + content[len(whole):], nil
}

func renameStagedSkill(dir, name string) error {
	path := filepath.Join(dir, "SKILL.md")
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	renamed, err := setFrontmatterName(string(content), name)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(renamed), 0644)
}

// inspectInstallDir resolves an install directory, refusing one whose parents
// leave the scope. info is nil when nothing is there.
func inspectInstallDir(boundary, dir string) (full string, info os.FileInfo, isLink bool, err error) {
	root, rel, err := scopedPath(boundary, dir)
	if err != nil {
		return "", nil, false, err
	}
	full = filepath.Join(root.Name(), rel)
	root.Close()
	// Junctions are not followed by the check above.
	for parent := filepath.Dir(full); ; parent = filepath.Dir(parent) {
		resolved, err := resolvedAbs(parent)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", nil, false, err
		}
		base, err := resolvedAbs(boundary)
		if err != nil {
			return "", nil, false, err
		}
		if !containsPath(base, resolved) {
			return "", nil, false, fmt.Errorf("path resolves outside %s: %s", boundary, dir)
		}
		break
	}
	info, err = os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return full, nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	_, isLink, err = skillslock.ReadLinkIfLink(info, full)
	if err != nil {
		return "", nil, false, err
	}
	return full, info, isLink, nil
}

// writableInstallDir resolves an install directory and refuses one that is a
// link, is not a directory, or whose parents leave the scope.
func writableInstallDir(boundary, dir string) (string, error) {
	full, info, isLink, err := inspectInstallDir(boundary, dir)
	if err != nil {
		return "", err
	}
	if isLink {
		return "", fmt.Errorf("%s is a link and is not managed by the skills lockfile; it was not changed", dir)
	}
	if info != nil && !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory; it was not changed", dir)
	}
	return full, nil
}

func renameWithRetry(from, to string) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		// Antivirus scanners can hold a new directory open for a moment.
		attempts = 10
	}
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err = os.Rename(from, to); err == nil || errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if attempt < attempts {
			time.Sleep(time.Duration(attempt*10) * time.Millisecond)
		}
	}
	return err
}

// replacedDir is an install directory swapped for new files, kept until the
// lockfile records them.
type replacedDir struct {
	target, work string
	existed      bool
}

// replaceDir puts a copy of staged at target. Links to target keep working
// because they name its path.
func replaceDir(staged, target string) (replacedDir, error) {
	none := replacedDir{}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return none, err
	}
	resolved, err := resolvedAbs(parent)
	if err != nil {
		return none, err
	}
	// Outside the skills directory, so that scans never see the temporary copy.
	work, err := os.MkdirTemp(filepath.Dir(resolved), ".lazyskill-update-")
	if err != nil {
		return none, err
	}
	fail := func(err error) (replacedDir, error) {
		return none, errors.Join(err, os.RemoveAll(work))
	}
	next := filepath.Join(work, "new")
	if err := os.Mkdir(next, 0755); err != nil {
		return fail(err)
	}
	if err := copyTree(staged, next); err != nil {
		return fail(err)
	}
	replaced := replacedDir{target: target, work: work}
	if _, err := os.Lstat(target); err == nil {
		if err := renameWithRetry(target, filepath.Join(work, "old")); err != nil {
			return fail(err)
		}
		replaced.existed = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fail(err)
	}
	if err := renameWithRetry(next, target); err != nil {
		if replaced.existed {
			if restore := renameWithRetry(filepath.Join(work, "old"), target); restore != nil {
				// The old files stay in work for the user to recover.
				return none, errors.Join(err, fmt.Errorf("previous files are kept in %s: %w", work, restore))
			}
		}
		return fail(err)
	}
	return replaced, nil
}

func (r replacedDir) restore() error {
	if err := renameWithRetry(r.target, filepath.Join(r.work, "failed")); err != nil {
		return fmt.Errorf("previous files are kept in %s: %w", r.work, err)
	}
	if r.existed {
		if err := renameWithRetry(filepath.Join(r.work, "old"), r.target); err != nil {
			return fmt.Errorf("previous files are kept in %s: %w", r.work, err)
		}
	}
	return os.RemoveAll(r.work)
}

// UpdateLockedSkill updates, in place, a skill a skills lockfile tracks from a
// Git or well-known source. A locally modified project skill needs force, as does replacing a
// folder that holds its own repository or lost its SKILL.md.
func UpdateLockedSkill(home, project, scope, name string, force bool) (UpstreamUpdateResult, error) {
	batch := newCheckBatch()
	defer batch.close()
	return batch.updateLocked(context.Background(), home, project, scope, name, force)
}

func (b *checkBatch) updateLocked(ctx context.Context, home, project, scope, name string, force bool) (UpstreamUpdateResult, error) {
	var result UpstreamUpdateResult
	locked, err := findLocked(home, project, scope, name)
	if err != nil {
		return result, err
	}
	if err := validateLockName(locked.key); err != nil {
		return result, err
	}
	remote, skillPath, isGit := locked.gitSource()
	base, isWellKnown := locked.wellKnownSource()
	switch {
	case isWellKnown:
		remote = base
	case !isGit:
		return result, fmt.Errorf("%w: %q was not installed from a Git repository with a recorded skill path or a well-known index", ErrNoUpstream, locked.key)
	}
	boundary := home
	if scope == agents.Project {
		boundary = project
	}
	writable := func() ([]string, error) {
		dirs := locked.installDirs(home, project)
		targets := make([]string, len(dirs))
		for i, dir := range dirs {
			target, err := writableInstallDir(boundary, dir)
			if err != nil {
				return nil, err
			}
			targets[i] = target
		}
		if scope == agents.Project && !force && locked.lockState(project, targets) == skillslock.StateModified {
			return nil, fmt.Errorf("%w: %s differs from %s", ErrSkillDirty, locked.key, lockfileName(scope))
		}
		return targets, nil
	}
	// Refuse local edits before spending time on the network.
	if _, err := writable(); err != nil {
		return result, err
	}
	result = UpstreamUpdateResult{PreviousCommit: locked.commit, Commit: locked.commit, Ref: locked.ref, URL: remote}
	var candidate lockedCandidate
	if isWellKnown {
		candidate, err = b.stageWellKnown(ctx, locked, base)
	} else {
		candidate, err = b.stageLocked(ctx, locked, remote, skillPath)
	}
	if err != nil {
		return result, err
	}
	// The files may have changed while the source was fetched.
	targets, err := writable()
	if err != nil {
		return result, err
	}
	if locked.upToDate(targets, candidate, skillPath, force) {
		result.Commit = cmp.Or(locked.commit, candidate.commit)
		result.Outcome = UpstreamUpToDate
		return result, nil
	}
	if !force && slices.ContainsFunc(targets, hasUnlockedContent) {
		return result, fmt.Errorf("%w: %s holds content %s does not record", ErrSkillDirty, locked.key, lockfileName(scope))
	}

	var replaced []replacedDir
	rollback := func(cause error) error {
		for _, dir := range slices.Backward(replaced) {
			cause = errors.Join(cause, dir.restore())
		}
		return cause
	}
	for _, target := range targets {
		dir, err := replaceDir(candidate.dir, target)
		if err != nil {
			return result, rollback(err)
		}
		replaced = append(replaced, dir)
	}
	if err := locked.record(home, project, candidate, skillPath); err != nil {
		return result, rollback(err)
	}
	for _, dir := range replaced {
		// A leftover temporary directory does not undo a recorded update.
		_ = os.RemoveAll(dir.work)
	}
	result.Commit, result.Outcome = candidate.commit, UpstreamUpdated
	return result, nil
}

// upToDate reports whether installing the candidate would change nothing that
// the source changed.
func (l lockedSkill) upToDate(dirs []string, candidate lockedCandidate, skillPath string, force bool) bool {
	if !strings.EqualFold(candidate.skillPath, skillPath) {
		return false
	}
	installed := true
	for _, dir := range dirs {
		hash, err := installedHash(dir, l.hashScope)
		if err != nil || !hasEntry(dir, "SKILL.md") {
			return false
		}
		installed = installed && hash == candidate.computed
	}
	if l.scope == agents.Project {
		return installed && l.computedHash == candidate.computed && (candidate.digest == "" || l.digest == candidate.digest)
	}
	if candidate.digest != "" {
		return l.digest == candidate.digest && (!force || installed)
	}
	recorded := candidate.computed
	switch {
	case commitSuffix.MatchString(l.folderHash):
		recorded = candidate.folderHash
	case l.folderHash == "":
		return installed
	}
	// As the skills CLI does, local edits of a global skill stay while its source
	// does not change.
	return l.folderHash == recorded && (!force || installed)
}

// record writes the installed version to the lockfile of the skill, keeping the
// fields an update does not know about.
func (l lockedSkill) record(home, project string, candidate lockedCandidate, skillPath string) error {
	path := l.skillPath
	if !strings.EqualFold(candidate.skillPath, skillPath) {
		path = candidate.skillPath
	}
	if candidate.digest != "" {
		if l.scope == agents.Project {
			entry := l.local
			entry.ComputedHash, entry.WellKnownDigest = candidate.computed, candidate.digest
			return skillslock.UpsertLocalLockEntries(project, map[string]skillslock.LocalLockEntry{l.key: entry})
		}
		entry := l.global
		entry.SourceURL, entry.WellKnownDigest = candidate.sourceURL, candidate.digest
		return skillslock.UpsertGlobalLockEntries(home, map[string]skillslock.GlobalLockEntry{l.key: entry})
	}
	if l.scope == agents.Project {
		entry := l.local
		entry.ComputedHash, entry.SkillPath, entry.Commit = candidate.computed, path, candidate.commit
		if entry.Version != "" {
			entry.Version = candidate.version
		}
		return skillslock.UpsertLocalLockEntries(project, map[string]skillslock.LocalLockEntry{l.key: entry})
	}
	entry := l.global
	entry.SkillPath, entry.Commit = path, candidate.commit
	// The skills CLI records a tree SHA for GitHub and a content hash otherwise.
	if commitSuffix.MatchString(l.folderHash) || (l.folderHash == "" && l.sourceType == SourceGitHub) {
		entry.SkillFolderHash = candidate.folderHash
	} else {
		entry.SkillFolderHash = candidate.computed
	}
	return skillslock.UpsertGlobalLockEntries(home, map[string]skillslock.GlobalLockEntry{l.key: entry})
}

// CheckLockedSkill checks the source of one skill of a lockfile without writing.
func CheckLockedSkill(ctx context.Context, home, project, scope, name string) (UpstreamCheckResult, error) {
	locked, err := findLocked(home, project, scope, name)
	if err != nil {
		return UpstreamCheckResult{Key: name, State: CheckError, Error: err.Error()}, err
	}
	batch := newCheckBatch()
	defer batch.close()
	return batch.checkLocked(ctx, home, project, locked)
}

// ErrAmbiguousTarget marks a name that two independent skills share.
var ErrAmbiguousTarget = errors.New("ambiguous skill name")

// UpdateSelector narrows ResolveUpdateTarget when a name is not enough.
type UpdateSelector struct {
	// Owner is "", TargetStore, or TargetSkills.
	Owner string
	// Scope is "", agents.Global, or agents.Project, and implies TargetSkills.
	Scope string
}

// ResolveUpdateTarget tells who owns name: the store, else the project lockfile,
// else the global one. A lockfile skill belongs to the store only when its
// canonical directory resolves into it; a name that a stored skill shares with
// an independent installed one is ambiguous. A name nothing tracks is left to
// the store.
func (s *Store) ResolveUpdateTarget(home, project, name string, selectors ...UpdateSelector) (UpdateTarget, error) {
	var selector UpdateSelector
	if len(selectors) != 0 {
		selector = selectors[0]
	}
	stored := UpdateTarget{Key: name, ManagedBy: ManagedByLazyskill}
	if err := validateLockName(name); err != nil {
		return stored, err
	}
	if selector.Owner == TargetStore {
		return stored, nil
	}
	lockfileOnly := selector.Owner == TargetSkills || selector.Scope != ""
	info, err := os.Lstat(filepath.Join(s.Path, name))
	hasStored := err == nil && info.IsDir()

	var first, independent *lockedSkill
	for _, scope := range []string{agents.Project, agents.Global} {
		if selector.Scope != "" && selector.Scope != scope {
			continue
		}
		locked, err := findLocked(home, project, scope, name)
		if errors.Is(err, ErrNoUpstream) {
			continue
		}
		if err != nil {
			// A broken lockfile does not block the update of a stored skill.
			if hasStored && !lockfileOnly {
				continue
			}
			return stored, err
		}
		if first == nil {
			first = &locked
		}
		if independent == nil && !s.covers(home, project, locked) &&
			slices.ContainsFunc(locked.installDirs(home, project), func(dir string) bool {
				_, err := os.Lstat(dir)
				return err == nil
			}) {
			independent = &locked
		}
	}
	target := func(locked *lockedSkill) UpdateTarget {
		if owner, ok := s.storeOwner(home, project, *locked); ok {
			return UpdateTarget{Key: owner, ManagedBy: ManagedByLazyskill}
		}
		return UpdateTarget{Key: locked.key, ManagedBy: locked.managedBy, LockScope: locked.scope}
	}
	switch {
	case lockfileOnly:
		if independent != nil {
			return target(independent), nil
		}
		if first == nil {
			return stored, fmt.Errorf("%w: %q is not tracked by a skills lockfile", ErrNoUpstream, name)
		}
		return target(first), nil
	case hasStored && independent != nil:
		return stored, fmt.Errorf("%w: %q is a stored skill and also a %s skills lockfile skill; choose --target store or --target skills",
			ErrAmbiguousTarget, name, independent.scope)
	case hasStored || first == nil:
		return stored, nil
	default:
		return target(first), nil
	}
}

// AllUpdateTargets lists the stored skills and then the Git skills of the
// lockfiles that the store does not own. It does not contact any remote.
func (s *Store) AllUpdateTargets(home, project string) ([]UpdateTarget, error) {
	keys, err := s.upstreamKeys()
	if err != nil {
		return nil, err
	}
	targets := make([]UpdateTarget, 0, len(keys))
	for _, key := range keys {
		targets = append(targets, UpdateTarget{Key: key, ManagedBy: ManagedByLazyskill})
	}
	snap := LoadLockSnapshot(home, project)
	for _, locked := range lockedSkills(snap) {
		if locked.updatable() && !s.covers(home, project, locked) {
			targets = append(targets, UpdateTarget{Key: locked.key, ManagedBy: locked.managedBy, LockScope: locked.scope})
		}
	}
	return targets, errors.Join(snap.GlobalErr, snap.LocalErr)
}

// UpdateSelectedSources updates exactly the given skills, each through its owner.
// force only applies to locally modified lockfile skills.
func (s *Store) UpdateSelectedSources(home, project string, targets []UpdateTarget, force bool) ([]UpstreamBatchResult, error) {
	batch := newCheckBatch()
	defer batch.close()
	results := make([]UpstreamBatchResult, 0, len(targets))
	var joined error
	for _, target := range targets {
		var update UpstreamUpdateResult
		var err error
		switch target.ManagedBy {
		case "", ManagedByLazyskill:
			update, err = s.UpdateFromUpstreamResult(target.Key)
		case ManagedBySkillsProject, ManagedBySkillsGlobal:
			update, err = batch.updateLocked(context.Background(), home, project, target.LockScope, target.Key, force)
		default:
			err = fmt.Errorf("cannot update a skill managed by %q", target.ManagedBy)
		}
		result := batchResult(target.Key, update, err)
		result.ManagedBy, result.LockScope = target.ManagedBy, target.LockScope
		if result.Error != "" {
			joined = errors.Join(joined, fmt.Errorf("%s: %w", target.Key, err))
		}
		results = append(results, result)
	}
	return results, joined
}
