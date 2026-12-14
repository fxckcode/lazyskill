package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

func TestReadOnlyOperationsDoNotInitializeStore(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	s := New(filepath.Join(t.TempDir(), "unmanaged"))
	writeFile(t, filepath.Join(s.Path, "guide", "SKILL.md"), "# Guide")
	if history, err := s.History("guide"); err != nil || len(history) != 0 {
		t.Fatalf("history = %v, %v", history, err)
	}
	if dirty, err := s.IsDirty("guide"); err != nil || dirty {
		t.Fatalf("dirty = %v, %v", dirty, err)
	}
	for _, check := range []func() (string, error){
		func() (string, error) { return s.WorkingDiff("guide") },
		func() (string, error) { return s.Diff("guide", "HEAD") },
		func() (string, error) { return s.DiffRange("guide", "HEAD", "HEAD") },
	} {
		if result, err := check(); err != nil || result != "" {
			t.Fatalf("diff = %q, %v", result, err)
		}
	}
	if issues, err := s.Doctor(home, project); err != nil || len(issues) != 1 || issues[0].Kind != "unmanaged" {
		t.Fatalf("doctor = %v, %v", issues, err)
	}
	if entries, err := os.ReadDir(s.Path); err != nil || len(entries) != 1 {
		t.Fatalf("read-only operations modified store: %v, %v", entries, err)
	}
}

func TestBulkUpstreamOperationsOnMissingStore(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "missing"))
	checks, err := s.CheckAllUpstreams()
	if err != nil || len(checks) != 0 {
		t.Fatalf("checks = %v, %v", checks, err)
	}
	updates, err := s.UpdateAllFromUpstream()
	if err != nil || len(updates) != 0 {
		t.Fatalf("updates = %v, %v", updates, err)
	}
	if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store created: %v", err)
	}
	writeFile(t, filepath.Join(s.Path, "local", "SKILL.md"), "local")
	result, err := s.CheckUpstream("local")
	if err != nil || result.State != CheckNoSource {
		t.Fatalf("unmanaged check: %+v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(s.Path, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unmanaged store initialized: %v", err)
	}
}

func TestBulkUpstreamChecksAndUpdates(t *testing.T) {
	if testing.Short() {
		t.Skip("uses local Git repositories")
	}
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	upstream := New(filepath.Join(root, "u"))
	if err := upstream.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "base\n")
	gitRun(t, upstream, "add", "SKILL.md")
	gitRun(t, upstream, "commit", "-m", "base")
	base := gitRun(t, upstream, "rev-parse", "HEAD")
	s := New(filepath.Join(root, "s"))
	if _, err := s.CreateSkill("local", ""); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"update", "dirty", "conflict", "current"} {
		if err := s.InstallFromGit(upstream.Path, "", name); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.InstallFromGit(upstream.Path, base, "pinned"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(s.Path, "conflict", "SKILL.md"), "local\n")
	if err := s.UpdateSkill("conflict", "local"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "remote\n")
	gitRun(t, upstream, "commit", "-am", "remote")
	if _, err := s.UpdateFromUpstreamResult("current"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(s.Path, "dirty", "SKILL.md"), "dirty\n")
	checks, err := s.CheckAllUpstreams()
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]UpstreamCheckResult{}
	for _, check := range checks {
		states[check.Key] = check
	}
	for key, want := range map[string]UpstreamCheckState{"local": CheckNoSource, "pinned": CheckPinned, "current": CheckUpToDate, "update": CheckUpdateAvailable, "dirty": CheckUpdateAvailable, "conflict": CheckUpdateAvailable} {
		if states[key].State != want {
			t.Errorf("%s: got %+v want %s", key, states[key], want)
		}
	}
	if !states["dirty"].Dirty {
		t.Error("dirty state not reported")
	}
	results, err := s.UpdateAllFromUpstream()
	if !errors.Is(err, ErrSkillDirty) || !errors.Is(err, ErrUpstreamConflict) {
		t.Fatalf("joined errors: %v", err)
	}
	outcomes := map[string]UpstreamBatchOutcome{}
	for _, result := range results {
		outcomes[result.Key] = result.Outcome
	}
	for key, want := range map[string]UpstreamBatchOutcome{"local": BatchNoSource, "pinned": BatchPinned, "current": BatchUpToDate, "update": BatchUpdated, "dirty": BatchDirty, "conflict": BatchConflict} {
		if outcomes[key] != want {
			t.Errorf("%s: got %s want %s", key, outcomes[key], want)
		}
	}
	assertContent(t, filepath.Join(s.Path, "update", "SKILL.md"), "remote\n")
	assertContent(t, filepath.Join(s.Path, "dirty", "SKILL.md"), "dirty\n")
	assertContent(t, filepath.Join(s.Path, "conflict", "SKILL.md"), "local\n")
}

