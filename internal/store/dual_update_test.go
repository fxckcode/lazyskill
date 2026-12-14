package store

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
)

// gitHubStub is an offline GitHub API. reply returns a status and a tree for an
// endpoint such as "own/repo/HEAD" made with the given Authorization header.
type gitHubStub struct {
	mu    sync.Mutex
	calls []string
}

func newGitHubStub(t *testing.T, reply func(target, auth string, w http.ResponseWriter) (int, *GitHubRepoTree)) *gitHubStub {
	t.Helper()
	stub := &gitHubStub{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := strings.Replace(strings.TrimPrefix(r.URL.Path, "/repos/"), "/git/trees/", "/", 1)
		auth := r.Header.Get("Authorization")
		stub.mu.Lock()
		stub.calls = append(stub.calls, strings.TrimSpace(target+" "+auth))
		stub.mu.Unlock()
		if r.URL.Query().Get("recursive") != "1" || r.Header.Get("Accept") != "application/vnd.github.v3+json" {
			t.Errorf("unexpected request %s %q", r.URL, r.Header.Get("Accept"))
		}
		status, tree := reply(target, auth, w)
		w.WriteHeader(status)
		if tree != nil {
			_ = json.NewEncoder(w).Encode(tree)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("SKILLS_GITHUB_API_URL", server.URL)
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Cleanup(SetGitHubCLIRunner(func(context.Context, string) ([]byte, error) {
		return nil, errors.New("gh is not expected")
	}))
	return stub
}

func (s *gitHubStub) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func stubTree(entries ...GitHubTreeEntry) *GitHubRepoTree {
	return &GitHubRepoTree{SHA: "root", Tree: append([]GitHubTreeEntry{}, entries...)}
}

func TestSkillFolderHashFromTree(t *testing.T) {
	tree := *stubTree(
		GitHubTreeEntry{Path: "skills/Alpha", Type: "tree", SHA: "upper"},
		GitHubTreeEntry{Path: "skills/beta", Type: "tree", SHA: "exact"},
		GitHubTreeEntry{Path: "skills/Beta", Type: "tree", SHA: "other"},
		GitHubTreeEntry{Path: "skills/file", Type: "blob", SHA: "blob"},
	)
	for path, want := range map[string]string{
		"SKILL.md": "root", "": "root", "skill.md": "root",
		"skills/beta/SKILL.md": "exact", `skills\beta\skill.MD`: "exact", "skills/beta": "exact",
		"skills/alpha/SKILL.md": "upper",
		"skills/BETA/SKILL.md":  "", "skills/file/SKILL.md": "", "skills/nope/SKILL.md": "",
	} {
		if got, ok := SkillFolderHashFromTree(tree, path); got != want || ok != (want != "") {
			t.Errorf("SkillFolderHashFromTree(%q) = %q, %v; want %q", path, got, ok, want)
		}
	}
}

func TestBuildGitHubCompareURL(t *testing.T) {
	before, after := strings.Repeat("a", 40), strings.Repeat("b", 40)
	want := "https://github.com/own/repo/compare/" + before + "..." + after
	for _, tt := range []struct{ source, url, old, new, want string }{
		{"own/repo", "https://github.com/own/repo.git", before, after, want},
		{"own/repo", "git@github.com:own/repo.git", before, after, want},
		{"own/repo", "ssh://git@github.com/own/repo", before, after, want},
		{"own/repo", "", before, after, want},
		{"own/repo", "https://gitlab.com/own/repo.git", before, after, ""},
		{"own/repo", "https://github.example.com/own/repo.git", before, after, ""},
		{"own/repo", t.TempDir(), before, after, ""},
		{"own/repo", "https://github.com/own/repo.git", "", after, ""},
		{"own/repo", "https://github.com/own/repo.git", before, "abc1234", ""},
		{"own/repo", "https://github.com/own/repo.git", before, before, ""},
		{"nonsense", "", before, after, ""},
	} {
		if got := BuildGitHubCompareURL(tt.source, tt.url, tt.old, tt.new); got != tt.want {
			t.Errorf("compare(%q, %q, %q, %q) = %q, want %q", tt.source, tt.url, tt.old, tt.new, got, tt.want)
		}
	}
}

func TestFetchGitHubRepoTreeAuthLadder(t *testing.T) {
	ok := stubTree()
	t.Run("anonymous then token", func(t *testing.T) {
		stub := newGitHubStub(t, func(_, auth string, _ http.ResponseWriter) (int, *GitHubRepoTree) {
			if auth == "" {
				return 404, nil
			}
			return 200, ok
		})
		t.Setenv("GITHUB_TOKEN", "first")
		t.Setenv("GH_TOKEN", "second")
		tree, err := FetchGitHubRepoTree(context.Background(), "own/repo", "")
		if err != nil || tree.SHA != "root" || tree.Branch != "HEAD" {
			t.Fatalf("tree = %+v, %v", tree, err)
		}
		if got := stub.seen(); !slices.Equal(got, []string{"own/repo/HEAD", "own/repo/HEAD Bearer first"}) {
			t.Fatalf("calls = %q", got)
		}
	})
	t.Run("rate limit falls back to gh", func(t *testing.T) {
		stub := newGitHubStub(t, func(_, _ string, w http.ResponseWriter) (int, *GitHubRepoTree) {
			w.Header().Set("X-RateLimit-Remaining", "0")
			return 403, nil
		})
		var endpoints []string
		t.Cleanup(SetGitHubCLIRunner(func(_ context.Context, endpoint string) ([]byte, error) {
			endpoints = append(endpoints, endpoint)
			return json.Marshal(ok)
		}))
		tree, err := FetchGitHubRepoTree(context.Background(), "own/repo", "refs/heads/dev/x")
		if err != nil || tree.SHA != "root" {
			t.Fatalf("tree = %+v, %v", tree, err)
		}
		if len(stub.seen()) != 1 || !slices.Equal(endpoints, []string{"repos/own/repo/git/trees/dev%2Fx?recursive=1"}) {
			t.Fatalf("calls = %q, gh = %q", stub.seen(), endpoints)
		}
	})
	t.Run("server errors do not use credentials", func(t *testing.T) {
		stub := newGitHubStub(t, func(_, _ string, _ http.ResponseWriter) (int, *GitHubRepoTree) { return 500, nil })
		t.Setenv("GITHUB_TOKEN", "secret-token")
		_, err := FetchGitHubRepoTree(context.Background(), "own/repo", "")
		if err == nil || strings.Contains(err.Error(), "secret-token") {
			t.Fatalf("err = %v", err)
		}
		if got := stub.seen(); !slices.Equal(got, []string{"own/repo/HEAD", "own/repo/main", "own/repo/master"}) {
			t.Fatalf("calls = %q", got)
		}
	})
	t.Run("invalid repository", func(t *testing.T) {
		stub := newGitHubStub(t, func(_, _ string, _ http.ResponseWriter) (int, *GitHubRepoTree) { return 200, ok })
		for _, repo := range []string{"", "own", "own/repo/x", "../repo", "own/..", "own/re?po"} {
			if _, err := FetchGitHubRepoTree(context.Background(), repo, ""); err == nil {
				t.Errorf("accepted %q", repo)
			}
		}
		if len(stub.seen()) != 0 {
			t.Fatalf("calls = %q", stub.seen())
		}
	})
}

func TestGitHubRateLimitIsRememberedInABatch(t *testing.T) {
	stub := newGitHubStub(t, func(_, auth string, _ http.ResponseWriter) (int, *GitHubRepoTree) {
		if auth == "" {
			return 429, nil
		}
		return 200, stubTree()
	})
	t.Setenv("GH_TOKEN", "tok")
	client := newGitHubClient()
	for _, repo := range []string{"own/a", "own/b", "own/a"} {
		if _, err := client.tree(context.Background(), repo, "main"); err != nil {
			t.Fatal(err)
		}
	}
	if got := stub.seen(); !slices.Equal(got, []string{"own/a/main", "own/a/main Bearer tok", "own/b/main Bearer tok"}) {
		t.Fatalf("calls = %q", got)
	}
}

// asGitHubSource relabels a stored skill as installed from github.com/own/repo,
// keeping the local repository as the Git URL.
func asGitHubSource(t *testing.T, s *Store, key string) Upstream {
	t.Helper()
	source := readSource(t, s, key)
	source.Source, source.SourceType = "own/repo", SourceGitHub
	data, err := json.MarshalIndent(source, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(s.Path, key, sourceManifest), string(data))
	if err := s.UpdateSkill(key, "github source"); err != nil {
		t.Fatal(err)
	}
	return source
}

func changeSkill(t *testing.T, repo *Store, name, body string) string {
	t.Helper()
	writeFile(t, filepath.Join(repo.Path, "skills", name, "SKILL.md"), skillDoc(name, body))
	return commitAll(t, repo, name+" "+body)
}

func TestFolderCheckHasNoMonorepoFalsePositive(t *testing.T) {
	upstream, s, _ := installAlpha(t)
	before := readSource(t, s, "alpha")
	head := changeSkill(t, upstream, "beta", "changed")
	result, err := s.CheckUpstream("alpha")
	if err != nil || result.State != CheckUpToDate || result.RemoteCommit != head || result.CurrentCommit != before.Commit ||
		result.SkillPath != "skills/alpha/SKILL.md" || result.RemoteFolderHash != before.FolderHash || result.CompareURL != "" {
		t.Fatalf("unrelated change = %+v, %v", result, err)
	}
	changeSkill(t, upstream, "alpha", "remote")
	result, err = s.CheckUpstream("alpha")
	if err != nil || result.State != CheckUpdateAvailable || result.RemoteFolderHash == before.FolderHash || result.CurrentFolderHash != before.FolderHash {
		t.Fatalf("own change = %+v, %v", result, err)
	}
	if after := readSource(t, s, "alpha"); after != before {
		t.Fatalf("check changed the store: %+v", after)
	}
}

func TestCheckAllFetchesOneTreePerRepositoryAndRef(t *testing.T) {
	upstream := monoRepo(t)
	s := New(filepath.Join(t.TempDir(), "s"))
	hashes := map[string]string{}
	for _, name := range []string{"alpha", "beta"} {
		if _, err := s.InstallFromSource(upstream.Path, InstallOptions{Skill: name}); err != nil {
			t.Fatal(err)
		}
		hashes[name] = asGitHubSource(t, s, name).FolderHash
	}
	changeSkill(t, upstream, "beta", "changed")
	stub := newGitHubStub(t, func(_, _ string, _ http.ResponseWriter) (int, *GitHubRepoTree) {
		return 200, stubTree(
			GitHubTreeEntry{Path: "skills/alpha", Type: "tree", SHA: hashes["alpha"]},
			GitHubTreeEntry{Path: "skills/beta", Type: "tree", SHA: "moved"},
		)
	})
	results, err := s.CheckAllUpstreamsWithLocksContext(context.Background(), t.TempDir(), t.TempDir())
	if err != nil || len(results) != 2 || results[0].State != CheckUpToDate || results[1].State != CheckUpdateAvailable ||
		results[1].RemoteFolderHash != "moved" || results[0].ManagedBy != ManagedByLazyskill {
		t.Fatalf("results = %+v, %v", results, err)
	}
	if got := stub.seen(); !slices.Equal(got, []string{"own/repo/HEAD"}) {
		t.Fatalf("calls = %q", got)
	}
}

// lockedRepo is a skill installed by the skills CLI in the canonical directory,
// linked from the Claude directory when links are available.
type lockedRepo struct {
	upstream       *Store
	home, project  string
	scope, dir     string
	link, lockPath string
}

func newLockedRepo(t *testing.T, scope string) *lockedRepo {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", "")
	upstream := monoRepo(t)
	l := &lockedRepo{upstream: upstream, home: t.TempDir(), project: t.TempDir(), scope: scope}
	base, lock := l.home, skillslock.GlobalLockPath(l.home)
	if scope == agents.Project {
		base, lock = l.project, skillslock.LocalLockPath(l.project)
	}
	l.dir, l.lockPath = filepath.Join(base, ".agents", "skills", "alpha"), lock
	source := filepath.Join(upstream.Path, "skills", "alpha")
	writeTree(t, l.dir, map[string]string{"SKILL.md": skillDoc("alpha", "one\n\ntwo\n\nthree"), "notes.txt": "alpha notes\n"})
	hash, err := skillslock.ComputeSkillFolderHash(source, "")
	if err != nil {
		t.Fatal(err)
	}
	if scope == agents.Project {
		err = skillslock.UpsertLocalLockEntries(l.project, map[string]skillslock.LocalLockEntry{"alpha": {
			Source: "own/repo", SourceType: SourceGit, SourceURL: upstream.Path, SkillPath: "skills/alpha/SKILL.md",
			ComputedHash: hash, Extra: map[string]json.RawMessage{"custom": json.RawMessage(`"kept"`)},
		}})
	} else {
		err = skillslock.UpsertGlobalLockEntries(l.home, map[string]skillslock.GlobalLockEntry{"alpha": {
			Source: "own/repo", SourceType: SourceGit, SourceURL: upstream.Path, SkillPath: "skills/alpha/SKILL.md",
			SkillFolderHash: gitRun(t, upstream, "rev-parse", "HEAD:skills/alpha"),
			Extra:           map[string]json.RawMessage{"custom": json.RawMessage(`"kept"`)},
		}})
	}
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, ".claude", "skills", "alpha")
	if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(l.dir, link); err == nil {
		l.link = link
	}
	return l
}

func (l *lockedRepo) lockBytes(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(l.lockPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (l *lockedRepo) update(force bool) (UpstreamUpdateResult, error) {
	return UpdateLockedSkill(l.home, l.project, l.scope, "alpha", force)
}

func TestUpdateLockedProjectSkill(t *testing.T) {
	l := newLockedRepo(t, agents.Project)
	original := l.lockBytes(t)
	changeSkill(t, l.upstream, "beta", "changed")
	result, err := l.update(false)
	if err != nil || result.Outcome != UpstreamUpToDate || l.lockBytes(t) != original {
		t.Fatalf("unrelated change = %+v, %v", result, err)
	}

	head := changeSkill(t, l.upstream, "alpha", "remote")
	writeFile(t, filepath.Join(l.upstream.Path, "skills", "alpha", "metadata.json"), "{}")
	head = commitAll(t, l.upstream, "metadata")
	writeFile(t, filepath.Join(l.dir, "notes.txt"), "local edit\n")
	if _, err := l.update(false); !errors.Is(err, ErrSkillDirty) {
		t.Fatalf("modified update = %v, want dirty", err)
	}
	assertContent(t, filepath.Join(l.dir, "notes.txt"), "local edit\n")
	assertContent(t, filepath.Join(l.dir, "SKILL.md"), skillDoc("alpha", "one\n\ntwo\n\nthree"))
	if l.lockBytes(t) != original {
		t.Fatal("a refused update changed the lockfile")
	}

	result, err = l.update(true)
	if err != nil || result.Outcome != UpstreamUpdated || result.Commit != head {
		t.Fatalf("forced update = %+v, %v", result, err)
	}
	assertContent(t, filepath.Join(l.dir, "SKILL.md"), skillDoc("alpha", "remote"))
	assertContent(t, filepath.Join(l.dir, "notes.txt"), "alpha notes\n")
	if _, err := os.Lstat(filepath.Join(l.dir, "metadata.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("metadata.json was installed: %v", err)
	}
	if l.link != "" {
		assertContent(t, filepath.Join(l.link, "SKILL.md"), skillDoc("alpha", "remote"))
	}
	lock, err := skillslock.ReadLocalLock(l.project)
	if err != nil {
		t.Fatal(err)
	}
	entry := lock.Skills["alpha"]
	if entry.Commit != head || string(entry.Extra["custom"]) != `"kept"` || entry.SourceURL != l.upstream.Path ||
		skillslock.GetLockedSkillState(l.project, "alpha", entry, "") != skillslock.StateTracked {
		t.Fatalf("entry = %+v", entry)
	}
	leftovers, err := filepath.Glob(filepath.Join(l.project, ".agents", ".lazyskill-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("leftovers = %v, %v", leftovers, err)
	}
}

func TestUpdateLockedGlobalSkillKeepsPreferences(t *testing.T) {
	l := newLockedRepo(t, agents.Global)
	lock, err := skillslock.ReadGlobalLock(l.home)
	if err != nil {
		t.Fatal(err)
	}
	lock.Dismissed = map[string]bool{"findSkillsPrompt": true}
	lock.LastSelectedAgents = []string{"claude-code"}
	if err := skillslock.WriteGlobalLock(l.lockPath, lock); err != nil {
		t.Fatal(err)
	}
	installedAt := lock.Skills["alpha"].InstalledAt
	original := l.lockBytes(t)

	changeSkill(t, l.upstream, "beta", "changed")
	writeFile(t, filepath.Join(l.dir, "notes.txt"), "local edit\n")
	result, err := l.update(false)
	if err != nil || result.Outcome != UpstreamUpToDate || l.lockBytes(t) != original {
		t.Fatalf("unrelated change = %+v, %v", result, err)
	}
	assertContent(t, filepath.Join(l.dir, "notes.txt"), "local edit\n")

	head := changeSkill(t, l.upstream, "alpha", "remote")
	result, err = l.update(false)
	if err != nil || result.Outcome != UpstreamUpdated || result.Commit != head {
		t.Fatalf("update = %+v, %v", result, err)
	}
	assertContent(t, filepath.Join(l.dir, "SKILL.md"), skillDoc("alpha", "remote"))
	if l.link != "" {
		assertContent(t, filepath.Join(l.link, "SKILL.md"), skillDoc("alpha", "remote"))
	}
	lock, err = skillslock.ReadGlobalLock(l.home)
	if err != nil {
		t.Fatal(err)
	}
	entry := lock.Skills["alpha"]
	if entry.SkillFolderHash != gitRun(t, l.upstream, "rev-parse", "HEAD:skills/alpha") || entry.InstalledAt != installedAt ||
		string(entry.Extra["custom"]) != `"kept"` || !lock.Dismissed["findSkillsPrompt"] || !slices.Equal(lock.LastSelectedAgents, []string{"claude-code"}) {
		t.Fatalf("lock = %+v", lock)
	}
}

func TestUpdateLockedSkillRestoresFilesWhenTheLockfileCannotBeWritten(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores read-only files")
	}
	l := newLockedRepo(t, agents.Project)
	original := l.lockBytes(t)
	changeSkill(t, l.upstream, "alpha", "remote")
	if err := os.Chmod(l.lockPath, 0400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(l.lockPath, 0600) })
	if _, err := l.update(false); err == nil {
		t.Fatal("updated without recording it")
	}
	assertContent(t, filepath.Join(l.dir, "SKILL.md"), skillDoc("alpha", "one\n\ntwo\n\nthree"))
	if l.lockBytes(t) != original {
		t.Fatal("lockfile changed")
	}
	leftovers, err := filepath.Glob(filepath.Join(l.project, ".agents", ".lazyskill-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("leftovers = %v, %v", leftovers, err)
	}
}

func TestUpdateLockedGlobalSkillKeepsItsOwnRepository(t *testing.T) {
	l := newLockedRepo(t, agents.Global)
	writeFile(t, filepath.Join(l.dir, ".git", "HEAD"), "ref: refs/heads/main\n")
	changeSkill(t, l.upstream, "alpha", "remote")
	if _, err := l.update(false); !errors.Is(err, ErrSkillDirty) {
		t.Fatalf("update = %v, want dirty", err)
	}
	assertContent(t, filepath.Join(l.dir, ".git", "HEAD"), "ref: refs/heads/main\n")
}

func TestUpdateLockedGlobalSkillRestoresAMissingManifest(t *testing.T) {
	l := newLockedRepo(t, agents.Global)
	if err := os.RemoveAll(l.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(l.dir, 0755); err != nil {
		t.Fatal(err)
	}
	result, err := l.update(false)
	if err != nil || result.Outcome != UpstreamUpdated {
		t.Fatalf("update = %+v, %v", result, err)
	}
	assertContent(t, filepath.Join(l.dir, "SKILL.md"), skillDoc("alpha", "one\n\ntwo\n\nthree"))
}

func TestUpdateLockedRenamedSkill(t *testing.T) {
	l := newLockedRepo(t, agents.Project)
	dir := filepath.Join(l.project, ".agents", "skills", "other")
	// The skills CLI only rewrites the name of a renamed skill.
	renamed := func(body string) string {
		return strings.Replace(skillDoc("alpha", body), "name: alpha", "name: other", 1)
	}
	writeTree(t, dir, map[string]string{"SKILL.md": renamed("one\n\ntwo\n\nthree"), "notes.txt": "alpha notes\n"})
	hash, err := skillslock.ComputeSkillFolderHash(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := skillslock.UpsertLocalLockEntries(l.project, map[string]skillslock.LocalLockEntry{"other": {
		Source: "own/repo", SourceType: SourceGit, SourceURL: l.upstream.Path, SkillPath: "skills/alpha/SKILL.md",
		SkillName: "alpha", ComputedHash: hash,
	}}); err != nil {
		t.Fatal(err)
	}
	result, err := CheckLockedSkill(context.Background(), l.home, l.project, agents.Project, "other")
	if err != nil || result.State != CheckUpToDate {
		t.Fatalf("renamed check = %+v, %v", result, err)
	}
	changeSkill(t, l.upstream, "alpha", "remote")
	update, err := UpdateLockedSkill(l.home, l.project, agents.Project, "other", false)
	if err != nil || update.Outcome != UpstreamUpdated {
		t.Fatalf("update = %+v, %v", update, err)
	}
	assertContent(t, filepath.Join(dir, "SKILL.md"), renamed("remote"))
	lock, err := skillslock.ReadLocalLock(l.project)
	if err != nil {
		t.Fatal(err)
	}
	if entry := lock.Skills["other"]; entry.SkillName != "alpha" || skillslock.GetLockedSkillState(l.project, "other", entry, "") != skillslock.StateTracked {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestUpdateLockedCopyInstall(t *testing.T) {
	l := newLockedRepo(t, agents.Project)
	if l.link != "" {
		if err := os.Remove(l.link); err != nil {
			t.Fatal(err)
		}
	}
	copyDir := filepath.Join(l.project, ".claude", "skills", "alpha")
	if err := os.Rename(l.dir, copyDir); err != nil {
		t.Fatal(err)
	}
	lock, err := skillslock.ReadLocalLock(l.project)
	if err != nil {
		t.Fatal(err)
	}
	entry := lock.Skills["alpha"]
	entry.InstallMode = "copy"
	if err := skillslock.UpsertLocalLockEntries(l.project, map[string]skillslock.LocalLockEntry{"alpha": entry}); err != nil {
		t.Fatal(err)
	}
	changeSkill(t, l.upstream, "alpha", "remote")
	result, err := l.update(false)
	if err != nil || result.Outcome != UpstreamUpdated {
		t.Fatalf("update = %+v, %v", result, err)
	}
	assertContent(t, filepath.Join(copyDir, "SKILL.md"), skillDoc("alpha", "remote"))
	if _, err := os.Lstat(l.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("canonical directory was created for a copy install: %v", err)
	}
}

func TestUpdateLockedSkillRefusals(t *testing.T) {
	l := newLockedRepo(t, agents.Project)
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, ".git", "a\x00b"} {
		if _, err := UpdateLockedSkill(l.home, l.project, agents.Project, name, true); !errors.Is(err, ErrInvalidSkillName) {
			t.Errorf("%q = %v, want invalid name", name, err)
		}
	}
	if _, err := UpdateLockedSkill(l.home, l.project, agents.Project, "nope", false); !errors.Is(err, ErrNoUpstream) {
		t.Errorf("missing entry = %v", err)
	}
	if err := skillslock.UpsertLocalLockEntries(l.project, map[string]skillslock.LocalLockEntry{
		"local": {Source: l.upstream.Path, SourceType: "local", ComputedHash: "x"},
		"npm":   {Source: "pkg", SourceType: "node_modules", ComputedHash: "x"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"local", "npm"} {
		if _, err := UpdateLockedSkill(l.home, l.project, agents.Project, name, true); !errors.Is(err, ErrNoUpstream) {
			t.Errorf("%s = %v, want no upstream", name, err)
		}
	}
	// A canonical directory that links into the store belongs to lazyskill.
	if l.link == "" {
		return
	}
	stored := filepath.Join(t.TempDir(), "stored")
	writeTree(t, stored, map[string]string{"SKILL.md": "stored\n"})
	if err := os.RemoveAll(l.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(stored, l.dir); err != nil {
		t.Fatal(err)
	}
	changeSkill(t, l.upstream, "alpha", "remote")
	if _, err := l.update(true); err == nil {
		t.Fatal("updated through a link")
	}
	assertContent(t, filepath.Join(stored, "SKILL.md"), "stored\n")
}

func TestCheckAllWithLocksIsReadOnly(t *testing.T) {
	l := newLockedRepo(t, agents.Project)
	global := gitRun(t, l.upstream, "rev-parse", "HEAD:skills/beta")
	if err := skillslock.UpsertGlobalLockEntries(l.home, map[string]skillslock.GlobalLockEntry{
		"beta":   {Source: "own/repo", SourceType: SourceGit, SourceURL: l.upstream.Path, SkillPath: "skills/beta/SKILL.md", SkillFolderHash: global},
		"legacy": {Source: "own/repo", SourceType: SourceGit, SourceURL: l.upstream.Path},
		"site":   {Source: "example.com", SourceType: "well-known", SourceURL: "https://example.com"},
		"stored": {Source: "own/repo", SourceType: SourceGit, SourceURL: l.upstream.Path, SkillPath: "skills/beta/SKILL.md"},
	}); err != nil {
		t.Fatal(err)
	}
	s := New(filepath.Join(t.TempDir(), "s"))
	// A plain folder in the store: nothing may initialize Git there.
	writeTree(t, s.Path, map[string]string{"stored/SKILL.md": "stored\n"})
	// Only a canonical directory that resolves into the store makes a stored
	// skill cover the lockfile entry of its name.
	canonical := filepath.Join(l.home, ".agents", "skills", "stored")
	if err := os.MkdirAll(filepath.Dir(canonical), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(s.Path, "stored"), canonical); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	projectLock, err := os.ReadFile(skillslock.LocalLockPath(l.project))
	if err != nil {
		t.Fatal(err)
	}
	globalLock, err := os.ReadFile(skillslock.GlobalLockPath(l.home))
	if err != nil {
		t.Fatal(err)
	}
	changeSkill(t, l.upstream, "alpha", "remote")

	results, err := s.CheckAllUpstreamsWithLocksContext(context.Background(), l.home, l.project)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, result := range results {
		got = append(got, strings.Join(strings.Fields(result.ManagedBy+" "+result.LockScope+" "+result.Key+" "+string(result.State)), " "))
	}
	want := []string{
		"lazyskill stored no_source",
		"skills-project project alpha update_available",
		"skills-global global beta up_to_date",
		"skills-global global legacy no_source",
		"skills-global global site no_source",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("results = %q, want %q", got, want)
	}
	assertContent(t, skillslock.LocalLockPath(l.project), string(projectLock))
	assertContent(t, skillslock.GlobalLockPath(l.home), string(globalLock))
	if _, err := os.Stat(filepath.Join(s.Path, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check initialized the store: %v", err)
	}
}

func TestUpdateSelectedSourcesDispatchesByOwner(t *testing.T) {
	l := newLockedRepo(t, agents.Project)
	s := New(filepath.Join(t.TempDir(), "s"))
	if _, err := s.InstallFromSource(l.upstream.Path, InstallOptions{Skill: "beta"}); err != nil {
		t.Fatal(err)
	}
	changeSkill(t, l.upstream, "alpha", "remote")
	changeSkill(t, l.upstream, "beta", "remote")
	targets, err := s.AllUpdateTargets(l.home, l.project)
	want := []UpdateTarget{{Key: "beta", ManagedBy: ManagedByLazyskill}, {Key: "alpha", ManagedBy: ManagedBySkillsProject, LockScope: agents.Project}}
	if err != nil || !slices.Equal(targets, want) {
		t.Fatalf("targets = %+v, %v", targets, err)
	}
	results, err := s.UpdateSelectedSources(l.home, l.project, targets, false)
	if err != nil || len(results) != 2 || results[0].Outcome != BatchUpdated || results[1].Outcome != BatchUpdated ||
		results[1].ManagedBy != ManagedBySkillsProject || results[1].LockScope != agents.Project {
		t.Fatalf("results = %+v, %v", results, err)
	}
	assertContent(t, filepath.Join(s.Path, "beta", "SKILL.md"), skillDoc("beta", "remote"))
	assertContent(t, filepath.Join(l.dir, "SKILL.md"), skillDoc("alpha", "remote"))
}
