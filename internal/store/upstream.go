package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/fxckcode/lazyskill/internal/skillslock"
)

const sourceManifest = ".lazyskill-source.json"

func isolateGit(cmd *exec.Cmd) {
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0", "GIT_ATTR_NOSYSTEM=1", "GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0="+os.DevNull,
		"GIT_CONFIG_KEY_1=protocol.ext.allow", "GIT_CONFIG_VALUE_1=never",
		"GIT_CONFIG_KEY_2=core.attributesFile", "GIT_CONFIG_VALUE_2="+os.DevNull)
}

func (s *Store) rejectSubmodules(revision string) error {
	tree, err := s.git("ls-tree", "-rz", revision)
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(tree, "\x00") {
		mode, path, _ := strings.Cut(entry, "\t")
		if strings.HasPrefix(mode, "160000 ") || strings.EqualFold(filepath.Base(path), ".gitmodules") {
			return fmt.Errorf("upstream repositories with Git submodules are not supported: %s", path)
		}
	}
	return nil
}

type Upstream struct {
	URL    string `json:"url"`
	Ref    string `json:"ref"`
	Commit string `json:"commit"`
	Pinned bool   `json:"pinned"`
	// Source and SourceType name the repository as the skills CLI does.
	Source     string `json:"source,omitempty"`
	SourceType string `json:"source_type,omitempty"`
	// SkillPath is the "/"-separated path of the skill's SKILL.md. When it is
	// empty the whole repository is the skill.
	SkillPath string `json:"skill_path,omitempty"`
	SkillName string `json:"skill_name,omitempty"`
	// FolderHash is the Git tree of the skill folder at Commit.
	FolderHash string `json:"folder_hash,omitempty"`
	// ComputedHash is the skills CLI content hash of the folder last taken from
	// the source, without local edits.
	ComputedHash string `json:"computed_hash,omitempty"`
	// WellKnownDigest identifies the published version of a well-known skill,
	// which has no commit.
	WellKnownDigest string `json:"well_known_digest,omitempty"`
}

// InstallOptions narrows InstallFromSource. Set fields win over what the source
// string names.
type InstallOptions struct {
	Ref, Name, Skill, Subpath string
	// Skills names more skills to install, for InstallSkillsFromSource.
	Skills []string
}

// InstalledSkillResult describes what InstallFromSource stored.
type InstalledSkillResult struct {
	Key, SkillName, Source, SkillPath, Commit string
}

func (s *Store) Upstream(name string) (Upstream, error) {
	if err := validateName(name); err != nil {
		return Upstream{}, err
	}
	root, err := os.OpenRoot(s.Path)
	if err != nil {
		return Upstream{}, err
	}
	defer root.Close()
	data, err := root.ReadFile(filepath.Join(name, sourceManifest))
	if err != nil {
		return Upstream{}, err
	}
	var source Upstream
	err = json.Unmarshal(data, &source)
	return source, err
}

var (
	ErrNoUpstream       = errors.New("no Git upstream configured")
	ErrSkillDirty       = errors.New("skill has unsaved local changes")
	ErrUpstreamConflict = errors.New("upstream update could not be merged")
)

type UpstreamStatus struct {
	HasSource bool     `json:"has_source"`
	Source    Upstream `json:"source,omitempty"`
	Dirty     bool     `json:"dirty"`
	Pinned    bool     `json:"pinned"`
}
type UpstreamOutcome string

const (
	UpstreamUpdated  UpstreamOutcome = "updated"
	UpstreamUpToDate UpstreamOutcome = "up_to_date"
	UpstreamPinned   UpstreamOutcome = "pinned"
)

type UpstreamUpdateResult struct {
	Outcome        UpstreamOutcome `json:"outcome"`
	PreviousCommit string          `json:"previous_commit,omitempty"`
	Commit         string          `json:"commit,omitempty"`
	Ref            string          `json:"ref,omitempty"`
	URL            string          `json:"url,omitempty"`
}

type UpstreamCheckState string

const (
	CheckUpToDate        UpstreamCheckState = "up_to_date"
	CheckUpdateAvailable UpstreamCheckState = "update_available"
	CheckPinned          UpstreamCheckState = "pinned"
	CheckNoSource        UpstreamCheckState = "no_source"
	CheckError           UpstreamCheckState = "error"
)

type UpstreamCheckResult struct {
	Key           string             `json:"key"`
	State         UpstreamCheckState `json:"state"`
	CurrentCommit string             `json:"current_commit,omitempty"`
	RemoteCommit  string             `json:"remote_commit,omitempty"`
	Ref           string             `json:"ref,omitempty"`
	URL           string             `json:"url,omitempty"`
	Dirty         bool               `json:"dirty,omitempty"`
	Error         string             `json:"error,omitempty"`
	// ManagedBy and LockScope name the owner of the skill when lockfiles are
	// checked too; Key is then the lockfile name of a skills CLI skill.
	ManagedBy         string                    `json:"managed_by,omitempty"`
	LockScope         string                    `json:"lock_scope,omitempty"`
	SkillPath         string                    `json:"skill_path,omitempty"`
	CurrentFolderHash string                    `json:"current_folder_hash,omitempty"`
	RemoteFolderHash  string                    `json:"remote_folder_hash,omitempty"`
	CompareURL        string                    `json:"compare_url,omitempty"`
	LockState         skillslock.SkillLockState `json:"lock_state,omitempty"`
}