func TestImportRollsBackWhenIndexIsLocked(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "store"))
	if err := s.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "guide")
	writeFile(t, filepath.Join(source, "SKILL.md"), "# Original")
	index := filepath.Join(s.Path, ".git", "index.lock")
	writeFile(t, index, "")
	if err := s.ImportSkill("guide", source, true); err == nil {
		t.Fatal("import unexpectedly succeeded while Git was locked")
	}
	if _, err := os.Lstat(filepath.Join(s.Path, "guide")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed import left destination: %v", err)
	}
	if info, err := os.Lstat(source); err != nil || !info.IsDir() {
		t.Fatalf("failed import modified the original: %v, %v", info, err)
	}
	assertContent(t, filepath.Join(source, "SKILL.md"), "# Original")
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if err := s.ImportSkill("guide", source, true); err != nil {
		t.Fatal(err)
	}
}

func TestScopedMutationsRejectEscapingParentDirectories(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "store"))
	if _, err := s.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	project, outside := t.TempDir(), t.TempDir()
	dir := filepath.Join(project, ".cursor", "skills")
	if err := os.Mkdir(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(outside, "local.md"), "original")
	if err := os.Symlink(filepath.Join(s.Path, "guide"), filepath.Join(outside, "existing")); err != nil {
		t.Fatal(err)
	}
	for _, run := range []func() error{
		func() error { return s.ShareToAgent("guide", dir, project) },
		func() error { return s.UnshareFromAgent("existing", dir, project) },
		func() error { return s.ImportSkill("local", filepath.Join(dir, "local.md"), true, project) },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "outside") {
			t.Fatalf("scope escape not rejected: %v", err)
		}
	}
	assertContent(t, filepath.Join(outside, "local.md"), "original")
	if _, err := os.Readlink(filepath.Join(outside, "existing")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "guide")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("share wrote outside project: %v", err)
	}
}

func TestConcurrentCreatesAndLifecycle(t *testing.T) {
	root, home, project := t.TempDir(), t.TempDir(), t.TempDir()
	path := filepath.Join(root, "store")
	var wg sync.WaitGroup
	results := make(chan error, 6)
	for range 6 {
		wg.Go(func() {
			_, err := New(path).CreateSkill("guide", "Multiline\nText")
			results <- err
		})
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		} else if !errors.Is(err, os.ErrExist) {
			t.Errorf("contending create returned unexpected error: %v", err)
		}
	}
	if success != 1 {
		t.Fatalf("expected one create, got %d", success)
	}
	s := New(path)
	start := gitRun(t, s, "rev-parse", "HEAD")
	if err := s.SetAgentLinks("guide", "cursor", "project", home, project, false); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(project, ".cursor", "skills", "guide")
	otherProject := t.TempDir()
	if err := s.SetAgentLinks("guide", "cursor", "project", home, otherProject, false); err != nil {
		t.Fatal(err)
	}
	otherLink := filepath.Join(otherProject, ".cursor", "skills", "guide")
	writeFile(t, filepath.Join(path, "guide", "extra.txt"), "untracked")
	if diff, err := s.WorkingDiff("guide"); err != nil || !strings.Contains(diff, "Untracked: guide/extra.txt") {
		t.Fatalf("working diff = %q, %v", diff, err)
	}
	if err := s.UpdateSkill("guide", "Add asset"); err != nil {
		t.Fatal(err)
	}
	if diff, err := s.DiffRange("guide", start, "HEAD"); err != nil || !strings.Contains(diff, "+untracked") {
		t.Fatalf("range diff = %q, %v", diff, err)
	}
	if err := s.RenameSkill("guide", "renamed", home, project); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(link); err != nil || target != filepath.Join(path, "renamed") {
		t.Fatalf("renamed link = %q, %v", target, err)
	}
	if content, err := os.ReadFile(filepath.Join(otherLink, "SKILL.md")); err != nil || !strings.Contains(string(content), "name: renamed") {
		t.Fatalf("other project did not get renamed manifest: %q, %v", content, err)
	}
	if err := s.DeleteSkill("renamed", home, project); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delete left agent link: %v", err)
	}
	if _, err := os.Lstat(otherLink); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("other project link survived deletion: %v", err)
	}
	if err := s.CheckoutVersion("renamed", "HEAD^"); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(path, "renamed", "extra.txt"), "untracked")
}

