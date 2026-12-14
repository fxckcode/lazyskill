package store

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("read %s = %q, %v; want %q", path, got, err, want)
	}
}

func gitRun(t *testing.T, s *Store, args ...string) string {
	t.Helper()
	out, err := s.git(args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func TestSnapshotPreservesCRLFWithAttributes(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "store"))
	source := filepath.Join(t.TempDir(), "guide")
	const manifest = "---\r\nname: guide\r\n---\r\n\r\nOriginal\r\n"
	writeFile(t, filepath.Join(source, "SKILL.md"), manifest)
	writeFile(t, filepath.Join(source, ".gitattributes"), "* text=auto\n")
	if err := s.ImportSkill("guide", source, true); err != nil {
		t.Fatal(err)
	}
	first := gitRun(t, s, "rev-parse", "HEAD")
	assertContent(t, filepath.Join(source, "SKILL.md"), manifest)
	writeFile(t, filepath.Join(s.Path, "guide", "SKILL.md"), "changed\n")
	if err := s.UpdateSkill("guide", "change"); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckoutVersion("guide", first); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(source, "SKILL.md"), manifest)
}

func TestUnshareRejectsRetargetedLink(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "store"))
	if _, err := s.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	dir, other := t.TempDir(), t.TempDir()
	if err := s.ShareToAgent("guide", dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "guide")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	if err := s.UnshareFromAgent("guide", dir); err == nil {
		t.Fatal("unshare accepted a foreign target")
	}
	if target, err := os.Readlink(path); err != nil || target != other {
		t.Fatalf("foreign link was removed or altered: %q %v", target, err)
	}
}

func TestEnsureInitAndEmptyHistory(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	path, err := DefaultPath()
	if err != nil || path != filepath.Join(root, ".local/share/lazyskill/store") {
		t.Fatalf("default store path = %q, %v", path, err)
	}
	s := New(path)
	if err := s.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	if name, email := gitRun(t, s, "config", "--local", "user.name"), gitRun(t, s, "config", "--local", "user.email"); name != "lazyskill" || email != "lazyskill@local" {
		t.Fatalf("unexpected default Git identity: %q <%s>", name, email)
	}
	gitRun(t, s, "config", "--local", "user.name", "Custom")
	if err := s.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	if name := gitRun(t, s, "config", "--local", "user.name"); name != "Custom" {
		t.Fatalf("identity unexpectedly overridden: %q", name)
	}
	if count := gitRun(t, s, "rev-list", "--count", "HEAD"); count != "1" {
		t.Fatalf("expected one initial commit, found %s", count)
	}
	if versions, err := s.History("missing"); err != nil || len(versions) != 0 {
		t.Fatalf("empty history: %v, %v", versions, err)
	}
}

func TestImportPreservesDirectoryPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permissions")
	}
	root := t.TempDir()
	s := New(filepath.Join(root, "store"))
	source := filepath.Join(root, "private-skill")
	nested := filepath.Join(source, "assets")
	writeFile(t, filepath.Join(source, "SKILL.md"), "# Private")
	writeFile(t, filepath.Join(nested, "note.txt"), "Private asset")
	if err := os.Chmod(source, 0710); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nested, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Chmod(nested, 0700)
		os.Chmod(filepath.Join(s.Path, "private", "assets"), 0700)
	})
	if err := s.ImportSkill("private", source, false); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{
		s.Path:                           0700,
		filepath.Join(s.Path, "private"): 0710,
		filepath.Join(s.Path, "private", "assets"): 0700,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s permissions = %04o, want %04o", path, got, want)
		}
	}
}