type UpstreamBatchOutcome string

const (
	BatchUpdated  UpstreamBatchOutcome = "updated"
	BatchUpToDate UpstreamBatchOutcome = "up_to_date"
	BatchPinned   UpstreamBatchOutcome = "pinned"
	BatchNoSource UpstreamBatchOutcome = "no_source"
	BatchDirty    UpstreamBatchOutcome = "dirty"
	BatchConflict UpstreamBatchOutcome = "conflict"
	BatchError    UpstreamBatchOutcome = "error"
)

type UpstreamBatchResult struct {
	Key            string               `json:"key"`
	Outcome        UpstreamBatchOutcome `json:"outcome"`
	PreviousCommit string               `json:"previous_commit,omitempty"`
	Commit         string               `json:"commit,omitempty"`
	Ref            string               `json:"ref,omitempty"`
	URL            string               `json:"url,omitempty"`
	Error          string               `json:"error,omitempty"`
	ManagedBy      string               `json:"managed_by,omitempty"`
	LockScope      string               `json:"lock_scope,omitempty"`
}

func (s *Store) CheckUpstream(name string) (UpstreamCheckResult, error) {
	return s.CheckUpstreamContext(context.Background(), name)
}

func (s *Store) CheckUpstreamContext(ctx context.Context, name string) (UpstreamCheckResult, error) {
	batch := newCheckBatch()
	defer batch.close()
	return batch.checkStored(ctx, s, name)
}

// checkBatch shares what one check or update run learned about remotes: one
// ls-remote per ref, one GitHub tree per repository and ref, one clone per
// repository, and one index per well-known address. Its temporary files never touch the store or the lockfiles.
type checkBatch struct {
	github  *githubClient
	dir     string
	commits map[string]remoteAnswer
	clones  map[string]*batchClone
	indexes map[string]indexAnswer
}

type indexAnswer struct {
	index wellKnownIndex
	err   error
}

type remoteAnswer struct {
	commit string
	err    error
}

type batchClone struct {
	repo           *Store
	work, revision string
	err            error
}

// remoteSkill is a skill folder checked out from a remote.
type remoteSkill struct {
	repo           *Store
	work, revision string
	skill          DiscoveredSkill
}

func newCheckBatch() *checkBatch {
	return &checkBatch{github: newGitHubClient(), commits: map[string]remoteAnswer{}, clones: map[string]*batchClone{}, indexes: map[string]indexAnswer{}}
}

func (b *checkBatch) close() {
	if b.dir != "" {
		os.RemoveAll(b.dir)
	}
}

func (b *checkBatch) tempDir(pattern string) (string, error) {
	if b.dir == "" {
		dir, err := os.MkdirTemp("", "lazyskill-check-")
		if err != nil {
			return "", err
		}
		b.dir = dir
	}
	return os.MkdirTemp(b.dir, pattern)
}

func (b *checkBatch) remoteCommit(ctx context.Context, remote, ref string) (string, error) {
	key := remote + "\x00" + ref
	answer, ok := b.commits[key]
	if !ok {
		answer.commit, answer.err = lsRemote(ctx, remote, ref)
		b.commits[key] = answer
	}
	return answer.commit, answer.err
}

func lsRemote(ctx context.Context, remote, ref string) (string, error) {
	refs := []string{"HEAD"}
	if ref != "" {
		refs = []string{ref}
		if !strings.HasPrefix(ref, "refs/") {
			refs = []string{"refs/heads/" + ref, ref}
		}
	}
	args := append([]string{"-c", "protocol.ext.allow=never", "ls-remote", "--", remote}, refs...)
	cmd := exec.CommandContext(ctx, "git", args...)
	isolateGit(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("check upstream: %w: %s", err, strings.TrimSpace(string(output)))
	}
	lines := strings.Split(string(output), "\n")
	for _, wanted := range refs {
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) >= 2 && (fields[1] == wanted || (!strings.HasPrefix(wanted, "refs/") && strings.HasSuffix(fields[1], "/"+wanted))) {
				return fields[0], nil
			}
		}
	}
	return "", fmt.Errorf("upstream ref %q not found", ref)
}

// remoteSkill checks out ref of remote and finds the recorded skill in it.
func (b *checkBatch) remoteSkill(ctx context.Context, remote, ref, skillPath, skillName string) (remoteSkill, error) {
	clone, ok := b.clones[remote]
	if !ok {
		clone = &batchClone{}
		var tmp string
		if tmp, clone.err = b.tempDir("clone-"); clone.err == nil {
			clone.work = checkoutDir(tmp, remote)
			clone.repo, clone.err = cloneUpstreamContext(ctx, remote, clone.work)
		}
		b.clones[remote] = clone
	}
	if clone.err != nil {
		return remoteSkill{}, clone.err
	}
	revision, err := clone.repo.resolveRef(ref)
	if err != nil {
		return remoteSkill{}, err
	}
	if clone.revision != revision {
		if err := clone.repo.checkoutRevision(revision); err != nil {
			return remoteSkill{}, err
		}
		clone.revision = revision
	}
	skill, err := ResolveRelocatedSkill(clone.work, skillPath, skillName)
	if err != nil {
		return remoteSkill{}, err
	}
	return remoteSkill{repo: clone.repo, work: clone.work, revision: revision, skill: skill}, nil
}

