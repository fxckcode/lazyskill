package store

import (
	"errors"
	"os"
	"path/filepath"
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