func TestImportPreservesRelativeSymlinkTargets(t *testing.T) {
	root := t.TempDir()
	s := New(filepath.Join(root, "central", "store"))
	source := filepath.Join(root, "agent", "guide")
	sibling := filepath.Join(root, "agent", "shared.txt")
	writeFile(t, sibling, "sibling asset")
	writeFile(t, filepath.Join(source, "SKILL.md"), "# Guide")
	writeFile(t, filepath.Join(source, "assets", "internal.txt"), "internal asset")
	for name, target := range map[string]string{
		"external": "../shared.txt",
		"internal": "assets/internal.txt",
	} {
		if err := os.Symlink(target, filepath.Join(source, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ImportSkill("guide", source, true); err != nil {
		t.Fatal(err)
	}
	sibling, err := filepath.EvalSymlinks(sibling)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, target, body string }{
		{"external", sibling, "sibling asset"},
		{"internal", "assets/internal.txt", "internal asset"},
	} {
		link := filepath.Join(s.Path, "guide", tc.name)
		target, err := os.Readlink(link)
		if err != nil || target != filepath.FromSlash(tc.target) {
			t.Errorf("link %s = %q, %v; want %q", tc.name, target, err, tc.target)
		}
		assertContent(t, filepath.Join(source, tc.name), tc.body)
	}
}

func TestImportShareUpdateDiffAndRestore(t *testing.T) {
	root := t.TempDir()
	s := New(filepath.Join(root, "store"))
	source := filepath.Join(root, "source")
	writeFile(t, filepath.Join(source, "SKILL.md"), "version one\n")
	writeFile(t, filepath.Join(source, "scripts", "helper.txt"), "first helper\n")
	if err := s.ImportSkill("guide", source, true); err != nil {
		t.Fatal(err)
	}
	stored := filepath.Join(s.Path, "guide")
	want, err := filepath.EvalSymlinks(stored)
	if err != nil {
		t.Fatal(err)
	}
	if link, err := filepath.EvalSymlinks(source); err != nil || link != want {
		t.Fatalf("replaced source link = %q, %v", link, err)
	}
	agentDir := filepath.Join(root, "project", ".agent", "skills")
	shared := filepath.Join(agentDir, "guide")
	for i := 0; i < 2; i++ {
		if err := s.ShareToAgent("guide", agentDir); err != nil {
			t.Fatal(err)
		}
	}
	assertContent(t, filepath.Join(shared, "scripts", "helper.txt"), "first helper\n")
	writeFile(t, filepath.Join(shared, "SKILL.md"), "version two\n")
	writeFile(t, filepath.Join(stored, "extra.txt"), "new asset\n")
	if err := os.Remove(filepath.Join(stored, "scripts", "helper.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(s.Path, "unrelated"), "not part of this skill")
	gitRun(t, s, "add", "--", "unrelated")
	if err := s.UpdateSkill("guide", "Second version\n\nDetails"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSkill("guide", "no-op"); err != nil {
		t.Fatal(err)
	}
	if diff := gitRun(t, s, "diff", "--cached", "--name-only"); diff != "unrelated" {
		t.Fatalf("other staged changes were lost or committed: %q", diff)
	}
	history, err := s.History("guide")
	if err != nil || len(history) != 2 {
		t.Fatalf("expected two skill commits: %v, %v", history, err)
	}
	if history[0].Message != "Second version\n\nDetails" || history[1].Message != "Import skill guide" ||
		history[1].Date.IsZero() || !strings.HasPrefix(history[1].Hash, history[1].ShortHash) {
		t.Fatalf("unexpected version metadata: %+v", history)
	}
	diff, err := s.Diff("guide", history[0].Hash)
	if err != nil || !strings.Contains(diff, "+version two") || !strings.Contains(diff, "guide/extra.txt") {
		t.Fatalf("skill diff = %q, %v", diff, err)
	}
	if err := s.CheckoutVersion("guide", history[1].Hash); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(shared, "SKILL.md"), "version one\n")
	assertContent(t, filepath.Join(source, "scripts", "helper.txt"), "first helper\n")
	if _, err := os.Stat(filepath.Join(shared, "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("restore did not remove later asset: %v", err)
	}
	if latest, err := s.History("guide"); err != nil || len(latest) != 3 ||
		latest[0].Message != "Restore skill guide to "+history[1].ShortHash {
		t.Fatalf("restore did not preserve history: %v, %v", latest, err)
	}
	if err := s.UnshareFromAgent("guide", agentDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(shared); !os.IsNotExist(err) {
		t.Fatalf("unshare left a link: %v", err)
	}
	assertContent(t, filepath.Join(stored, "SKILL.md"), "version one\n")
}

func TestSnapshotsIncludeGloballyIgnoredAssets(t *testing.T) {
	root := t.TempDir()
	s := New(filepath.Join(root, "store"))
	if err := s.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	excludes := filepath.Join(root, "global-gitignore")
	writeFile(t, excludes, "*.asset\n")
	gitRun(t, s, "config", "--local", "core.excludesfile", excludes)
	source := filepath.Join(root, "source")
	writeFile(t, filepath.Join(source, "SKILL.md"), "# Guide")
	writeFile(t, filepath.Join(source, "initial.asset"), "included on import")
	writeFile(t, filepath.Join(source, ".gitignore"), "private.note\n")
	writeFile(t, filepath.Join(source, "private.note"), "included despite skill gitignore")
	ignored, err := exec.Command("git", "-C", s.Path, "check-ignore", "--", "guide/initial.asset").CombinedOutput()
	if err != nil || strings.TrimSpace(string(ignored)) != "guide/initial.asset" {
		t.Fatalf("expected global exclude to match the initial asset, got %q, %v", ignored, err)
	}
	if err := s.ImportSkill("guide", source, false); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, s, "show", "HEAD:guide/initial.asset"); got != "included on import" {
		t.Fatalf("initial snapshot has wrong asset contents: %q", got)
	}
	if got := gitRun(t, s, "show", "HEAD:guide/private.note"); got != "included despite skill gitignore" {
		t.Fatalf("snapshot omitted a file ignored by the skill: %q", got)
	}
	writeFile(t, filepath.Join(s.Path, "guide", "later.asset"), "included on update")
	if err := s.UpdateSkill("guide", "Save new asset"); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, s, "show", "HEAD:guide/later.asset"); got != "included on update" {
		t.Fatalf("later snapshot has wrong asset contents: %q", got)
	}
}

func TestRestoreRejectsUnsavedChanges(t *testing.T) {
	root := t.TempDir()
	s := New(filepath.Join(root, "store"))
	source := filepath.Join(root, "source.md")
	writeFile(t, source, "first version")
	if err := s.ImportSkill("guide", source, false); err != nil {
		t.Fatal(err)
	}
	first := gitRun(t, s, "rev-parse", "HEAD")
	skill := filepath.Join(s.Path, "guide")
	skillFile := filepath.Join(skill, "SKILL.md")
	writeFile(t, skillFile, "second version")
	if err := s.UpdateSkill("guide", "Second version"); err != nil {
		t.Fatal(err)
	}
	head := gitRun(t, s, "rev-parse", "HEAD")
	ignore := filepath.Join(s.Path, ".git", "info", "exclude")
	writeFile(t, ignore, "ignored.txt\n")
	gitRun(t, s, "config", "status.showUntrackedFiles", "no")
	for _, tc := range []struct {
		name, path string
	}{
		{"tracked", skillFile},
		{"untracked", filepath.Join(skill, "unsaved.txt")},
		{"ignored", filepath.Join(skill, "ignored.txt")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(t, tc.path, "unsaved data")
			if err := s.CheckoutVersion("guide", first); err == nil || !strings.Contains(err.Error(), "save a snapshot with u") {
				t.Fatalf("expected actionable restore error, got %v", err)
			}
			assertContent(t, tc.path, "unsaved data")
			if got := gitRun(t, s, "rev-parse", "HEAD"); got != head {
				t.Fatalf("restore changed HEAD to %s", got)
			}
			if tc.path == skillFile {
				writeFile(t, skillFile, "second version")
			} else if err := os.Remove(tc.path); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestImportMarkdownAndRefuseReplacingStoredSnapshot(t *testing.T) {
	root := t.TempDir()
	s := New(filepath.Join(root, "store"))
	const name = "-guide [draft]"
	source := filepath.Join(root, "initial-skill")
	writeFile(t, filepath.Join(source, "SKILL.md"), "# Original\n")
	writeFile(t, filepath.Join(source, "asset.txt"), "to be removed\n")
	if err := s.ImportSkill(name, source, false); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(source, "SKILL.md"), "# Original\n")
	file := filepath.Join(root, name+".md")
	writeFile(t, file, "# From Markdown\n")
	if err := s.ImportSkill(name, file, true); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected existing store path error, got %v", err)
	}
	stored := filepath.Join(s.Path, name)
	assertContent(t, file, "# From Markdown\n")
	assertContent(t, filepath.Join(stored, "asset.txt"), "to be removed\n")
	if history, err := s.History(name); err != nil || len(history) != 1 || history[0].Message != "Import skill "+name {
		t.Fatalf("unexpected re-import history: %v, %v", history, err)
	}
}

func TestRejectedStoreOperationsPreserveData(t *testing.T) {
	root := t.TempDir()
	s := New(filepath.Join(root, "store"))
	source := filepath.Join(root, "source.md")
	writeFile(t, source, "original")
	for _, name := range []string{"", ".", "..", "a/b", "a\\b", ".git", "/absolute"} {
		if err := s.ImportSkill(name, source, true); err == nil {
			t.Errorf("expected import to reject skill name %q", name)
		}
	}
	if err := s.ImportSkill("missing", filepath.Join(root, "missing"), true); err == nil {
		t.Fatal("expected nonexistent import to fail")
	}
	if err := s.ImportSkill("skill", source, false); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(root, "agent")
	target := filepath.Join(agentDir, "skill")
	writeFile(t, filepath.Join(target, "SKILL.md"), "agent original")
	if err := s.ShareToAgent("skill", agentDir); err == nil {
		t.Fatal("sharing should not overwrite an existing skill")
	}
	if err := s.UnshareFromAgent("skill", agentDir); err == nil {
		t.Fatal("unsharing should not remove a real skill")
	}
	assertContent(t, filepath.Join(target, "SKILL.md"), "agent original")
	assertContent(t, source, "original")
	if err := s.ShareToAgent("missing", agentDir); err == nil {
		t.Fatal("sharing should reject a missing store skill")
	}
	if err := s.UnshareFromAgent("missing", agentDir); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Diff("skill", "--help"); err == nil {
		t.Fatal("expected invalid diff revision to fail")
	}
	if err := s.CheckoutVersion("skill", "HEAD^"); err == nil {
		t.Fatal("expected restore to reject a revision without the skill")
	}
}

func TestDetectedBatchSelection(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	s := New(filepath.Join(t.TempDir(), "store"))
	if _, err := s.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", "")

	if _, err := s.SetAgentLinksWithOptions("guide", "all", agents.Project, home, project, false, LinkOptions{Detected: []agents.DetectedAgent{}}); err == nil || !strings.Contains(err.Error(), "no CLI agents detected") || !strings.Contains(err.Error(), "--include-undetected") {
		t.Fatalf("zero detection share = %v", err)
	}

	detected := []agents.DetectedAgent{{Agent: agents.Supported[0], ID: "claude", Status: agents.StatusConfigFound}}
	results, err := s.SetAgentLinksWithOptions("guide", "all", agents.Project, home, project, false, LinkOptions{Detected: detected})
	if err != nil || len(results) != 1 || results[0].Agent != "claude" || results[0].Status != "linked" {
		t.Fatalf("detected-only share = %+v, %v", results, err)
	}
	if _, err := os.Lstat(filepath.Join(project, ".claude", "skills", "guide")); err != nil {
		t.Fatalf("claude link missing: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(project, ".cursor", "skills", "guide")); !os.IsNotExist(err) {
		t.Fatalf("cursor unexpectedly linked: %v", err)
	}

	if _, err := s.SetAgentLinksWithOptions("guide", "pi", agents.Project, home, project, false, LinkOptions{Detected: []agents.DetectedAgent{}}); err != nil {
		t.Fatalf("explicit single undetected agent failed: %v", err)
	}
	piLink := filepath.Join(project, ".pi", "skills", "guide")
	if _, err := os.Lstat(piLink); err != nil {
		t.Fatalf("pi link missing: %v", err)
	}

	unshareResults, err := s.SetAgentLinksWithOptions("guide", "all", agents.Project, home, project, true, LinkOptions{Detected: []agents.DetectedAgent{}})
	if err != nil || len(unshareResults) != 2 {
		t.Fatalf("smart unshare = %+v, %v", unshareResults, err)
	}
	if unshareResults[0].Agent != "claude" || unshareResults[0].Status != "unlinked" || unshareResults[1].Agent != "pi" || unshareResults[1].Status != "unlinked" {
		t.Fatalf("unexpected smart unshare results: %+v", unshareResults)
	}
	if _, err := os.Lstat(piLink); !os.IsNotExist(err) {
		t.Fatalf("pi link survived smart unshare: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(project, ".cursor")); !os.IsNotExist(err) {
		t.Fatalf("smart unshare created undetected agent directory: %v", err)
	}

	cursorSkill := filepath.Join(project, ".cursor", "skills", "guide", "SKILL.md")
	writeFile(t, cursorSkill, "local cursor copy")
	allResults, err := s.SetAgentLinksWithOptions("guide", "all", agents.Project, home, project, false, LinkOptions{IncludeUndetected: true})
	if err == nil || len(allResults) != len(agents.Supported) {
		t.Fatalf("include-undetected partial share = %+v, %v", allResults, err)
	}
	var cursorResult *LinkResult
	for i := range allResults {
		if allResults[i].Agent == "cursor" {
			cursorResult = &allResults[i]
			break
		}
	}
	if cursorResult == nil || cursorResult.Status != "error" || !strings.Contains(cursorResult.Error, "already exists") {
		t.Fatalf("unexpected cursor conflict result: %+v", cursorResult)
	}
	assertContent(t, cursorSkill, "local cursor copy")
}

func TestSymlinkProbeT5(t *testing.T) {
	restore := SetSymlinkProbe(func() error { return errors.New("probe failed") })
	t.Cleanup(restore)
	if err := CheckSymlinkSupport(); err == nil || ExplainSymlinkError(err) != "probe failed" {
		t.Fatalf("unexpected probe: %v", err)
	}
}

func TestDoctorSymlinkProbe(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	s := New(filepath.Join(t.TempDir(), "store"))
	for _, tc := range []struct {
		name  string
		probe error
		want  bool
	}{{"supported", nil, false}, {"unsupported", errors.New("probe failed"), true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(SetSymlinkProbe(func() error { return tc.probe }))
			issues, err := s.Doctor(home, project)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, issue := range issues {
				if issue.Kind == "symlink" {
					found = true
					if issue.Detail != "probe failed" {
						t.Fatal(issue.Detail)
					}
				}
			}
			if found != tc.want {
				t.Fatalf("issues: %+v", issues)
			}
		})
	}
	if ExplainSymlinkError(nil) != "" {
		t.Fatal("nil error explanation")
	}
}

func TestExplainWindowsSymlinkPrivilege(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows privilege error")
	}
	err := &os.LinkError{Err: syscall.Errno(1314)}
	if !IsSymlinkPrivilegeError(err) || !strings.Contains(ExplainSymlinkError(err), "Developer Mode") {
		t.Fatalf("missing guidance: %s", ExplainSymlinkError(err))
	}
}

func TestInspectRegistryReadOnlyVerification(t *testing.T) {
	root := t.TempDir()
	s := New(root)
	target := filepath.Join(root, "guide")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(t.TempDir(), "valid")
	if err := os.Symlink(target, valid); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	wrong := filepath.Join(t.TempDir(), "wrong")
	if err := os.Symlink(t.TempDir(), wrong); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if err := s.saveRegistry(linkRegistry{links: map[string]string{valid: "guide", wrong: "guide", missing: "guide"}, incomplete: true}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(root, registryFile))
	if err != nil {
		t.Fatal(err)
	}
	report, err := s.InspectRegistry()
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]string{}
	for _, entry := range report.Entries {
		statuses[entry.Path] = entry.Status
	}
	if !report.Incomplete || len(report.Guidance) == 0 || statuses[valid] != "valid" || statuses[missing] != "missing" || statuses[wrong] != "wrong_target" {
		t.Fatalf("report: %+v", report)
	}
	after, err := os.ReadFile(filepath.Join(root, registryFile))
	if err != nil || string(before) != string(after) {
		t.Fatal("registry modified")
	}
	if _, err := os.Stat(filepath.Join(root, ".git")); !os.IsNotExist(err) {
		t.Fatal("inspection initialized store")
	}
}

// isolatedRoots returns a home and a project whose lockfiles cannot come from
// the machine running the tests.
func isolatedRoots(t *testing.T) (home, project string) {
	t.Helper()
	home, project = t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("APPDATA", filepath.Join(home, "roaming"))
	return home, project
}

func folderHash(t *testing.T, dir string) string {
	t.Helper()
	hash, err := skillslock.ComputeSkillFolderHash(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func provenanceOf(t *testing.T, s *Store, home, project, name string) []*SkillProvenance {
	t.Helper()
	skills, err := agents.Scan(home, project, s.Path)
	if err != nil {
		t.Fatal(err)
	}
	snap := LoadLockSnapshot(home, project)
	var found []*SkillProvenance
	for _, skill := range skills {
		if skill.Name == name {
			found = append(found, snap.ProvenanceFor(home, project, skill))
		}
	}
	return found
}

func onlyProvenance(t *testing.T, s *Store, home, project, name string) SkillProvenance {
	t.Helper()
	found := provenanceOf(t, s, home, project, name)
	if len(found) != 1 || found[0] == nil {
		t.Fatalf("want exactly one %q skill, got %d", name, len(found))
	}
	return *found[0]
}

func TestProvenanceForProjectLock(t *testing.T) {
	home, project := isolatedRoots(t)
	s := New(filepath.Join(t.TempDir(), "store"))
	canonical := filepath.Join(project, ".agents", "skills", "guide")
	writeFile(t, filepath.Join(canonical, "SKILL.md"), "---\nname: guide\n---\n")
	entry := skillslock.LocalLockEntry{
		Source: "acme/skills", SourceType: "github", SourceURL: "https://github.com/acme/skills.git",
		Ref: "v1", Commit: "0123456789abcdef", SkillPath: "skills/guide/SKILL.md", SkillName: "guide",
		Version: "9.9.9", InstallMode: "symlink", ComputedHash: folderHash(t, canonical),
	}
	if err := skillslock.WriteLocalLock(skillslock.LocalLockPath(project), skillslock.LocalLockFile{
		Skills: map[string]skillslock.LocalLockEntry{"guide": entry},
	}); err != nil {
		t.Fatal(err)
	}

	got := onlyProvenance(t, s, home, project, "guide")
	want := SkillProvenance{
		ManagedBy: ManagedBySkillsProject, LockScope: agents.Project,
		Source: entry.Source, SourceType: entry.SourceType, SourceURL: entry.SourceURL,
		Ref: entry.Ref, Commit: entry.Commit, SkillPath: entry.SkillPath, SkillName: entry.SkillName,
		Version: "9.9.9", ComputedHash: entry.ComputedHash, InstallMode: "symlink",
		LockState: skillslock.StateTracked,
	}
	if got != want {
		t.Fatalf("provenance = %+v\nwant %+v", got, want)
	}

	writeFile(t, filepath.Join(canonical, "SKILL.md"), "---\nname: guide\nversion: 1.5\n---\nedited\n")
	got = onlyProvenance(t, s, home, project, "guide")
	if got.LockState != skillslock.StateModified || got.Version != "1.5" {
		t.Fatalf("after edit: state %q, version %q", got.LockState, got.Version)
	}

	// An unrelated copy that only shares the name is not the locked skill.
	writeFile(t, filepath.Join(project, ".claude", "skills", "guide", "SKILL.md"), "---\nname: guide\n---\nother\n")
	managed := map[string]int{}
	for _, provenance := range provenanceOf(t, s, home, project, "guide") {
		managed[provenance.ManagedBy]++
	}
	if managed[ManagedBySkillsProject] != 1 || managed[ManagedByLocal] != 1 {
		t.Fatalf("managed by = %v", managed)
	}

	for path, wantManagedBy := range map[string]string{
		canonical: ManagedBySkillsProject,
		filepath.Join(project, ".claude", "skills", "guide"): ManagedByLocal,
	} {
		skill, err := agents.ReadSkillPath(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := LoadLockSnapshot(home, project).ProvenanceFor(home, project, skill); got.ManagedBy != wantManagedBy {
			t.Errorf("explicit path %s: managed by %q, want %q", path, got.ManagedBy, wantManagedBy)
		}
	}
}

func TestProvenanceForCopyInstallAndScopes(t *testing.T) {
	home, project := isolatedRoots(t)
	s := New(filepath.Join(t.TempDir(), "store"))
	// Copy installs have no canonical directory.
	copied := filepath.Join(project, ".claude", "skills", "copied-skill")
	writeFile(t, filepath.Join(copied, "SKILL.md"), "---\nname: Copied Skill\n---\n")
	writeFile(t, filepath.Join(home, ".agents", "skills", "deploy", "SKILL.md"), "---\nname: deploy\n---\n")
	writeFile(t, filepath.Join(home, ".claude", "skills", "plain", "SKILL.md"), "# Plain")
	if err := skillslock.WriteLocalLock(skillslock.LocalLockPath(project), skillslock.LocalLockFile{
		Skills: map[string]skillslock.LocalLockEntry{
			"copied-skill": {Source: "acme/skills", SourceType: "github", ComputedHash: folderHash(t, copied)},
			// Locked for the project, but "plain" is only installed globally.
			"plain": {Source: "acme/other", SourceType: "github"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := skillslock.WriteGlobalLock(skillslock.GlobalLockPath(home), skillslock.GlobalLockFile{
		Skills: map[string]skillslock.GlobalLockEntry{"deploy": {
			Source: "acme/deploy", SourceType: "github", SourceURL: "https://example.test/deploy.git",
			SkillFolderHash: "tree-sha", SkillPath: "deploy/SKILL.md",
		}},
	}); err != nil {
		t.Fatal(err)
	}

	if got := onlyProvenance(t, s, home, project, "Copied Skill"); got.ManagedBy != ManagedBySkillsProject ||
		got.LockState != skillslock.StateTracked {
		t.Fatalf("copy install: %+v", got)
	}
	got := onlyProvenance(t, s, home, project, "deploy")
	if got.ManagedBy != ManagedBySkillsGlobal || got.LockScope != agents.Global || got.FolderHash != "tree-sha" ||
		got.Source != "acme/deploy" || got.LockState != "" {
		t.Fatalf("global: %+v", got)
	}
	if got := onlyProvenance(t, s, home, project, "plain"); got != (SkillProvenance{ManagedBy: ManagedByLocal}) {
		t.Fatalf("global skill took project lock metadata: %+v", got)
	}
}

func TestProvenanceForStoredSkillKeepsLockMetadata(t *testing.T) {
	home, project := isolatedRoots(t)
	s := New(filepath.Join(t.TempDir(), "store"))
	writeFile(t, filepath.Join(s.Path, "guide", "SKILL.md"), "---\nname: guide\nversion: 2.0\n---\n")
	writeFile(t, filepath.Join(s.Path, "idle", "SKILL.md"), "# Idle")
	symlinkOrSkip(t, filepath.Join(s.Path, "guide"), filepath.Join(project, ".agents", "skills", "guide"))
	lock := skillslock.LocalLockFile{Skills: map[string]skillslock.LocalLockEntry{
		"guide": {Source: "acme/skills", SourceType: "github", ComputedHash: folderHash(t, filepath.Join(s.Path, "guide"))},
		"idle":  {Source: "acme/idle", SourceType: "github"},
	}}
	if err := skillslock.WriteLocalLock(skillslock.LocalLockPath(project), lock); err != nil {
		t.Fatal(err)
	}
	got := onlyProvenance(t, s, home, project, "guide")
	if got.ManagedBy != ManagedByLazyskill || got.Source != "acme/skills" || got.Version != "2.0" ||
		got.LockState != skillslock.StateTracked {
		t.Fatalf("stored skill: %+v", got)
	}
	if got := onlyProvenance(t, s, home, project, "idle"); got != (SkillProvenance{ManagedBy: ManagedByLazyskill}) {
		t.Fatalf("uninstalled stored skill: %+v", got)
	}
}

func TestProvenanceWarnsAboutUnreadableLockfiles(t *testing.T) {
	home, project := isolatedRoots(t)
	s := New(filepath.Join(t.TempDir(), "store"))
	writeFile(t, filepath.Join(project, ".agents", "skills", "local", "SKILL.md"), "# Local")
	writeFile(t, filepath.Join(home, ".claude", "skills", "global", "SKILL.md"), "# Global")
	writeFile(t, skillslock.LocalLockPath(project), "{broken")
	writeFile(t, skillslock.GlobalLockPath(home), "[]")

	snap := LoadLockSnapshot(home, project)
	if !errors.Is(snap.LocalErr, skillslock.ErrInvalidLock) || !errors.Is(snap.GlobalErr, skillslock.ErrInvalidLock) {
		t.Fatalf("errors = %v, %v", snap.GlobalErr, snap.LocalErr)
	}
	if got := onlyProvenance(t, s, home, project, "local"); got.ManagedBy != ManagedByLocal ||
		got.LockWarning != snap.LocalErr.Error() {
		t.Fatalf("project skill: %+v", got)
	}
	if got := onlyProvenance(t, s, home, project, "global"); got.LockWarning != snap.GlobalErr.Error() {
		t.Fatalf("global skill: %+v", got)
	}
	assertContent(t, skillslock.LocalLockPath(project), "{broken")
	assertContent(t, skillslock.GlobalLockPath(home), "[]")
}

func TestLoadLockSnapshotIsReadOnly(t *testing.T) {
	home, project := isolatedRoots(t)
	const legacy = `{"version":1,"skills":{"old":{"source":"a/b","sourceType":"github","computedHash":"x"}}}`
	writeFile(t, skillslock.LocalLockPath(project), legacy)
	snap := LoadLockSnapshot(home, project)
	if snap.GlobalErr != nil || snap.LocalErr != nil || len(snap.Local.Skills) != 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
	assertContent(t, skillslock.LocalLockPath(project), legacy)
	for dir, want := range map[string]int{home: 0, project: 1} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != want {
			t.Fatalf("%s: %v, %v", dir, entries, err)
		}
	}
}

func TestDoctorAcceptsLinksIntoCanonicalSkills(t *testing.T) {
	home, project := isolatedRoots(t)
	t.Cleanup(SetSymlinkProbe(func() error { return nil }))
	s := New(filepath.Join(t.TempDir(), "store"))
	outside := t.TempDir()
	skill := func(dir, name string) string {
		writeFile(t, filepath.Join(dir, name, "SKILL.md"), "---\nname: "+name+"\n---\n")
		return filepath.Join(dir, name)
	}
	globalCanonical := filepath.Join(home, ".agents", "skills")
	projectCanonical := filepath.Join(project, ".agents", "skills")
	skill(globalCanonical, "global-ok")
	skill(projectCanonical, "project-ok")
	writeFile(t, filepath.Join(projectCanonical, "file-ok.md"), "---\nname: file-ok\n---\n")

	valid := []string{
		filepath.Join(home, ".claude", "skills", "global-ok"),
		filepath.Join(project, ".claude", "skills", "project-ok"),
		filepath.Join(project, ".claude", "skills", "file-ok.md"),
	}
	symlinkOrSkip(t, filepath.Join("..", "..", ".agents", "skills", "global-ok"), valid[0])
	symlinkOrSkip(t, filepath.Join(projectCanonical, "project-ok"), valid[1])
	symlinkOrSkip(t, filepath.Join(projectCanonical, "file-ok.md"), valid[2])

	want := map[string]string{
		filepath.Join(home, ".cursor", "skills", "elsewhere"):    "unmanaged",
		filepath.Join(home, ".cursor", "skills", "wrong-scope"):  "unmanaged",
		filepath.Join(home, ".cursor", "skills", "nested"):       "unmanaged",
		filepath.Join(project, ".cursor", "skills", "gone"):      "broken",
		filepath.Join(projectCanonical, "dev-link"):              "unmanaged",
		filepath.Join(project, ".cursor", "skills", "via-canon"): "unmanaged",
	}
	symlinkOrSkip(t, skill(outside, "elsewhere"), filepath.Join(home, ".cursor", "skills", "elsewhere"))
	symlinkOrSkip(t, skill(projectCanonical, "wrong-scope"), filepath.Join(home, ".cursor", "skills", "wrong-scope"))
	symlinkOrSkip(t, skill(filepath.Join(globalCanonical, "group"), "nested"), filepath.Join(home, ".cursor", "skills", "nested"))
	symlinkOrSkip(t, filepath.Join(projectCanonical, "gone"), filepath.Join(project, ".cursor", "skills", "gone"))
	symlinkOrSkip(t, skill(outside, "dev-link"), filepath.Join(projectCanonical, "dev-link"))
	symlinkOrSkip(t, filepath.Join(projectCanonical, "dev-link"), filepath.Join(project, ".cursor", "skills", "via-canon"))

	check := func() {
		t.Helper()
		issues, err := s.Doctor(home, project)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, issue := range issues {
			got[issue.Path] = issue.Kind
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("issues = %v\nwant %v", got, want)
		}
	}
	check()
	if fixed, err := s.Repair(home, project); err != nil || len(fixed) != 0 {
		t.Fatalf("repair = %v, %v", fixed, err)
	}
	for _, link := range valid {
		if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("repair changed %s: %v", link, err)
		}
	}
	check()
}

func TestDoctorFollowsJunctionsToCanonicalSkills(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions are Windows only")
	}
	home, project := isolatedRoots(t)
	t.Cleanup(SetSymlinkProbe(func() error { return nil }))
	s := New(filepath.Join(t.TempDir(), "store"))
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "away", "SKILL.md"), "---\nname: away\n---\n")
	canonical := filepath.Join(project, ".agents", "skills")
	if err := os.MkdirAll(canonical, 0755); err != nil {
		t.Fatal(err)
	}
	// The canonical entry is a junction that leaves the canonical directory.
	junction := filepath.Join(canonical, "away")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, filepath.Join(outside, "away")).CombinedOutput(); err != nil {
		t.Skipf("junctions unavailable: %v: %s", err, out)
	}
	link := filepath.Join(project, ".claude", "skills", "away")
	symlinkOrSkip(t, junction, link)
	// Both the canonical junction and the link through it leave the canonical directory.
	want := map[string]string{junction: "unmanaged", link: "unmanaged"}
	if got := doctorKinds(t, s, home, project); !reflect.DeepEqual(got, want) {
		t.Fatalf("doctor = %v, want %v", got, want)
	}
}

func junctionOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("junctions unavailable: %v: %s", err, out)
	}
}

func assertJunction(t *testing.T, link, target string) {
	t.Helper()
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatalf("lstat %s: %v", link, err)
	}
	got, isLink, err := skillslock.ReadLinkIfLink(info, link)
	if err != nil || !isLink || got != target || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("%s is no longer a junction to %s: %q, %v, %v", link, target, got, isLink, err)
	}
}

func doctorKinds(t *testing.T, s *Store, home, project string) map[string]string {
	t.Helper()
	issues, err := s.Doctor(home, project)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, issue := range issues {
		got[issue.Path] = issue.Kind
	}
	return got
}

// windowsStore returns an initialized store whose Doctor reports only links.
func windowsStore(t *testing.T) (s *Store, home, project string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("junctions are Windows only")
	}
	home, project = isolatedRoots(t)
	t.Cleanup(SetSymlinkProbe(func() error { return nil }))
	s = New(filepath.Join(t.TempDir(), "store"))
	if err := s.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	return s, home, project
}