// wellKnownSkill returns the entry a well-known address lists under name.
func (b *checkBatch) wellKnownSkill(ctx context.Context, address, name string) (wellKnownEntry, error) {
	base, _, err := normalizeWellKnownURL(address)
	if err != nil {
		return wellKnownEntry{}, err
	}
	answer, ok := b.indexes[base]
	if !ok {
		answer.index, answer.err = fetchWellKnownIndex(ctx, base)
		b.indexes[base] = answer
	}
	if answer.err != nil {
		return wellKnownEntry{}, answer.err
	}
	return answer.index.entry(name)
}

// wellKnownDigest returns the digest of the published skill. A 0.1.0 index
// announces none, so its files are downloaded to compute it.
func (b *checkBatch) wellKnownDigest(ctx context.Context, address, name string) (string, error) {
	entry, err := b.wellKnownSkill(ctx, address, name)
	if err != nil || entry.digest != "" {
		return entry.digest, err
	}
	tmp, err := b.tempDir("known-")
	if err != nil {
		return "", err
	}
	return entry.materialize(ctx, filepath.Join(tmp, "skill"))
}

// apiFolderHash returns the tree SHA the GitHub API reports for a skill folder.
// It reports false when the API cannot tell, including when followLinks is set
// and the folder holds links whose targets that SHA does not cover.
func (b *checkBatch) apiFolderHash(ctx context.Context, ownerRepo, ref, skillPath string, followLinks bool) (string, bool) {
	tree, err := b.github.tree(ctx, ownerRepo, ref)
	if err != nil || (followLinks && tree.hasLink(skillPath)) {
		return "", false
	}
	return SkillFolderHashFromTree(tree, skillPath)
}

func (b *checkBatch) checkStored(ctx context.Context, s *Store, name string) (result UpstreamCheckResult, err error) {
	result.Key = name
	defer func() {
		if err != nil {
			result.State = CheckError
			result.Error = err.Error()
		}
	}()
	status, err := s.UpstreamStatusContext(ctx, name)
	if err != nil {
		return result, err
	}
	if !status.HasSource {
		result.State = CheckNoSource
		return result, nil
	}
	source := status.Source
	result.CurrentCommit, result.Ref, result.URL, result.Dirty = source.Commit, source.Ref, source.URL, status.Dirty
	if status.Pinned {
		result.State = CheckPinned
		return result, nil
	}
	if source.SourceType == SourceWellKnown {
		digest, err := b.wellKnownDigest(ctx, source.URL, cmp.Or(source.SkillName, name))
		if err != nil {
			return result, err
		}
		result.CurrentFolderHash, result.RemoteFolderHash = source.WellKnownDigest, digest
		result.State = CheckUpdateAvailable
		if digest == source.WellKnownDigest {
			result.State = CheckUpToDate
		}
		return result, nil
	}
	remote, err := gitRemote(source.URL)
	if err != nil {
		return result, err
	}
	if result.RemoteCommit, err = b.remoteCommit(ctx, remote, source.Ref); err != nil {
		return result, err
	}
	if source.Commit != "" && result.RemoteCommit == source.Commit {
		result.State = CheckUpToDate
		return result, nil
	}
	// Without a skill path the whole repository is the skill.
	unchanged := false
	if source.SkillPath != "" {
		result.SkillPath, result.CurrentFolderHash = source.SkillPath, source.FolderHash
		if unchanged, err = b.storedFolderUnchanged(ctx, name, remote, source, &result); err != nil {
			return result, err
		}
	}
	if unchanged {
		result.State = CheckUpToDate
		return result, nil
	}
	result.State = CheckUpdateAvailable
	result.CompareURL = BuildGitHubCompareURL(source.Source, source.URL, source.Commit, result.RemoteCommit)
	return result, nil
}

// storedFolderUnchanged reports whether an update would leave a stored skill as
// it is: only its own folder counts, not the rest of the repository.
func (b *checkBatch) storedFolderUnchanged(ctx context.Context, name, remote string, source Upstream, result *UpstreamCheckResult) (bool, error) {
	if source.SourceType == SourceGitHub && source.Source != "" && source.FolderHash != "" {
		if hash, ok := b.apiFolderHash(ctx, source.Source, source.Ref, source.SkillPath, source.ComputedHash != ""); ok {
			result.RemoteFolderHash = hash
			return hash == source.FolderHash, nil
		}
	}
	found, err := b.remoteSkill(ctx, remote, source.Ref, source.SkillPath, cmp.Or(source.SkillName, name))
	if err != nil {
		return false, err
	}
	folderHash, err := found.repo.treeHash(found.revision, found.skill.FolderPath)
	if err != nil {
		return false, err
	}
	result.RemoteFolderHash = folderHash
	tmp, err := b.tempDir("incoming-")
	if err != nil {
		return false, err
	}
	incoming := filepath.Join(tmp, "skill")
	if err := exportSkillFolder(found.work, found.skill.FolderPath, incoming); err != nil {
		return false, err
	}
	computed, err := skillslock.ComputeSkillFolderHash(incoming, "")
	if err != nil {
		return false, err
	}
	switch {
	case found.skill.SkillPath != source.SkillPath:
		return false, nil
	case source.FolderHash != "":
		return source.FolderHash == folderHash &&
			(source.Commit == "" || source.ComputedHash == "" || source.ComputedHash == computed), nil
	case source.ComputedHash == "":
		return false, nil
	case source.ComputedHash == computed:
		return true, nil
	}
	// The skills CLI leaves out links that leave the folder, which the export
	// copies.
	installed, err := skillslock.ComputeSkillFolderHash(found.skill.AbsDir, "")
	return err == nil && installed == source.ComputedHash, err
}

