package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
}

func (s *Store) CheckUpstream(name string) (UpstreamCheckResult, error) {
	return s.CheckUpstreamContext(context.Background(), name)
}

func (s *Store) CheckUpstreamContext(ctx context.Context, name string) (result UpstreamCheckResult, err error) {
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
	remote, err := gitRemote(source.URL)
	if err != nil {
		return result, err
	}
	refs := []string{"HEAD"}
	if source.Ref != "" {
		refs = []string{source.Ref}
		if !strings.HasPrefix(source.Ref, "refs/") {
			refs = []string{"refs/heads/" + source.Ref, source.Ref}
		}
	}
	args := append([]string{"-c", "protocol.ext.allow=never", "ls-remote", "--", remote}, refs...)
	cmd := exec.CommandContext(ctx, "git", args...)
	isolateGit(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return result, fmt.Errorf("check upstream: %w: %s", err, strings.TrimSpace(string(output)))
	}
	lines := strings.Split(string(output), "\n")
	for _, ref := range refs {
		for _, line := range lines {
			fields := strings.Fields(line)
			if len(fields) >= 2 && (fields[1] == ref || (!strings.HasPrefix(ref, "refs/") && strings.HasSuffix(fields[1], "/"+ref))) {
				result.RemoteCommit = fields[0]
				break
			}
		}
		if result.RemoteCommit != "" {
			break
		}
	}
	if result.RemoteCommit == "" {
		return result, fmt.Errorf("upstream ref %q not found", source.Ref)
	}
	result.State = CheckUpdateAvailable
	if result.RemoteCommit == source.Commit {
		result.State = CheckUpToDate
	}
	return result, nil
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
			joined = errors.Join(joined, fmt.Errorf("%s: %w", key, err))
		}
		results = append(results, result)
	}
	return results, joined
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
		if updated.Commit == source.Commit {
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

func (s *Store) syncUpstream(name string, source Upstream) error {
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
	work := filepath.Join(tmp, "checkout")
	args := []string{"-c", "protocol.ext.allow=never", "clone", "--no-checkout", "-c", "core.autocrlf=false", "--", remote, work}
	cmd := exec.Command("git", args...)
	isolateGit(cmd)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("clone upstream: %w: %s", err, strings.TrimSpace(string(output)))
	}
	repo := New(work)
	repo.isolated = true
	ref := source.Ref
	if ref == "" {
		ref = "HEAD"
	}
	lookup := ref
	if strings.HasPrefix(ref, "refs/heads/") {
		lookup = "refs/remotes/origin/" + strings.TrimPrefix(ref, "refs/heads/")
	}
	revision, err := repo.revision(lookup)
	if err != nil && source.Ref != "" && !strings.HasPrefix(ref, "refs/") {
		revision, err = repo.revision("refs/remotes/origin/" + ref)
	}
	if err != nil {
		return err
	}
	if revision == source.Commit {
		return nil
	}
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
	if source.Commit == "" {
		if source.Ref != "" {
			tag, tagErr := repo.revision("refs/tags/" + strings.TrimPrefix(ref, "refs/tags/"))
			source.Pinned = (tagErr == nil && tag == revision) || (len(ref) >= 7 && strings.HasPrefix(revision, ref))
		}
		if _, err := repo.git("checkout", "--detach", revision); err != nil {
			return err
		}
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
		local := filepath.Join(s.Path, name)
		if err := copyTree(local, work); err != nil {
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
	if err := os.Rename(filepath.Join(work, ".git"), filepath.Join(tmp, "upstream.git")); err != nil {
		return err
	}
	source.Commit = revision
	data, err := json.MarshalIndent(source, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(work, sourceManifest), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("write reserved upstream metadata: %w", err)
	}
	_, err = file.Write(data)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	destination := filepath.Join(s.Path, name)
	_, err = os.Lstat(destination)
	return s.importSkill(name, work, false, err == nil)
}