func TestRestoreIgnoresEmptyDirectories(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "store"))
	if _, err := s.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.Path, "guide", "empty", "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if dirty, err := s.IsDirty("guide"); err != nil || dirty {
		t.Fatalf("empty directory makes skill dirty: %v, %v", dirty, err)
	}
	if err := s.CheckoutVersion("guide", "HEAD"); err != nil {
		t.Fatal(err)
	}
}

func TestLockTimeoutAndRecovery(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "store"))
	if err := s.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	lock := flock.New(filepath.Join(s.Path, ".lazyskill.lock"))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	start := time.Now()
	if _, err := s.CreateSkill("waiting", ""); err == nil || !strings.Contains(err.Error(), "timed out") || time.Since(start) > 8*time.Second {
		t.Fatalf("lock wait did not time out promptly: %v", err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(s.Path, "staged", "SKILL.md"), "interrupted")
	writeFile(t, filepath.Join(s.Path, ".import-interrupted", "backup", "SKILL.md"), "original")
	head := gitRun(t, s, "rev-parse", "HEAD")
	if err := s.writeMetadata(journalFile, mutationJournal{Head: head, Key: "staged", WasExisting: true, Stage: ".import-interrupted"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSkill("fresh", ""); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(s.Path, "staged", "SKILL.md"), "original")
	for _, path := range []string{journalFile, ".import-interrupted"} {
		if _, err := os.Stat(filepath.Join(s.Path, path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("recovery left behind %s: %v", path, err)
		}
	}
}

func TestRejectUpstreamSubmoduleBeforeCreatingSkill(t *testing.T) {
	upstream := New(filepath.Join(t.TempDir(), "upstream"))
	if err := upstream.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "manifest")
	gitRun(t, upstream, "add", "SKILL.md")
	gitRun(t, upstream, "commit", "-m", "manifest")
	s := New(filepath.Join(t.TempDir(), "store"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "never")
	if err := s.InstallFromGit(upstream.Path, "", "safe"); err != nil {
		t.Fatalf("install inherited Git config: %v", err)
	}
	gitRun(t, upstream, "update-index", "--add", "--cacheinfo", "160000,"+gitRun(t, upstream, "rev-parse", "HEAD")+",dependency")
	gitRun(t, upstream, "commit", "-m", "gitlink")
	if err := s.InstallFromGit(upstream.Path, "", "rejected"); err == nil || !strings.Contains(err.Error(), "submodules") {
		t.Fatalf("gitlink was not rejected: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Path, "rejected")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected repository mutated the store: %v", err)
	}
}

func TestRecoveryDoesNotMistakeAnotherCommitForItsOwn(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		name := "unrelated"
		if conflict {
			name = "conflicting"
		}
		t.Run(name, func(t *testing.T) {
			s := New(filepath.Join(t.TempDir(), "store"))
			if _, err := s.CreateSkill("guide", ""); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.Path, "guide", "SKILL.md")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			head := gitRun(t, s, "rev-parse", "HEAD")
			j := mutationJournal{Head: head, Key: "guide", Stage: ".import-interrupted", WasExisting: true}
			if err := s.beginMutation(&j); err != nil {
				t.Fatal(err)
			}
			backup := filepath.Join(s.Path, j.Stage, "backup", "SKILL.md")
			writeFile(t, backup, string(original))
			writeFile(t, path, "interrupted replacement")
			if conflict {
				gitRun(t, s, "commit", "-am", "Conflicting manual update")
			} else {
				gitRun(t, s, "commit", "--allow-empty", "-m", "Unrelated commit")
			}
			_, err = s.CreateSkill("fresh", "")
			if conflict {
				if err == nil || !strings.Contains(err.Error(), "recovery files preserved") {
					t.Fatalf("conflicting commit should block recovery: %v", err)
				}
				assertContent(t, path, "interrupted replacement")
				assertContent(t, backup, string(original))
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertContent(t, path, string(original))
			if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rollback did not clean the staging directory: %v", err)
			}
		})
	}
}