func (s *Store) upstreamKeys() ([]string, error) {
	entries, err := os.ReadDir(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	keys := []string{}
	for _, entry := range entries {
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			keys = append(keys, entry.Name())
		}
	}
	return keys, nil
}

func (s *Store) CheckAllUpstreams() ([]UpstreamCheckResult, error) {
	return s.CheckAllUpstreamsContext(context.Background())
}
func (s *Store) CheckAllUpstreamsContext(ctx context.Context) ([]UpstreamCheckResult, error) {
	keys, err := s.upstreamKeys()
	if err != nil {
		return nil, err
	}
	results := make([]UpstreamCheckResult, 0, len(keys))
	var joined error
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		result, err := s.CheckUpstreamContext(ctx, key)
		if err != nil {
			result.State, result.Error = CheckError, err.Error()
			joined = errors.Join(joined, fmt.Errorf("%s: %w", key, err))
		}
		results = append(results, result)
	}
	return results, joined
}

// CheckAllUpstreamsWithLocksContext checks the stored skills and then the skills
// the lockfiles of home and project track that the store does not cover. It
// only reads the store and the lockfiles.
func (s *Store) CheckAllUpstreamsWithLocksContext(ctx context.Context, home, project string) ([]UpstreamCheckResult, error) {
	keys, err := s.upstreamKeys()
	if err != nil {
		return nil, err
	}
	batch := newCheckBatch()
	defer batch.close()
	results := make([]UpstreamCheckResult, 0, len(keys))
	var joined error
	add := func(label string, result UpstreamCheckResult, err error) {
		if err != nil {
			joined = errors.Join(joined, fmt.Errorf("%s: %w", label, err))
		}
		results = append(results, result)
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		result, err := batch.checkStored(ctx, s, key)
		result.ManagedBy = ManagedByLazyskill
		add(key, result, err)
	}
	snap := LoadLockSnapshot(home, project)
	joined = errors.Join(joined, snap.GlobalErr, snap.LocalErr)
	for _, locked := range lockedSkills(snap) {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		if s.covers(home, project, locked) {
			continue
		}
		result, err := batch.checkLocked(ctx, home, project, locked)
		add(locked.key, result, err)
	}
	return results, joined
}

func (s *Store) UpdateAllFromUpstream() ([]UpstreamBatchResult, error) {
	keys, err := s.upstreamKeys()
	if err != nil {
		return nil, err
	}
	return s.UpdateSkillsFromUpstream(keys)
}

func (s *Store) UpdateSkillsFromUpstream(keys []string) ([]UpstreamBatchResult, error) {
	results := make([]UpstreamBatchResult, 0, len(keys))
	var joined error
	for _, key := range keys {
		update, err := s.UpdateFromUpstreamResult(key)
		result := batchResult(key, update, err)
		if result.Error != "" {
			joined = errors.Join(joined, fmt.Errorf("%s: %w", key, err))
		}
		results = append(results, result)
	}
	return results, joined
}

// batchResult reports one update of a batch. Error is set when the failure has
// to be returned by the batch too.
func batchResult(key string, update UpstreamUpdateResult, err error) UpstreamBatchResult {
	result := UpstreamBatchResult{Key: key, PreviousCommit: update.PreviousCommit, Commit: update.Commit, Ref: update.Ref, URL: update.URL}
	switch {
	case errors.Is(err, ErrNoUpstream):
		result.Outcome = BatchNoSource
	case errors.Is(err, ErrSkillDirty):
		result.Outcome = BatchDirty
	case errors.Is(err, ErrUpstreamConflict):
		result.Outcome = BatchConflict
	case err != nil:
		result.Outcome = BatchError
	default:
		result.Outcome = UpstreamBatchOutcome(update.Outcome)
	}
	if err != nil && !errors.Is(err, ErrNoUpstream) {
		result.Error = err.Error()
	}
	return result
}

func (s *Store) UpstreamStatus(name string) (UpstreamStatus, error) {
	return s.UpstreamStatusContext(context.Background(), name)
}
func (s *Store) UpstreamStatusContext(ctx context.Context, name string) (UpstreamStatus, error) {
	dirty, err := s.IsDirtyContext(ctx, name)
	if err != nil {
		return UpstreamStatus{}, err
	}
	source, err := s.Upstream(name)
	if errors.Is(err, os.ErrNotExist) {
		return UpstreamStatus{Dirty: dirty}, nil
	}
	if err != nil {
		return UpstreamStatus{}, err
	}
	return UpstreamStatus{HasSource: true, Source: source, Dirty: dirty, Pinned: source.Pinned}, nil
}

