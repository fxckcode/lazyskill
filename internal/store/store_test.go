package store

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/fxckcode/lazyskill/internal/agents"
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