func TestCorruptRegistryBlocksImportAndDoctorCanRecover(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "store"))
	if _, err := s.CreateSkill("existing", ""); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "guide.md")
	writeFile(t, source, "untouched")
	head := gitRun(t, s, "rev-parse", "HEAD")
	path := filepath.Join(s.Path, registryFile)
	const corrupt = "{broken"
	writeFile(t, path, corrupt)
	if err := s.ImportSkill("guide", source, true); !errors.Is(err, errCorruptRegistry) {
		t.Fatalf("import returned %v", err)
	}
	assertContent(t, source, "untouched")
	if info, err := os.Lstat(source); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("source was replaced: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(s.Path, "guide")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination changed: %v", err)
	}
	if got := gitRun(t, s, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD changed to %s", got)
	}
	j := mutationJournal{Head: head, Key: "staged", Stage: ".import-interrupted"}
	writeFile(t, filepath.Join(s.Path, j.Stage, "skill", "SKILL.md"), "staged")
	if err := s.beginMutation(&j); err != nil {
		t.Fatal(err)
	}
	if issues, err := s.Doctor("", ""); err != nil || len(issues) != 2 || issues[0].Kind != "registry" || issues[1].Kind != "recovery" {
		t.Fatalf("metadata issues: %+v, %v", issues, err)
	}
	if fixed, err := s.Repair("", ""); err != nil || len(fixed) != 2 {
		t.Fatalf("repair = %+v, %v", fixed, err)
	}
	assertContent(t, filepath.Join(s.Path, registryBackup), corrupt)
	assertContent(t, path, "{\"incomplete\":true}\n")
	if err := s.ImportSkill("guide", source, true); err != nil {
		t.Fatal(err)
	}
	if issues := s.MetadataIssues(); len(issues) != 1 || !strings.Contains(issues[0].Detail, "incomplete") {
		t.Fatalf("expected only the incomplete registry warning: %+v", issues)
	}
}

func TestRenameRefusesLinksInMovedProjects(t *testing.T) {
	root := t.TempDir()
	s := New(filepath.Join(root, "store"))
	if _, err := s.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	project, moved := filepath.Join(root, "project"), filepath.Join(root, "moved")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAgentLinks("guide", "cursor", "project", "", project, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(project, moved); err != nil {
		t.Fatal(err)
	}
	head := gitRun(t, s, "rev-parse", "HEAD")
	canonical, err := resolvedAbs(root)
	if err != nil {
		t.Fatal(err)
	}
	oldLink := filepath.Join(canonical, "project", ".cursor", "skills", "guide")
	if err := s.RenameSkill("guide", "renamed", "", ""); err == nil || !strings.Contains(err.Error(), oldLink) || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("non-forced rename did not warn: %v", err)
	}
	if got := gitRun(t, s, "rev-parse", "HEAD"); got != head {
		t.Fatalf("refused rename changed HEAD: %s", got)
	}
	manifest := filepath.Join(moved, ".cursor", "skills", "guide", "SKILL.md")
	if _, err := os.Stat(manifest); err != nil {
		t.Fatalf("refused rename broke the moved link: %v", err)
	}
	if err := s.RenameSkillWithOptions("guide", "renamed", "", "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Path, "renamed", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
}

func TestRenameLegacyDevinLinkOutsideHomeOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires Windows APPDATA discovery")
	}
	home, roaming := t.TempDir(), t.TempDir()
	t.Setenv("APPDATA", roaming)
	s := New(filepath.Join(t.TempDir(), "store"))
	skill, err := s.CreateSkill("guide", "")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(roaming, "devin", "skills")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "guide")
	if err := os.Symlink(skill, link); err != nil {
		t.Fatal(err)
	}
	if err := s.RenameSkill("guide", "renamed", home, ""); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(filepath.Join(link, "SKILL.md")); err != nil || !strings.Contains(string(content), "name: renamed") {
		t.Fatalf("Devin link did not follow rename: %q, %v", content, err)
	}
}