func (s *Store) InstallFromGit(url, ref, name string) error {
	return s.lock(func() error {
		if err := validateName(name); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(s.Path, name)); err == nil {
			return fmt.Errorf("store path for %s already exists", name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return s.syncUpstream(name, Upstream{URL: url, Ref: ref})
	})
}

func (s *Store) UpdateFromUpstream(name string) error {
	_, err := s.UpdateFromUpstreamResult(name)
	return err
}

func (s *Store) UpdateFromUpstreamResult(name string) (result UpstreamUpdateResult, err error) {
	err = s.lock(func() error {
		source, err := s.Upstream(name)
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: imported or created locally; only Git-installed skills have a remote source", ErrNoUpstream)
		}
		if err != nil {
			return fmt.Errorf("read upstream for %s: %w", name, err)
		}
		dirty, err := s.IsDirty(name)
		if err != nil {
			return err
		}
		if dirty {
			return fmt.Errorf("%w: save a local version before updating", ErrSkillDirty)
		}
		result = UpstreamUpdateResult{PreviousCommit: source.Commit, Commit: source.Commit, Ref: source.Ref, URL: source.URL}
		if source.Pinned {
			result.Outcome = UpstreamPinned
			return nil
		}
		if err := s.syncUpstream(name, source); err != nil {
			return err
		}
		updated, err := s.Upstream(name)
		if err != nil {
			return err
		}
		result.Commit = updated.Commit
		if updated.Commit == source.Commit && updated.WellKnownDigest == source.WellKnownDigest {
			result.Outcome = UpstreamUpToDate
		} else {
			result.Outcome = UpstreamUpdated
		}
		return nil
	})
	return result, err
}

func gitRemote(raw string) (string, error) {
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return "", errors.New("missing or invalid Git URL")
	}
	if info, err := os.Stat(raw); err == nil && info.IsDir() {
		return filepath.Abs(raw)
	}
	if strings.HasPrefix(raw, "git@") && !strings.Contains(raw, "://") {
		return raw, nil
	}
	parsed, err := url.Parse(raw)
	if err == nil && parsed.Host != "" && (parsed.Scheme == "https" || parsed.Scheme == "ssh") &&
		(parsed.User == nil || (parsed.Scheme == "ssh" && !strings.Contains(parsed.User.String(), ":"))) &&
		parsed.RawQuery == "" && parsed.Fragment == "" {
		return raw, nil
	}
	return "", errors.New("use a Git repository path, HTTPS URL without embedded credentials, or SSH URL")
}

// InstallFromSource installs one skill of any source ParseSource accepts. The
// store is only written after the skill was found and staged.
func (s *Store) InstallFromSource(rawSource string, opts InstallOptions) (InstalledSkillResult, error) {
	results, err := s.InstallSkillsFromSource(context.Background(), rawSource, opts)
	if len(results) == 0 {
		return InstalledSkillResult{}, err
	}
	return results[0], err
}