func TestCanonicalJunctionIsManagedBySkills(t *testing.T) {
	s, home, project := windowsStore(t)
	canonical := filepath.Join(project, ".agents", "skills", "guide")
	writeFile(t, filepath.Join(canonical, "SKILL.md"), "---\nname: guide\n---\n")
	agentDir := filepath.Join(project, ".claude", "skills")
	link := filepath.Join(agentDir, "guide")
	junctionOrSkip(t, canonical, link)
	if err := skillslock.WriteLocalLock(skillslock.LocalLockPath(project), skillslock.LocalLockFile{
		Skills: map[string]skillslock.LocalLockEntry{
			"guide": {Source: "acme/skills", SourceType: "github", ComputedHash: folderHash(t, canonical)},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if got := doctorKinds(t, s, home, project); len(got) != 0 {
		t.Fatalf("doctor = %v", got)
	}
	got := onlyProvenance(t, s, home, project, "guide")
	if got.ManagedBy != ManagedBySkillsProject || got.Source != "acme/skills" || got.LockState != skillslock.StateTracked {
		t.Fatalf("provenance = %+v", got)
	}
	skill, err := agents.ReadSkillPath(link)
	if err != nil {
		t.Fatal(err)
	}
	if got := LoadLockSnapshot(home, project).ProvenanceFor(home, project, skill); got.ManagedBy != ManagedBySkillsProject {
		t.Fatalf("explicit junction path: %+v", got)
	}

	if err := s.ImportSkill("guide", link, true, project); err == nil || err.Error() != "cannot adopt a symlink: "+link {
		t.Fatalf("import = %v", err)
	}
	assertJunction(t, link, canonical)

	writeFile(t, filepath.Join(s.Path, "guide", "SKILL.md"), "---\nname: guide\n---\nstored\n")
	for _, boundary := range [][]string{nil, {project}} {
		if err := s.ShareToAgent("guide", agentDir, boundary...); err == nil || !strings.Contains(err.Error(), "already exists and is not linked to") {
			t.Fatalf("share = %v", err)
		}
		if err := s.UnshareFromAgent("guide", agentDir, boundary...); err == nil || !strings.Contains(err.Error(), "link does not point to the managed skill guide") {
			t.Fatalf("unshare = %v", err)
		}
		assertJunction(t, link, canonical)
	}
	if fixed, err := s.Repair(home, project); err != nil || len(fixed) != 0 {
		t.Fatalf("repair = %v, %v", fixed, err)
	}
	assertJunction(t, link, canonical)
}

func TestShareAndUnshareJunctionToStoredSkill(t *testing.T) {
	s, _, project := windowsStore(t)
	writeFile(t, filepath.Join(s.Path, "guide", "SKILL.md"), "---\nname: guide\n---\n")
	stored, err := resolvedAbs(filepath.Join(s.Path, "guide"))
	if err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(project, ".claude", "skills")
	link := filepath.Join(agentDir, "guide")
	junctionOrSkip(t, stored, link)
	for _, boundary := range [][]string{nil, {project}} {
		if err := s.ShareToAgent("guide", agentDir, boundary...); err != nil {
			t.Fatalf("share = %v", err)
		}
		assertJunction(t, link, stored)
	}
	if err := s.UnshareFromAgent("guide", agentDir, project); err != nil {
		t.Fatalf("unshare = %v", err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("junction remains: %v", err)
	}
	assertContent(t, filepath.Join(stored, "SKILL.md"), "---\nname: guide\n---\n")
}

func TestDoctorReportsBrokenAndExternalJunctions(t *testing.T) {
	s, home, project := windowsStore(t)
	outside := t.TempDir()
	agentDir := filepath.Join(project, ".claude", "skills")
	writeFile(t, filepath.Join(outside, "away", "SKILL.md"), "---\nname: away\n---\n")
	external := filepath.Join(agentDir, "away")
	junctionOrSkip(t, filepath.Join(outside, "away"), external)
	target := filepath.Join(project, ".agents", "skills", "gone")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(agentDir, "gone")
	junctionOrSkip(t, target, broken)
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{external: "unmanaged", broken: "broken"}
	if got := doctorKinds(t, s, home, project); !reflect.DeepEqual(got, want) {
		t.Fatalf("doctor = %v, want %v", got, want)
	}
	if fixed, err := s.Repair(home, project); err != nil || len(fixed) != 0 {
		t.Fatalf("repair = %v, %v", fixed, err)
	}
	assertJunction(t, external, filepath.Join(outside, "away"))
	assertJunction(t, broken, target)
	if err := s.UnshareFromAgent("gone", agentDir, project); err == nil {
		t.Fatal("unshare removed a junction outside the store")
	}
	assertJunction(t, broken, target)
}

// A registered link replaced by a junction to the same stored skill is still
// managed: the registry reports it valid and Repair removes it once broken.
func TestRegisteredJunction(t *testing.T) {
	s, home, project := windowsStore(t)
	writeFile(t, filepath.Join(s.Path, "guide", "SKILL.md"), "---\nname: guide\n---\n")
	stored, err := resolvedAbs(filepath.Join(s.Path, "guide"))
	if err != nil {
		t.Fatal(err)
	}
	agentDir, err := resolvedAbs(project)
	if err != nil {
		t.Fatal(err)
	}
	agentDir = filepath.Join(agentDir, ".claude", "skills")
	link := filepath.Join(agentDir, "guide")
	junctionOrSkip(t, stored, link)
	if err := s.setLink(link, "guide"); err != nil {
		t.Fatal(err)
	}
	report, err := s.InspectRegistry()
	if err != nil || len(report.Entries) != 1 || report.Entries[0].Status != "valid" {
		t.Fatalf("registry = %+v, %v", report, err)
	}
	if err := os.RemoveAll(stored); err != nil {
		t.Fatal(err)
	}
	fixed, err := s.Repair(home, project)
	if err != nil || len(fixed) != 1 || fixed[0].Kind != "broken" {
		t.Fatalf("repair = %+v, %v", fixed, err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("junction remains: %v", err)
	}
}

func TestImportPreservesJunctionsInsideSourceAsLinks(t *testing.T) {
	s, _, project := windowsStore(t)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "shared", "notes.txt"), "notes")
	source := filepath.Join(project, "guide")
	writeFile(t, filepath.Join(source, "SKILL.md"), "---\nname: guide\n---\n")
	junctionOrSkip(t, filepath.Join(outside, "shared"), filepath.Join(source, "shared"))
	err := s.ImportSkill("guide", source, false, project)
	if IsSymlinkPrivilegeError(err) {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err != nil {
		t.Fatalf("import = %v", err)
	}
	copied := filepath.Join(s.Path, "guide", "shared")
	if info, err := os.Lstat(copied); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("junction was not preserved as a link: %v, %v", info, err)
	}
	assertContent(t, filepath.Join(copied, "notes.txt"), "notes")
	assertJunction(t, filepath.Join(source, "shared"), filepath.Join(outside, "shared"))
}

func TestDeleteAndRenameWithStoreJunction(t *testing.T) {
	s, home, project := windowsStore(t)
	if _, err := s.CreateSkill("alpha", ""); err != nil {
		t.Fatal(err)
	}
	alphaTarget, err := resolvedAbs(filepath.Join(s.Path, "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	alphaLink := filepath.Join(project, ".claude", "skills", "alpha")
	junctionOrSkip(t, alphaTarget, alphaLink)

	err = s.RenameSkill("alpha", "beta", home, project)
	if IsSymlinkPrivilegeError(err) {
		if delErr := s.DeleteSkill("alpha", home, project); delErr != nil {
			t.Fatalf("delete after privilege skip = %v", delErr)
		}
		if _, statErr := os.Lstat(alphaLink); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("junction remained after delete: %v", statErr)
		}
		return
	}
	if err != nil {
		t.Fatalf("rename with store junction = %v", err)
	}
	betaTarget, err := resolvedAbs(filepath.Join(s.Path, "beta"))
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := skillslock.ResolveReal(alphaLink)
	if err != nil || resolved != betaTarget {
		t.Fatalf("renamed link resolves to %q (err=%v), want %q", resolved, err, betaTarget)
	}
	if err := s.DeleteSkill("beta", home, project); err != nil {
		t.Fatalf("delete with store link = %v", err)
	}
	if _, err := os.Lstat(alphaLink); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("link remains after delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Path, "beta")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stored skill remains after delete: %v", err)
	}
	if _, err := s.CreateSkill("gamma", ""); err != nil {
		t.Fatal(err)
	}
	gammaTarget, err := resolvedAbs(filepath.Join(s.Path, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	gammaLink := filepath.Join(project, ".claude", "skills", "gamma")
	junctionOrSkip(t, gammaTarget, gammaLink)
	if err := s.DeleteSkill("gamma", home, project); err != nil {
		t.Fatalf("delete with direct store junction = %v", err)
	}
	if _, err := os.Lstat(gammaLink); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("gamma junction remains after delete: %v", err)
	}
}