func TestDoctorRepairsOnlyBrokenManagedLinks(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "store"))
	if err := s.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	home, project := t.TempDir(), t.TempDir()
	dir := filepath.Join(project, ".cursor", "skills")
	writeFile(t, filepath.Join(dir, "valid.md"), "# Valid")
	alias := filepath.Join(t.TempDir(), "store-alias")
	if err := os.Symlink(s.Path, alias); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"managed":  filepath.Join(alias, "missing", "SKILL.md"),
		"nested":   filepath.Join(alias, "other", "nested", "SKILL.md"),
		"loop":     "loop",
		"handmade": filepath.Join(alias, "missing", "SKILL.md"),
	} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	canonical, err := resolvedAbs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.setLink(filepath.Join(canonical, "managed"), "missing"); err != nil {
		t.Fatal(err)
	}
	issues, err := s.Doctor(home, project)
	if err != nil || len(issues) != 4 || issues[0].Kind != "broken" || issues[1].Kind != "broken" || issues[2].Kind != "broken" || issues[3].Kind != "broken" {
		t.Fatalf("doctor = %+v, %v", issues, err)
	}
	fixed, err := s.Repair(home, project)
	if err != nil || len(fixed) != 1 || filepath.Base(fixed[0].Path) != "managed" {
		t.Fatalf("repair = %+v, %v", fixed, err)
	}
	if _, err := os.Readlink(filepath.Join(dir, "loop")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Readlink(filepath.Join(dir, "nested")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Readlink(filepath.Join(dir, "handmade")); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(dir, "valid.md"), "# Valid")
}

func TestInstallPinAndConflictSafeUpstreamUpdates(t *testing.T) {
	root := t.TempDir()
	upstream := New(filepath.Join(root, "upstream"))
	if err := upstream.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "initial\n")
	gitRun(t, upstream, "add", "--", "SKILL.md")
	gitRun(t, upstream, "commit", "-m", "Base")
	base := gitRun(t, upstream, "rev-parse", "HEAD")
	storage := New(filepath.Join(root, "store"))
	if err := storage.InstallFromGit(upstream.Path, "", "guide"); err != nil {
		t.Fatal(err)
	}
	if err := storage.InstallFromGit(upstream.Path, base, "pinned"); err != nil {
		t.Fatal(err)
	}
	if source, err := storage.Upstream("guide"); err != nil || source.Commit != base {
		t.Fatalf("source = %+v, %v", source, err)
	}
	guide := filepath.Join(storage.Path, "guide")
	writeFile(t, filepath.Join(guide, "local.txt"), "local change")
	if err := storage.UpdateSkill("guide", "Local changes"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "upstream update\n")
	gitRun(t, upstream, "commit", "-am", "Update")
	if err := storage.UpdateFromUpstream("guide"); err != nil {
		t.Fatal(err)
	}
	if err := storage.UpdateFromUpstream("pinned"); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(storage.Path, "pinned", "SKILL.md"), "initial\n")
	assertContent(t, filepath.Join(guide, "SKILL.md"), "upstream update\n")
	assertContent(t, filepath.Join(guide, "local.txt"), "local change")
	writeFile(t, filepath.Join(guide, "SKILL.md"), "local conflict\n")
	if err := storage.UpdateSkill("guide", "Edit same line"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "upstream conflict\n")
	gitRun(t, upstream, "commit", "-am", "Conflict")
	head := gitRun(t, storage, "rev-parse", "HEAD")
	if err := storage.UpdateFromUpstream("guide"); err == nil || !strings.Contains(err.Error(), "could not be merged") {
		t.Fatalf("expected upstream merge conflict, got %v", err)
	}
	assertContent(t, filepath.Join(guide, "SKILL.md"), "local conflict\n")
	if got := gitRun(t, storage, "rev-parse", "HEAD"); got != head {
		t.Fatalf("conflicting update changed the store: %s", got)
	}
}

func TestUpstreamStatusAndMissingSource(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "store"))
	writeFile(t, filepath.Join(s.Path, "guide", "SKILL.md"), "# Guide")
	status, err := s.UpstreamStatus("guide")
	if err != nil || status.HasSource || status.Dirty {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if _, err := os.Stat(filepath.Join(s.Path, ".git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read initialized store: %v", err)
	}
	_, err = s.UpdateFromUpstreamResult("guide")
	if !errors.Is(err, ErrNoUpstream) {
		t.Fatalf("missing source error = %v", err)
	}
}