// InstallSkillsFromSource installs the skills opts names, or the only one of the
// source. Nothing is written unless all of them were staged and none exists.
func (s *Store) InstallSkillsFromSource(ctx context.Context, rawSource string, opts InstallOptions) ([]InstalledSkillResult, error) {
	if _, err := ParseSource(rawSource); err != nil {
		return nil, err
	}
	if opts.Name != "" {
		if err := validateName(opts.Name); err != nil {
			return nil, err
		}
	}
	src, err := openSource(ctx, rawSource, opts.Ref, opts.Subpath, false)
	if err != nil {
		return nil, err
	}
	defer src.close()
	filters := slices.Clone(opts.Skills)
	if opts.Skill != "" {
		filters = append(filters, opts.Skill)
	}
	selected, err := src.choose(filters)
	if err != nil {
		return nil, err
	}
	if opts.Name != "" && len(selected) > 1 {
		return nil, fmt.Errorf("%w: one name cannot hold %d skills", ErrInvalidSkillName, len(selected))
	}

	staged := make([]string, len(selected))
	results := make([]InstalledSkillResult, len(selected))
	for i, skill := range selected {
		key := opts.Name
		if key == "" {
			if src.index == nil && skill.FolderPath == "" && len(filters) == 0 && src.parsed.SkillFilter == "" && src.subpath == "" {
				// A root skill keeps the repository name, as InstallFromGit users do.
				key = repositoryName(src.parsed.URL)
			} else {
				key = skillslock.SanitizeName(skill.Name)
			}
		}
		if err := validateName(key); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(results[:i], func(other InstalledSkillResult) bool { return strings.EqualFold(other.Key, key) }) {
			return nil, fmt.Errorf("two selected skills install as %s", key)
		}
		source := Upstream{
			URL: src.remote, Ref: src.ref, Commit: src.revision,
			Source: src.parsed.Source, SourceType: src.parsed.Type, SkillPath: skill.SkillPath, SkillName: skill.Name,
		}
		if src.index != nil {
			source.URL = src.index.base
		} else {
			source.Pinned = src.repo.pinned(src.ref, src.revision)
			if source.FolderHash, err = src.repo.treeHash(src.revision, skill.FolderPath); err != nil {
				return nil, err
			}
		}
		staged[i] = filepath.Join(src.tmp, fmt.Sprintf("skill-%d", i))
		if source.WellKnownDigest, err = src.export(ctx, skill, staged[i]); err != nil {
			return nil, err
		}
		if source.ComputedHash, err = skillslock.ComputeSkillFolderHash(staged[i], ""); err != nil {
			return nil, err
		}
		if err := writeSource(staged[i], source); err != nil {
			return nil, err
		}
		results[i] = InstalledSkillResult{Key: key, SkillName: skill.Name, Source: src.parsed.Source, SkillPath: skill.SkillPath, Commit: src.revision}
	}

	installed := 0
	err = s.lock(func() error {
		for _, result := range results {
			if _, err := os.Lstat(filepath.Join(s.Path, result.Key)); err == nil {
				return fmt.Errorf("store path for %s already exists", result.Key)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		for i, result := range results {
			if err := s.importSkill(result.Key, staged[i], false, false); err != nil {
				return err
			}
			installed++
		}
		return nil
	})
	return results[:installed], err
}

func repositoryName(remote string) string {
	if strings.HasPrefix(remote, "git@") {
		remote = remote[strings.LastIndex(remote, ":")+1:]
	}
	return strings.TrimSuffix(filepath.Base(strings.TrimSuffix(remote, "/")), ".git")
}

// checkoutDir names the clone after the repository, so a root skill without a
// name is discovered under that name.
func checkoutDir(tmp, remote string) string {
	name := skillslock.SanitizeName(repositoryName(remote))
	return filepath.Join(tmp, "c", name[:min(len(name), 64)])
}

func cloneUpstream(remote, work string) (*Store, error) {
	return cloneUpstreamContext(context.Background(), remote, work)
}

func cloneUpstreamContext(ctx context.Context, remote, work string) (*Store, error) {
	cmd := exec.CommandContext(ctx, "git", "-c", "protocol.ext.allow=never", "clone", "--no-checkout", "-c", "core.autocrlf=false", "--", remote, work)
	isolateGit(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("clone upstream: %w: %s", err, strings.TrimSpace(string(output)))
	}
	repo := New(work)
	repo.isolated = true
	return repo, nil
}

// resolveRef returns the commit of a branch, tag, or commit of a fresh clone.
// An empty ref is the default branch.
func (repo *Store) resolveRef(requested string) (string, error) {
	ref := cmp.Or(requested, "HEAD")
	lookup := ref
	if strings.HasPrefix(ref, "refs/heads/") {
		lookup = "refs/remotes/origin/" + strings.TrimPrefix(ref, "refs/heads/")
	}
	revision, err := repo.revision(lookup)
	if err != nil && requested != "" && !strings.HasPrefix(ref, "refs/") {
		revision, err = repo.revision("refs/remotes/origin/" + ref)
	}
	return revision, err
}

// pinned reports whether ref names a tag or a commit rather than a branch.
func (repo *Store) pinned(ref, revision string) bool {
	if ref == "" {
		return false
	}
	tag, err := repo.revision("refs/tags/" + strings.TrimPrefix(ref, "refs/tags/"))
	return (err == nil && tag == revision) || (len(ref) >= 7 && strings.HasPrefix(revision, ref))
}

// prepareClone rejects unsupported content of revision and configures a clone
// so that checkouts and commits preserve its bytes.
func (repo *Store) prepareClone(revision string) error {
	if err := repo.rejectSubmodules(revision); err != nil {
		return err
	}
	if err := repo.snapshotAttributes(); err != nil {
		return err
	}
	for _, config := range [][2]string{{"user.name", "lazyskill"}, {"user.email", "lazyskill@local"}, {"commit.gpgsign", "false"}} {
		if _, err := repo.git("config", "--local", config[0], config[1]); err != nil {
			return err
		}
	}
	return nil
}

func (repo *Store) checkoutRevision(revision string) error {
	if err := repo.prepareClone(revision); err != nil {
		return err
	}
	_, err := repo.git("checkout", "--detach", revision)
	return err
}

// treeHash returns the Git tree of a folder of revision, "" being the root.
func (repo *Store) treeHash(revision, folder string) (string, error) {
	object := revision + "^{tree}"
	if folder != "" {
		object = revision + ":" + folder
	}
	hash, err := repo.git("rev-parse", "--verify", "--end-of-options", object)
	return strings.TrimSpace(hash), err
}

func skillFolder(skillPath string) string {
	if folder := path.Dir(skillPath); folder != "." {
		return folder
	}
	return ""
}

func writeSource(dir string, source Upstream) error {
	data, err := json.MarshalIndent(source, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir, sourceManifest), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("write reserved upstream metadata: %w", err)
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}

// replaceWorktree makes the files of a clone those of from.
func replaceWorktree(work, from string) error {
	entries, err := os.ReadDir(work)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != ".git" {
			if err := os.RemoveAll(filepath.Join(work, entry.Name())); err != nil {
				return err
			}
		}
	}
	if from == "" {
		return nil
	}
	return copyTree(from, work)
}

// installMerged stores the merged worktree with its new source.
func (s *Store) installMerged(tmp, work, name string, source Upstream) error {
	if err := os.Rename(filepath.Join(work, ".git"), filepath.Join(tmp, "upstream.git")); err != nil {
		return err
	}
	if err := writeSource(work, source); err != nil {
		return err
	}
	_, err := os.Lstat(filepath.Join(s.Path, name))
	return s.importSkill(name, work, false, err == nil)
}

// syncWellKnown replaces a stored well-known skill with its published version.
// Without the previous version there is nothing to merge local changes with.
func (s *Store) syncWellKnown(name string, source Upstream) error {
	batch := newCheckBatch()
	defer batch.close()
	ctx := context.Background()
	entry, err := batch.wellKnownSkill(ctx, source.URL, cmp.Or(source.SkillName, name))
	if err != nil {
		return err
	}
	if entry.digest != "" && entry.digest == source.WellKnownDigest {
		return nil
	}
	tmp, err := batch.tempDir("sync-")
	if err != nil {
		return err
	}
	incoming := filepath.Join(tmp, "incoming")
	digest, err := entry.materialize(ctx, incoming)
	if err != nil || digest == source.WellKnownDigest {
		return err
	}
	current := filepath.Join(tmp, "current")
	if err := os.Mkdir(current, 0700); err != nil {
		return err
	}
	if err := copyTree(filepath.Join(s.Path, name), current); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(current, sourceManifest)); err != nil {
		return err
	}
	local, err := skillslock.ComputeSkillFolderHash(current, "")
	if err != nil {
		return err
	}
	computed, err := skillslock.ComputeSkillFolderHash(incoming, "")
	if err != nil {
		return err
	}
	if local != source.ComputedHash && local != computed {
		return fmt.Errorf("%w: the skill was changed locally and a well-known source has no previous version to merge with; stored skill was not changed", ErrUpstreamConflict)
	}
	source.ComputedHash, source.WellKnownDigest = computed, digest
	if err := writeSource(incoming, source); err != nil {
		return err
	}
	return s.importSkill(name, incoming, false, true)
}

func (s *Store) syncUpstream(name string, source Upstream) error {
	if source.SourceType == SourceWellKnown {
		return s.syncWellKnown(name, source)
	}
	remote, err := gitRemote(source.URL)
	if err != nil {
		return err
	}
	source.URL = remote
	tmp, err := os.MkdirTemp("", "lazyskill-git-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if source.SkillPath != "" {
		return s.syncSkillFolder(tmp, name, source)
	}
	work := filepath.Join(tmp, "checkout")
	repo, err := cloneUpstream(remote, work)
	if err != nil {
		return err
	}
	revision, err := repo.resolveRef(source.Ref)
	if err != nil {
		return err
	}
	if revision == source.Commit {
		return nil
	}
	// Without a base version there is nothing to merge: only a new install may
	// copy the source as it is.
	if source.Commit == "" {
		if _, err := os.Lstat(filepath.Join(s.Path, name)); err == nil {
			return fmt.Errorf("%w: the installed upstream version is unknown; stored skill was not changed", ErrUpstreamConflict)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := repo.checkoutRevision(revision); err != nil {
		return err
	}
	if source.FolderHash, err = repo.treeHash(revision, ""); err != nil {
		return err
	}
	if source.ComputedHash, err = skillslock.ComputeSkillFolderHash(work, ""); err != nil {
		return err
	}
	if source.Commit == "" {
		source.Pinned = repo.pinned(source.Ref, revision)
	} else {
		base, err := repo.revision(source.Commit)
		if err != nil {
			return fmt.Errorf("previous upstream version is no longer available: %w", err)
		}
		if err := repo.rejectSubmodules(base); err != nil {
			return err
		}
		if _, err := repo.git("checkout", "--detach", base); err != nil {
			return err
		}
		if err := replaceWorktree(work, filepath.Join(s.Path, name)); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(work, sourceManifest)); err != nil {
			return err
		}
		if _, err := repo.git("add", "-f", "-A"); err != nil {
			return err
		}
		if _, err := repo.git("commit", "--allow-empty", "-m", "Local skill snapshot"); err != nil {
			return err
		}
		if _, err := repo.git("merge", "--no-ff", "--no-edit", revision); err != nil {
			return fmt.Errorf("%w; stored skill was not changed: %w", ErrUpstreamConflict, err)
		}
	}
	source.Commit = revision
	return s.installMerged(tmp, work, name, source)
}

// syncSkillFolder merges the changes of one skill folder into the stored skill,
// ignoring the rest of the repository.
func (s *Store) syncSkillFolder(tmp, name string, source Upstream) error {
	work := checkoutDir(tmp, source.URL)
	repo, err := cloneUpstream(source.URL, work)
	if err != nil {
		return err
	}
	revision, err := repo.resolveRef(source.Ref)
	if err != nil {
		return err
	}
	if revision == source.Commit {
		return nil
	}
	if err := repo.checkoutRevision(revision); err != nil {
		return err
	}
	skill, err := ResolveRelocatedSkill(work, source.SkillPath, cmp.Or(source.SkillName, name))
	if err != nil {
		return err
	}
	folderHash, err := repo.treeHash(revision, skill.FolderPath)
	if err != nil {
		return err
	}
	incoming := filepath.Join(tmp, "incoming")
	if err := exportSkillFolder(work, skill.FolderPath, incoming); err != nil {
		return err
	}
	computed, err := skillslock.ComputeSkillFolderHash(incoming, "")
	if err != nil {
		return err
	}
	// The content hash also covers linked files outside the folder. It only
	// describes the source once a commit was merged.
	if source.FolderHash == folderHash && skill.SkillPath == source.SkillPath &&
		(source.Commit == "" || source.ComputedHash == "" || source.ComputedHash == computed) {
		return nil
	}

	folder := skillFolder(source.SkillPath)
	var base string
	if source.Commit != "" {
		if base, err = repo.revision(source.Commit); err != nil {
			return fmt.Errorf("previous upstream version is no longer available: %w", err)
		}
	} else if base, folder, err = repo.installedRevision(tmp, revision, source, []string{folder, skill.FolderPath}); err != nil {
		return err
	}
	if err := repo.rejectSubmodules(base); err != nil {
		return err
	}
	if _, err := repo.git("checkout", "--detach", base); err != nil {
		return err
	}
	previous := filepath.Join(tmp, "previous")
	if err := exportSkillFolder(work, folder, previous); err != nil {
		return fmt.Errorf("previous upstream version is no longer available: %w", err)
	}
	if _, err := os.Lstat(filepath.Join(incoming, sourceManifest)); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("upstream skill contains the reserved file %s", sourceManifest)
	}
	local := filepath.Join(s.Path, name)
	if err := dropUninstalledFiles(local, previous, incoming); err != nil {
		return err
	}

	commit := func(from, message string) (string, error) {
		if err := replaceWorktree(work, from); err != nil {
			return "", err
		}
		if err := os.Remove(filepath.Join(work, sourceManifest)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if _, err := repo.git("add", "-f", "-A"); err != nil {
			return "", err
		}
		if _, err := repo.git("commit", "--allow-empty", "-m", message); err != nil {
			return "", err
		}
		return repo.revision("HEAD")
	}
	ancestor, err := commit(previous, "Upstream base")
	if err != nil {
		return err
	}
	ours, err := commit(local, "Local skill snapshot")
	if err != nil {
		return err
	}
	if _, err := repo.git("checkout", "--detach", ancestor); err != nil {
		return err
	}
	theirs, err := commit(incoming, "Upstream skill")
	if err != nil {
		return err
	}
	if _, err := repo.git("checkout", "--detach", ours); err != nil {
		return err
	}
	if _, err := repo.git("merge", "--no-ff", "--no-edit", theirs); err != nil {
		return fmt.Errorf("%w; stored skill was not changed: %w", ErrUpstreamConflict, err)
	}
	source.Commit, source.SkillPath, source.FolderHash, source.ComputedHash = revision, skill.SkillPath, folderHash, computed
	return s.installMerged(tmp, work, name, source)
}

// installedRevision finds the commit a skill without a recorded one was
// installed from, by the hashes its lockfile and import recorded.
func (repo *Store) installedRevision(tmp, revision string, source Upstream, folders []string) (string, string, error) {
	const treeHistory, contentHistory = 200, 50
	for _, folder := range slices.Compact(folders) {
		args := []string{"log", "--format=%H", "-n", strconv.Itoa(treeHistory), revision, "--"}
		if folder != "" {
			args = append(args, folder)
		}
		log, err := repo.git(args...)
		if err != nil {
			return "", "", err
		}
		commits := strings.Fields(log)
		if source.FolderHash != "" {
			for _, commit := range commits {
				if tree, err := repo.treeHash(commit, folder); err == nil && tree == source.FolderHash {
					return commit, folder, nil
				}
			}
		}
		if source.ComputedHash == "" {
			continue
		}
		for _, commit := range commits[:min(len(commits), contentHistory)] {
			if _, err := repo.git("checkout", "--detach", commit); err != nil {
				return "", "", err
			}
			candidate := filepath.Join(tmp, "history")
			// A commit without the folder is not the installed version.
			if exportSkillFolder(repo.Path, folder, candidate) == nil {
				hash, err := skillslock.ComputeSkillFolderHash(candidate, "")
				if err == nil && hash == source.ComputedHash {
					return commit, folder, os.RemoveAll(candidate)
				}
			}
			if err := os.RemoveAll(candidate); err != nil {
				return "", "", err
			}
		}
	}
	return "", "", fmt.Errorf("%w: the upstream version this skill was installed from cannot be identified; stored skill was not changed", ErrUpstreamConflict)
}

// dropUninstalledFiles removes from both upstream versions the files the skills
// CLI never installs and local lacks, so their absence is not a local deletion.
func dropUninstalledFiles(local, previous, incoming string) error {
	var absent []string
	err := filepath.WalkDir(previous, func(file string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(previous, file)
		if err != nil || !skillslock.IsExcludedPath(rel) {
			return err
		}
		if _, err := os.Lstat(filepath.Join(local, rel)); errors.Is(err, os.ErrNotExist) {
			absent = append(absent, rel)
		} else if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, rel := range absent {
		for _, dir := range []string{previous, incoming} {
			if err := os.Remove(filepath.Join(dir, rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