func TestUpdateFromUpstreamResultAllStates(t *testing.T) {
	root := t.TempDir()
	upstream := New(filepath.Join(root, "upstream"))
	if err := upstream.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "initial\n")
	gitRun(t, upstream, "add", "--", "SKILL.md")
	gitRun(t, upstream, "commit", "-m", "Base")
	base := gitRun(t, upstream, "rev-parse", "HEAD")

	storage := New(filepath.Join(root, "store"))
	if _, err := storage.CreateSkill("local", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.UpdateFromUpstreamResult("local"); !errors.Is(err, ErrNoUpstream) {
		t.Fatalf("local skill update error = %v, want ErrNoUpstream", err)
	}

	if err := storage.InstallFromGit(upstream.Path, "", "guide"); err != nil {
		t.Fatal(err)
	}
	if err := storage.InstallFromGit(upstream.Path, base, "pinned"); err != nil {
		t.Fatal(err)
	}

	status, err := storage.UpstreamStatus("guide")
	if err != nil || !status.HasSource || status.Dirty || status.Pinned {
		t.Fatalf("trackable clean status = %+v, %v", status, err)
	}
	upToDate, err := storage.UpdateFromUpstreamResult("guide")
	if err != nil || upToDate.Outcome != UpstreamUpToDate || upToDate.Commit != base {
		t.Fatalf("up_to_date result = %+v, %v", upToDate, err)
	}

	pinnedStatus, err := storage.UpstreamStatus("pinned")
	if err != nil || !pinnedStatus.HasSource || !pinnedStatus.Pinned {
		t.Fatalf("pinned status = %+v, %v", pinnedStatus, err)
	}
	pinnedRes, err := storage.UpdateFromUpstreamResult("pinned")
	if err != nil || pinnedRes.Outcome != UpstreamPinned || pinnedRes.Commit != base {
		t.Fatalf("pinned result = %+v, %v", pinnedRes, err)
	}

	guideFile := filepath.Join(storage.Path, "guide", "SKILL.md")
	writeFile(t, guideFile, "unsaved edit\n")
	dirtyStatus, err := storage.UpstreamStatus("guide")
	if err != nil || !dirtyStatus.Dirty {
		t.Fatalf("dirty status = %+v, %v", dirtyStatus, err)
	}
	if _, err := storage.UpdateFromUpstreamResult("guide"); !errors.Is(err, ErrSkillDirty) {
		t.Fatalf("dirty update error = %v, want ErrSkillDirty", err)
	}

	writeFile(t, guideFile, "initial\n")
	writeFile(t, filepath.Join(storage.Path, "guide", "local.txt"), "local addition\n")
	if err := storage.UpdateSkill("guide", "Save local addition"); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "upstream updated\n")
	gitRun(t, upstream, "commit", "-am", "Upstream change")
	updatedHead := gitRun(t, upstream, "rev-parse", "HEAD")

	updatedRes, err := storage.UpdateFromUpstreamResult("guide")
	if err != nil || updatedRes.Outcome != UpstreamUpdated || updatedRes.PreviousCommit != base || updatedRes.Commit != updatedHead {
		t.Fatalf("updated result = %+v, %v", updatedRes, err)
	}
	assertContent(t, guideFile, "upstream updated\n")

	writeFile(t, guideFile, "local conflicting line\n")
	if err := storage.UpdateSkill("guide", "Local conflicting change"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "upstream conflicting line\n")
	gitRun(t, upstream, "commit", "-am", "Upstream conflict")
	storeHead := gitRun(t, storage, "rev-parse", "HEAD")

	if _, err := storage.UpdateFromUpstreamResult("guide"); !errors.Is(err, ErrUpstreamConflict) {
		t.Fatalf("conflict error = %v, want ErrUpstreamConflict", err)
	}
	assertContent(t, guideFile, "local conflicting line\n")
	if got := gitRun(t, storage, "rev-parse", "HEAD"); got != storeHead {
		t.Fatalf("conflicting update modified store HEAD: %s vs %s", got, storeHead)
	}
}
