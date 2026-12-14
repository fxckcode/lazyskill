package tui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
	"github.com/fxckcode/lazyskill/internal/store"
)

func newTestPaths(t *testing.T) (home, project string, storage *store.Store) {
	t.Helper()
	canonicalTemp := func() string {
		path, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	return canonicalTemp(), canonicalTemp(), store.New(filepath.Join(canonicalTemp(), "store"))
}

func TestCheckUpdatesDisplaysAvailableResult(t *testing.T) {
	home, project, storage := newTestPaths(t)
	m := New(home, project, storage)
	m.Update(checkUpdatesResult{results: []store.UpstreamCheckResult{{Key: "guide", State: store.CheckUpdateAvailable, CurrentCommit: "12345678", RemoteCommit: "abcdefgh"}}})
	if m.dialog == nil || m.dialog.title != "Source updates" || m.updates["guide"].State != store.CheckUpdateAvailable {
		t.Fatalf("missing update result: %#v", m.dialog)
	}
}

func TestBulkSourceUpdateFlow(t *testing.T) {
	if testing.Short() {
		t.Skip("uses a local Git repository")
	}
	home, project, storage := newTestPaths(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	upstream := filepath.Join(t.TempDir(), "u")
	if err := os.MkdirAll(upstream, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", upstream}, args...)...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("local git: %s: %v", output, err)
		}
		return strings.TrimSpace(string(output))
	}
	git("init")
	git("config", "user.name", "test")
	git("config", "user.email", "test@local")
	writeSkill(t, filepath.Join(upstream, "SKILL.md"), "base\n")
	git("add", "SKILL.md")
	git("commit", "-m", "base")
	base := git("rev-parse", "HEAD")
	if _, err := storage.CreateSkill("local", ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"guide", "dirty"} {
		if err := storage.InstallFromGit(upstream, "", key); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.InstallFromGit(upstream, base, "pinned"); err != nil {
		t.Fatal(err)
	}
	writeSkill(t, filepath.Join(storage.Path, "dirty", "SKILL.md"), "dirty\n")
	writeSkill(t, filepath.Join(upstream, "SKILL.md"), "remote\n")
	git("commit", "-am", "remote")
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
	if len(m.updates) != 0 {
		t.Fatal("startup checked sources")
	}
	press(m, "C")
	if m.dialog == nil || m.dialog.title != "Source updates" || m.updates["guide"].State != store.CheckUpdateAvailable {
		t.Fatalf("check: %+v", m.dialog)
	}
	m.dialog = nil
	for i, index := range m.matches {
		if m.skills[index].Name == "guide" {
			m.cursor[skillsPane] = i
		}
	}
	m.tabs = 2
	if rows := strings.Join(m.skillRows(80, 20), "\n"); !strings.Contains(rows, "↑") {
		t.Fatalf("no update badge: %s", rows)
	}
	if lines := strings.Join(m.previewLines(), "\n"); !strings.Contains(lines, "Update available") {
		t.Fatalf("no update info: %s", lines)
	}
	press(m, "C", "1")
	if m.dialog == nil || m.dialog.title != "Update results" {
		t.Fatalf("update dialog: %+v", m.dialog)
	}
	if _, ok := m.updates["guide"]; ok {
		t.Fatal("updated skill still marked available")
	}
	for key, want := range map[string]string{"guide": "remote\n", "dirty": "dirty\n", "pinned": "base\n"} {
		data, err := os.ReadFile(filepath.Join(storage.Path, key, "SKILL.md"))
		if err != nil || string(data) != want {
			t.Errorf("%s: %q %v", key, data, err)
		}
	}
}

func writeSkill(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func press(m *Model, keys ...string) {
	for _, key := range keys {
		deliver(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
	}
}

func special(m *Model, key tea.KeyType) {
	deliver(m, tea.KeyMsg{Type: key})
}

func deliver(m *Model, msg tea.Msg) {
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, cmd := range batch {
			deliver(m, cmd())
		}
		return
	}
	_, cmd := m.Update(msg)
	if cmd != nil {
		deliver(m, cmd())
	}
}

func testModel(home, project string, storage *store.Store) *Model {
	m := New(home, project, storage)
	m.detect = func(home, project string) []agents.DetectedAgent { return agents.DetectWith("", "", nil) }
	deliver(m, m.refresh()())
	return m
}

func TestNewModelAndPaneNavigation(t *testing.T) {
	home, project, storage := newTestPaths(t)
	writeSkill(t, filepath.Join(home, ".claude/skills/first/SKILL.md"), "# Hello")
	writeSkill(t, filepath.Join(project, ".agents/skills/second.md"), "# World")
	m := testModel(home, project, storage)
	if m.focus != skillsPane || m.scope != agents.Global || m.selectedSkill().Name != "first" {
		t.Fatalf("unexpected initial state: %+v", m)
	}
	if _, err := os.Stat(storage.Path); !os.IsNotExist(err) {
		t.Fatalf("opening an uninitialized store unexpectedly created it: %v", err)
	}
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 26})
	for _, label := range []string{"[1] Skills", "[2] Agents (global)", "[3] Versions", "Preview", "first [G] 0L", "# Hello"} {
		if !strings.Contains(m.View(), label) {
			t.Errorf("missing %q from the initial view", label)
		}
	}
	special(m, tea.KeyDown)
	if m.selectedSkill().Name != "second" {
		t.Fatal("down did not select the second skill")
	}
	special(m, tea.KeyTab)
	press(m, "j")
	if m.focus != agentsPane || m.cursor[agentsPane] != 1 {
		t.Fatal("Tab or j did not navigate the Agents pane")
	}
	special(m, tea.KeyShiftTab)
	press(m, "k")
	if m.focus != skillsPane || m.selectedSkill().Name != "first" {
		t.Fatal("Shift+Tab or k did not navigate the Skills pane")
	}
	press(m, "3")
	if m.focus != versionsPane || !strings.Contains(m.View(), "No version diff to display") {
		t.Fatal("3 did not show the Versions pane and empty Diff")
	}
	press(m, "2")
	if m.focus != agentsPane {
		t.Fatal("2 did not focus Agents")
	}
	press(m, "1")
	if m.focus != skillsPane {
		t.Fatal("1 did not focus Skills")
	}
}

func TestFilteringAndRescan(t *testing.T) {
	home, project, storage := newTestPaths(t)
	writeSkill(t, filepath.Join(project, ".cursor/skills/alpha.md"), "# Alpha")
	writeSkill(t, filepath.Join(project, ".cursor/skills/beta.md"), "---\nname: beta\ndescription: Quick reference\n---\n")
	m := testModel(home, project, storage)
	press(m, "2", "/", "QUICK")
	if !m.filter || m.focus != skillsPane || len(m.matches) != 1 || m.selectedSkill().Name != "beta" {
		t.Fatalf("filter did not select a case-insensitive description match: %+v", m)
	}
	special(m, tea.KeyEnter)
	if m.filter || m.query != "QUICK" {
		t.Fatal("Enter should leave filter mode without dropping the query")
	}
	press(m, "/", "z")
	if m.selectedSkill() != nil {
		t.Fatal("nonmatching query should leave no selection")
	}
	special(m, tea.KeyBackspace)
	special(m, tea.KeyEsc)
	if m.filter || m.selectedSkill().Name != "beta" {
		t.Fatal("backspace and Esc should restore the previous match and leave filter mode")
	}
	special(m, tea.KeyEsc)
	if len(m.matches) != 2 || m.query != "" {
		t.Fatal("Esc outside input mode should clear the filter")
	}
	writeSkill(t, filepath.Join(project, ".pi/skills/gamma/SKILL.md"), "# Gamma")
	press(m, "r")
	if len(m.matches) != 3 || m.selectedSkill().Name != "beta" {
		t.Fatal("rescan did not pick up the new skill or lost the selection")
	}
}

func TestAdoptShareUnshareAndScope(t *testing.T) {
	home, project, storage := newTestPaths(t)
	source := filepath.Join(home, ".claude/skills/guide.md")
	writeSkill(t, source, "# Guide")
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 112, Height: 36})

	press(m, "s")
	if m.dialog == nil || !m.dialog.confirm {
		t.Fatal("expected import confirmation")
	}
	press(m, "y")
	if m.dialog == nil || !strings.HasPrefix(m.dialog.title, "Share ·") {
		t.Fatal("expected guided share after import")
	}
	special(m, tea.KeyEsc)
	press(m, "2")
	stored := filepath.Join(storage.Path, "guide", "SKILL.md")
	if dest, err := os.Readlink(source); err != nil || dest != stored {
		t.Fatalf("adopted Markdown link = %q, %v", dest, err)
	}
	if !m.selectedSkill().InStore || len(m.versions) != 1 || !strings.Contains(m.View(), "[linked]") {
		t.Fatal("import did not refresh the skill, agent status, and history")
	}
	press(m, "g", "j")
	if m.scope != agents.Project || !strings.Contains(m.View(), "[2] Agents (project)") {
		t.Fatal("g did not switch to project scope")
	}
	special(m, tea.KeySpace)
	shared := filepath.Join(project, ".agents/skills/guide")
	if dest, err := os.Readlink(shared); err != nil || dest != filepath.Dir(stored) {
		t.Fatalf("shared project link = %q, %v", dest, err)
	}
	if !strings.Contains(m.View(), "guide [GPS] 4L") || installationFor(m.selectedSkill(), "codex", agents.Project) == nil {
		t.Fatal("sharing did not refresh linked agent and scope badges")
	}
	press(m, "s")
	if m.dialog == nil || m.dialog.title != "Unshare shared path" {
		t.Fatal("expected shared path confirmation")
	}
	press(m, "y")
	if _, err := os.Lstat(shared); !os.IsNotExist(err) {
		t.Fatalf("unshare did not remove the project link: %v", err)
	}
	press(m, "g", "k", "s")
	if _, err := os.Lstat(source); !os.IsNotExist(err) {
		t.Fatalf("unshare should remove the original standalone link by filename: %v", err)
	}
	if skill := m.selectedSkill(); m.scope != agents.Global || skill == nil || !skill.InStore || len(skill.Installations) != 0 {
		t.Fatalf("the skill should remain discoverable in the store: %+v", skill)
	}
}

func TestProjectScopeDoesNotMutateMatchingGlobalDirectory(t *testing.T) {
	home, _, storage := newTestPaths(t)
	source := filepath.Join(t.TempDir(), "guide.md")
	writeSkill(t, source, "# Guide")
	if err := storage.ImportSkill("guide", source, false); err != nil {
		t.Fatal(err)
	}
	m := testModel(home, home+string(filepath.Separator)+".", storage)
	link := filepath.Join(home, ".claude/skills/guide")
	press(m, "2", "g", "s")
	if !strings.Contains(m.status, "Press g to switch to global scope") {
		t.Fatalf("expected status directing user to global scope, got %q", m.status)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("project share created a global link: %v", err)
	}
	press(m, "g", "s")
	target, err := os.Readlink(link)
	if err != nil || target != filepath.Join(storage.Path, "guide") {
		t.Fatalf("global share link = %q, %v", target, err)
	}
	press(m, "g", "s")
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Fatalf("project unshare mutated the global link: %q, %v", got, err)
	}
	press(m, "g", "s")
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("global unshare left a link: %v", err)
	}
	m.cursor[agentsPane] = len(agents.Supported) - 1
	press(m, "g", "s")
	if got, err := os.Readlink(filepath.Join(home, ".pi/skills/guide")); err != nil || got != target {
		t.Fatalf("project share with a distinct global directory was blocked: %q, %v", got, err)
	}
}

func TestAdoptRefusesAnExistingStorePath(t *testing.T) {
	home, project, storage := newTestPaths(t)
	storedSource := filepath.Join(t.TempDir(), "original.md")
	const original = "---\nname: renamed\n---\n# Stored copy"
	writeSkill(t, storedSource, original)
	if err := storage.ImportSkill("guide", storedSource, false); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(project, ".pi/skills/guide.md")
	const localBody = "# Local copy"
	writeSkill(t, local, localBody)
	m := testModel(home, project, storage)
	if skill := m.selectedSkill(); skill == nil || skill.Name != "guide" || skill.InStore {
		t.Fatalf("expected local guide to be selected, got %+v", skill)
	}
	press(m, "i")
	if !m.failed || !strings.Contains(m.status, "already exists") {
		t.Fatalf("expected import collision error, got %q", m.status)
	}
	stored := filepath.Join(storage.Path, "guide", "SKILL.md")
	if got, err := os.ReadFile(stored); err != nil || string(got) != original {
		t.Fatalf("stored copy changed: %q, %v", got, err)
	}
	if info, err := os.Lstat(local); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("local skill should remain a regular file: %v, %v", info, err)
	}
	if got, err := os.ReadFile(local); err != nil || string(got) != localBody {
		t.Fatalf("local copy changed: %q, %v", got, err)
	}
}

func TestVersionDiffAndRestore(t *testing.T) {
	home, project, storage := newTestPaths(t)
	source := filepath.Join(project, ".pi/skills/guide/SKILL.md")
	writeSkill(t, source, "first body\n")
	m := testModel(home, project, storage)
	press(m, "i")
	if skill := m.selectedSkill(); skill == nil || !skill.InStore {
		t.Fatalf("directory import did not succeed: %q (%+v)", m.status, skill)
	}
	writeSkill(t, source, "second body\n")
	press(m, "u")
	special(m, tea.KeyEnter)
	press(m, "3")
	if len(m.versions) != 2 || !strings.Contains(m.diff, "+second body") {
		t.Fatalf("expected two versions and an updated diff: %v, %s (status %q)", m.versions, m.diff, m.status)
	}
	first := m.versions[1].ShortHash
	press(m, "j")
	if !strings.Contains(m.diff, "+first body") {
		t.Fatal("version navigation did not update the diff")
	}
	special(m, tea.KeyEnter)
	press(m, "y")
	if len(m.versions) != 3 || m.selectedVersion().Message != "Restore skill guide to "+first {
		t.Fatalf("restoration did not add a commit and refresh history: %+v", m.versions)
	}
	if content, err := os.ReadFile(source); err != nil || string(content) != "first body\n" {
		t.Fatalf("linked installation did not see restored content: %q, %v", content, err)
	}
	press(m, "u")
	if m.status != "No changes to save" {
		t.Fatalf("clean snapshot status = %q", m.status)
	}
}

func TestEmptyAndErrorStatuses(t *testing.T) {
	home, project, storage := newTestPaths(t)
	m := testModel(home, project, storage)
	press(m, "i")
	if m.status != "No skill selected" {
		t.Fatalf("empty import status = %q", m.status)
	}
	press(m, "3", "c")
	if m.status != "No version selected" {
		t.Fatalf("empty restore status = %q", m.status)
	}
	writeSkill(t, filepath.Join(project, ".pi/skills/guide/SKILL.md"), "---\nname: ../unsafe\n---\n")
	press(m, "r", "i")
	if !m.failed || !strings.Contains(m.status, "invalid skill name") {
		t.Fatalf("failed import status = %q", m.status)
	}
	writeSkill(t, filepath.Join(project, ".claude/skills"), "not a directory")
	press(m, "r")
	if !m.failed || !strings.Contains(m.status, "Scan failed") {
		t.Fatalf("failed scan status = %q", m.status)
	}
}

func TestViewAdaptsAndScrolls(t *testing.T) {
	home, project, storage := newTestPaths(t)
	writeSkill(t, filepath.Join(project, ".pi/skills/guide/SKILL.md"),
		strings.Repeat("long preview line · 界\n", 60)+"\x1b[2Jbottom marker")
	m := testModel(home, project, storage)
	for _, size := range []tea.WindowSizeMsg{{Width: 44, Height: 14}, {Width: 80, Height: 24}, {Width: 110, Height: 32}} {
		m.Update(size)
		if got := lipgloss.Width(m.View()); got != size.Width {
			t.Errorf("view width at %+v = %d", size, got)
		}
		if got := lipgloss.Height(m.View()); got != size.Height {
			t.Errorf("view height at %+v = %d", size, got)
		}
	}
	press(m, "J")
	if m.previewOffset != 1 {
		t.Fatal("J did not scroll the preview")
	}
	press(m, "K")
	for i := 0; i < 6; i++ {
		special(m, tea.KeyPgDown)
	}
	if view := m.View(); !strings.Contains(view, "bottom marker") || strings.Contains(view, "\x1b[2J") {
		t.Fatal("Page Down did not reveal a sanitized end of the preview")
	}
	press(m, "?")
	if !m.help || !strings.Contains(m.View(), "Keybindings") || !strings.Contains(m.View(), "Cycle focus") {
		t.Fatal("help should show all keybindings at a normal terminal size")
	}
	press(m, "?")
	if m.help {
		t.Fatal("? did not dismiss help")
	}
}

func TestDuplicateNameImportsPreviewedInstallation(t *testing.T) {
	home, project, storage := newTestPaths(t)
	first := filepath.Join(home, ".claude/skills/first.md")
	second := filepath.Join(project, ".pi/skills/second.md")
	writeSkill(t, first, "---\nname: deploy\n---\nClaude content")
	writeSkill(t, second, "---\nname: deploy\n---\nPi content")
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 26})
	press(m, "j")
	if !strings.Contains(m.View(), "Pi content") {
		t.Fatalf("Pi selection does not show its contents: %+v", m.selectedSkill())
	}
	press(m, "i")
	content, err := os.ReadFile(filepath.Join(storage.Path, "deploy", "SKILL.md"))
	if err != nil || !strings.Contains(string(content), "Pi content") {
		t.Fatalf("imported content = %q, %v", content, err)
	}
	if info, err := os.Lstat(first); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("import modified the other agent's copy: %v, %v", info, err)
	}
}

func TestPreviewFocusMouseScrollErrorDetailsAndRefresh(t *testing.T) {
	home, project, storage := newTestPaths(t)
	path := filepath.Join(project, ".pi/skills/guide/SKILL.md")
	writeSkill(t, path, strings.Repeat("body\n", 50))
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 25})
	press(m, "3")
	special(m, tea.KeyTab)
	press(m, "[", "j")
	if m.focus != previewPane || m.previewOffset != 1 {
		t.Fatalf("preview focus: %d; offset: %d", m.focus, m.previewOffset)
	}
	deliver(m, tea.MouseMsg{Button: tea.MouseButtonWheelDown})
	if m.previewOffset != 4 {
		t.Fatalf("mouse scroll offset = %d", m.previewOffset)
	}
	m.setStatus("Error", os.ErrPermission)
	press(m, "!")
	if !strings.Contains(m.View(), "permission denied") {
		t.Fatal("error detail was not visible")
	}
	special(m, tea.KeyEsc)
	writeSkill(t, path, "changed externally")
	_, cmd := m.Update(refreshTick{})
	if cmd == nil {
		t.Fatal("idle tick did not schedule a scan")
	}
	_, nextTick := m.Update(cmd())
	if nextTick == nil {
		t.Fatal("periodic scan did not schedule its next tick")
	}
	if !strings.Contains(m.View(), "changed externally") {
		t.Fatal("periodic scan did not update preview")
	}
	if m.loading || strings.Contains(m.View(), "Scanning skills") {
		t.Fatal("periodic scan left its progress state visible")
	}
}

func TestUndoAndDuplicateDialogs(t *testing.T) {
	home, project, storage := newTestPaths(t)
	m := testModel(home, project, storage)
	press(m, "z")
	if m.dialog == nil || m.dialog.detail != "No deleted skills" {
		t.Fatal("missing empty deleted-skill state")
	}
	special(m, tea.KeyEsc)
	if _, err := storage.CreateSkill("guide", "Instructions"); err != nil {
		t.Fatal(err)
	}
	if err := storage.DeleteSkill("guide", home, project); err != nil {
		t.Fatal(err)
	}
	press(m, "z")
	if m.dialog == nil || m.dialog.text != "guide" {
		t.Fatal("expected deleted guide")
	}
	special(m, tea.KeyEnter)
	if skill := m.selectedSkill(); skill == nil || skill.Name != "guide" {
		t.Fatal("restored skill not selected")
	}
	press(m, "y", "copy")
	special(m, tea.KeyEnter)
	if skill := m.selectedSkill(); skill == nil || skill.Name != "copy" {
		t.Fatal("duplicated skill not selected")
	}
}

func TestIncompleteRegistryRequiresExplicitConfirmation(t *testing.T) {
	for _, action := range []string{"R", "x"} {
		t.Run(action, func(t *testing.T) {
			home, project, storage := newTestPaths(t)
			skillPath, err := storage.CreateSkill("guide", "")
			if err != nil {
				t.Fatal(err)
			}
			writeSkill(t, filepath.Join(storage.Path, ".lazyskill-links.json"), `{"incomplete":true}`)
			m := testModel(home, project, storage)
			begin := func() {
				press(m, action)
				if action == "R" {
					special(m, tea.KeyCtrlU)
					press(m, "renamed")
					special(m, tea.KeyEnter)
				} else {
					press(m, "y")
				}
				if m.dialog == nil || !m.dialog.confirm || !strings.Contains(m.dialog.detail, "other projects may become dangling") {
					t.Fatal("missing explicit warning and confirmation")
				}
			}
			begin()
			press(m, "n")
			if _, err := os.Stat(skillPath); err != nil {
				t.Fatalf("cancel modified the skill: %v", err)
			}
			begin()
			press(m, "y")
			if _, err := os.Stat(skillPath); !os.IsNotExist(err) {
				t.Fatalf("confirmed operation did not remove the old path: %v", err)
			}
			if action == "R" {
				if skill := m.selectedSkill(); skill == nil || skill.Name != "renamed" {
					t.Fatal("renamed skill not selected")
				}
			}
		})
	}
}

func TestStoreQueriesAreDeferredAndCancelable(t *testing.T) {
	home, project, storage := newTestPaths(t)
	if _, err := storage.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	m := New(home, project, storage)
	_, history := m.Update(m.refresh()())
	if history == nil || !m.reading || len(m.versions) != 0 {
		t.Fatal("history was not deferred")
	}
	deliver(m, history())
	_, diff := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("3")})
	if diff == nil || !m.reading || m.diff != "" {
		t.Fatal("diff was not deferred")
	}
	special(m, tea.KeyEsc)
	deliver(m, diff())
	if m.reading || m.diff != "" {
		t.Fatal("canceled diff was applied")
	}
	_, doctor := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("D")})
	if doctor == nil || !m.checking || m.dialog != nil {
		t.Fatal("doctor was not deferred")
	}
	deliver(m, doctor())
	if m.checking || m.dialog == nil {
		t.Fatal("doctor result was not applied")
	}
}

func TestPeriodicScanPreservesVersionAndScroll(t *testing.T) {
	home, project, storage := newTestPaths(t)
	if _, err := storage.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(storage.Path, "guide", "SKILL.md")
	writeSkill(t, path, strings.Repeat("body\n", 50))
	if err := storage.UpdateSkill("guide", "Make a long diff"); err != nil {
		t.Fatal(err)
	}
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 25})
	press(m, "3", "4", "j")
	hash, offset := m.selectedVersion().Hash, m.previewOffset
	if offset == 0 {
		t.Fatal("test setup did not scroll")
	}
	writeSkill(t, path, "new snapshot")
	if err := storage.UpdateSkill("guide", "New version"); err != nil {
		t.Fatal(err)
	}
	deliver(m, m.scan(true)())
	if m.cursor[versionsPane] != 1 || m.selectedVersion().Hash != hash || m.previewOffset != offset ||
		!strings.Contains(m.diff, "Make a long diff") {
		t.Fatalf("selection reset: version %d %+v offset %d", m.cursor[versionsPane], m.selectedVersion(), m.previewOffset)
	}
}

func TestQuitWaitsForMutation(t *testing.T) {
	home, project, storage := newTestPaths(t)
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 25})
	operation := m.perform("Saving", func() error { return nil })
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if cmd != nil || !strings.Contains(m.View(), operationInProgress) {
		t.Fatalf("quit while saving: command=%v, status=%q", cmd != nil, m.status)
	}
	deliver(m, operation())
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if cmd == nil {
		t.Fatal("quit remained blocked after saving")
	}
}

func TestImportPrefersHighlightedAgentInSelectedScope(t *testing.T) {
	home, project, storage := newTestPaths(t)
	global := filepath.Join(home, ".claude", "skills", "guide.md")
	selected := filepath.Join(project, ".cursor", "skills", "guide.md")
	for _, path := range []string{global, selected} {
		writeSkill(t, path, "# Identical copies")
	}
	m := testModel(home, project, storage)
	press(m, "2", "g", "j", "j", "i")
	if info, err := os.Lstat(selected); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("highlighted project copy was not adopted: %v, %v", info, err)
	}
	if info, err := os.Lstat(global); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("global copy was modified: %v, %v", info, err)
	}
}

func TestCreateRenameAndDeleteDialogs(t *testing.T) {
	home, project, storage := newTestPaths(t)
	m := testModel(home, project, storage)
	press(m, "n", "guide")
	special(m, tea.KeyEnter)
	if skill := m.selectedSkill(); skill == nil || skill.Name != "guide" {
		t.Fatalf("create did not select skill: %+v", skill)
	}
	press(m, "R")
	special(m, tea.KeyCtrlU)
	press(m, "renamed")
	special(m, tea.KeyEnter)
	if key := storeKey(m.selectedSkill()); key != "renamed" {
		t.Fatalf("renamed key = %s", key)
	}
	press(m, "x", "n")
	if m.selectedSkill() == nil {
		t.Fatal("cancelled delete removed skill")
	}
	press(m, "x", "y")
	if m.selectedSkill() != nil {
		t.Fatal("confirmed delete did not remove skill")
	}
}

func TestDetectedAgentsVisibility(t *testing.T) {
	home, project, storage := newTestPaths(t)
	m := New(home, project, storage)
	m.detected = []agents.DetectedAgent{{Agent: agents.Supported[0], Status: agents.StatusInstalled}, {Agent: agents.Supported[1], Status: agents.StatusNotInstalled}}
	if len(m.visibleAgents()) != 1 {
		t.Fatal("expected detected-only view")
	}
	press(m, "a")
	if len(m.visibleAgents()) != 2 {
		t.Fatal("expected all agents")
	}
}

func TestDetectedAgentsSelectionAndFallback(t *testing.T) {
	home, project, storage := newTestPaths(t)
	m := New(home, project, storage)
	all := agents.DetectWith("", "", nil)
	m.detected = all
	if len(m.visibleAgents()) != len(agents.Supported) {
		t.Fatal("zero detections should show all")
	}
	all[1].Status = agents.StatusConfigFound
	all[3].Status = agents.StatusInstalled
	m.detected = all
	if len(m.visibleAgents()) != 2 {
		t.Fatal("expected two detected agents")
	}
	m.cursor[agentsPane] = 1
	press(m, "a")
	if m.selectedAgent().Agent.ID != "windsurf" {
		t.Fatal("selection was not preserved")
	}
	m.cursor[agentsPane] = 8
	press(m, "a")
	if m.cursor[agentsPane] != 1 {
		t.Fatal("selection was not clamped")
	}
	m.scanID = 1
	replacement := agents.DetectWith("", "", nil)
	replacement[0].Status = agents.StatusInstalled
	m.Update(scanResult{id: 1, detected: replacement, dirty: map[string]bool{}})
	if m.cursor[agentsPane] != 0 || m.selectedAgent().Agent.ID != "claude" {
		t.Fatal("rescan did not clamp selection")
	}
}

func TestShareUnimportedRequiresConfirmation(t *testing.T) {
	home, project, storage := newTestPaths(t)
	source := filepath.Join(home, ".claude/skills/guide.md")
	writeSkill(t, source, "# Guide")
	m := testModel(home, project, storage)
	press(m, "s")
	if m.dialog == nil || !m.dialog.confirm || !strings.Contains(m.dialog.title, "Import & share") {
		t.Fatal("expected import and share confirmation")
	}
	press(m, "n")
	if _, err := os.Lstat(storage.Path); !os.IsNotExist(err) {
		t.Fatalf("cancel changed store: %v", err)
	}
}

func TestShareDialogOptionsAndResults(t *testing.T) {
	home, project, storage := newTestPaths(t)
	source := filepath.Join(home, ".claude/skills/guide.md")
	writeSkill(t, source, "# Guide")
	m := testModel(home, project, storage)
	m.detect = func(home, project string) []agents.DetectedAgent { return agents.DetectWith(home, project, nil) }
	deliver(m, m.refresh()())
	press(m, "s", "y")
	if m.dialog == nil || !strings.Contains(m.dialog.detail, "Claude") || !strings.Contains(m.dialog.detail, "Shared path:") {
		t.Fatalf("missing detected agents or shared path: %+v", m.dialog)
	}
	if !strings.Contains(m.dialog.options[0].label, "detected agents") {
		t.Fatal("detected share is not first")
	}
	last := len(m.dialog.options)
	press(m, fmt.Sprint(last))
	if m.scope != agents.Project || m.dialog == nil || !strings.Contains(m.dialog.title, "project") {
		t.Fatal("scope switch did not reopen dialog")
	}
	special(m, tea.KeyEsc)
	m.update(operationResult{text: "Shared guide", resultsTitle: "guide", results: []store.LinkResult{{Agent: "claude", Status: "linked"}, {Agent: "codex", Error: "local copy"}}})
	if !m.failed || m.dialog == nil || !strings.Contains(m.dialog.detail, "claude: [ok]") || !strings.Contains(m.dialog.detail, "codex: [error]") {
		t.Fatal("partial results not reported")
	}
}

func TestGuidedBatchShareConflictAndAllSupported(t *testing.T) {
	t.Setenv("APPDATA", "")
	home, project, storage := newTestPaths(t)
	if _, err := storage.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, ".claude"), 0755); err != nil {
		t.Fatal(err)
	}
	cursorSkill := filepath.Join(project, ".cursor", "skills", "guide", "SKILL.md")
	writeSkill(t, cursorSkill, "local cursor copy")

	m := testModel(home, project, storage)
	m.detect = func(home, project string) []agents.DetectedAgent { return agents.DetectWith(home, project, nil) }
	deliver(m, m.refresh()())

	press(m, "g", "S")
	if m.dialog == nil || !strings.Contains(m.dialog.detail, "Local copies preserved (not overwritten): Cursor") {
		t.Fatalf("missing local copy conflict preview: %+v", m.dialog)
	}

	press(m, "1")
	if !m.failed || m.dialog == nil || !strings.Contains(m.dialog.title, "Share results") {
		t.Fatalf("expected share results dialog on partial failure: failed=%v dialog=%+v", m.failed, m.dialog)
	}
	if !strings.Contains(m.dialog.detail, "claude: [ok] linked") || !strings.Contains(m.dialog.detail, "cursor: [error]") {
		t.Fatalf("unexpected share results detail:\n%s", m.dialog.detail)
	}
	if _, err := os.Readlink(filepath.Join(project, ".claude", "skills", "guide")); err != nil {
		t.Fatalf("claude link missing after detected share: %v", err)
	}
	if data, err := os.ReadFile(cursorSkill); err != nil || string(data) != "local cursor copy" {
		t.Fatalf("cursor local copy changed: %q, %v", data, err)
	}

	special(m, tea.KeyEsc)
	press(m, "S", "3")
	if _, err := os.Readlink(filepath.Join(project, ".pi", "skills", "guide")); err != nil {
		t.Fatalf("undetected pi link missing after share-all: %v", err)
	}
	if data, err := os.ReadFile(cursorSkill); err != nil || string(data) != "local cursor copy" {
		t.Fatalf("cursor local copy changed after share-all: %q, %v", data, err)
	}
}

func TestImportAndShareOnSourceAgentDoesNotUnshare(t *testing.T) {
	home, project, storage := newTestPaths(t)
	source := filepath.Join(home, ".claude", "skills", "guide.md")
	writeSkill(t, source, "# Guide")
	m := testModel(home, project, storage)

	press(m, "2", "s", "y")
	if m.selectedSkill() == nil || !m.selectedSkill().InStore {
		t.Fatalf("skill was not imported: %+v", m.selectedSkill())
	}
	if target, err := os.Readlink(source); err != nil || target != filepath.Join(storage.Path, "guide", "SKILL.md") {
		t.Fatalf("source symlink missing or unshared: target=%q, err=%v", target, err)
	}
}

func TestUpdateFromSourceLocalOnly(t *testing.T) {
	home, project, storage := newTestPaths(t)
	if _, err := storage.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	m := testModel(home, project, storage)
	press(m, "U")
	if m.dialog == nil || !strings.Contains(m.dialog.detail, "No Git source configured") {
		t.Fatalf("expected local-only dialog, got %+v", m.dialog)
	}
}

func TestUpdateFromSourceAllStatesAndInfoTab(t *testing.T) {
	home, project, storage := newTestPaths(t)
	upstreamDir := filepath.Join(t.TempDir(), "upstream")
	gitUpstream := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", upstreamDir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(upstreamDir, 0755); err != nil {
		t.Fatal(err)
	}
	gitUpstream("init")
	gitUpstream("config", "--local", "user.name", "test")
	gitUpstream("config", "--local", "user.email", "test@local")
	gitUpstream("config", "--local", "commit.gpgsign", "false")
	writeSkill(t, filepath.Join(upstreamDir, "SKILL.md"), "base line\n")
	gitUpstream("add", "SKILL.md")
	gitUpstream("commit", "-m", "Base")
	base := gitUpstream("rev-parse", "HEAD")

	if _, err := storage.CreateSkill("alocal", ""); err != nil {
		t.Fatal(err)
	}
	if err := storage.InstallFromGit(upstreamDir, "", "guide"); err != nil {
		t.Fatal(err)
	}
	if err := storage.InstallFromGit(upstreamDir, base, "pinned"); err != nil {
		t.Fatal(err)
	}

	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})

	// 1. Local skill: [3 Info] tab shows local-only source, u opens "Save local version".
	press(m, "[")
	if !strings.Contains(m.View(), "Source: local only (no Git upstream)") {
		t.Fatalf("missing local-only source in Info tab:\n%s", m.View())
	}
	writeSkill(t, filepath.Join(storage.Path, "alocal", "SKILL.md"), "edited local\n")
	press(m, "r", "u")
	if m.dialog == nil || m.dialog.title != "Save local version" {
		t.Fatalf("expected Save local version dialog, got %+v", m.dialog)
	}
	special(m, tea.KeyEsc)

	// 2. Trackable skill "guide": Info tab shows ref & U hint; U says already up to date.
	press(m, "j")
	if m.selectedSkill().Name != "guide" {
		t.Fatalf("expected guide selected, got %+v", m.selectedSkill())
	}
	if !strings.Contains(m.View(), "Press U to update from source") {
		t.Fatalf("missing trackable source in Info tab:\n%s", m.View())
	}
	press(m, "U")
	if !strings.Contains(m.status, "already up to date") {
		t.Fatalf("expected up-to-date status, got %q", m.status)
	}

	// 3. Pinned skill "pinned": Info tab shows pinned; U opens pinned dialog.
	press(m, "j")
	if m.selectedSkill().Name != "pinned" {
		t.Fatalf("expected pinned selected, got %+v", m.selectedSkill())
	}
	if !strings.Contains(m.View(), "Pinned install (will not auto-update)") || !strings.Contains(m.View(), "· pinned)") {
		t.Fatalf("missing pinned source in Info tab:\n%s", m.View())
	}
	press(m, "U")
	if m.dialog == nil || !strings.Contains(m.dialog.detail, "Pinned to") {
		t.Fatalf("expected pinned dialog, got %+v", m.dialog)
	}
	special(m, tea.KeyEsc)

	// 4. Dirty guide: U asks to save local version first; y opens Save local version; Enter saves.
	press(m, "k")
	guideFile := filepath.Join(storage.Path, "guide", "SKILL.md")
	writeSkill(t, guideFile, "local clean line\n")
	press(m, "U")
	if m.dialog == nil || !m.dialog.confirm || !strings.Contains(m.dialog.title, "Unsaved local changes") {
		t.Fatalf("expected dirty confirm dialog, got %+v", m.dialog)
	}
	press(m, "y")
	if m.dialog == nil || m.dialog.title != "Save local version" {
		t.Fatalf("expected Save local version after confirm, got %+v", m.dialog)
	}
	special(m, tea.KeyEnter)

	// 5. Non-conflicting upstream update: U updates cleanly and reports transition.
	writeSkill(t, filepath.Join(upstreamDir, "upstream.txt"), "new upstream file\n")
	gitUpstream("add", "upstream.txt")
	gitUpstream("commit", "-m", "Add file")
	press(m, "U")
	if !strings.Contains(m.status, "Updated guide from source") || !strings.Contains(m.status, "→") {
		t.Fatalf("expected updated status, got %q", m.status)
	}
	if _, err := os.Stat(filepath.Join(storage.Path, "guide", "upstream.txt")); err != nil {
		t.Fatalf("upstream file not pulled: %v", err)
	}

	// 6. Conflicting upstream update: U shows conflict dialog and preserves local content.
	writeSkill(t, guideFile, "local conflict\n")
	press(m, "u")
	special(m, tea.KeyEnter)
	writeSkill(t, filepath.Join(upstreamDir, "SKILL.md"), "upstream conflict\n")
	gitUpstream("commit", "-am", "Conflicting line")
	press(m, "U")
	if !m.failed || m.dialog == nil || !strings.Contains(m.dialog.title, "Upstream merge conflict") {
		t.Fatalf("expected conflict dialog: failed=%v dialog=%+v status=%q", m.failed, m.dialog, m.status)
	}
	if data, err := os.ReadFile(guideFile); err != nil || string(data) != "local conflict\n" {
		t.Fatalf("local content overwritten on conflict: %q, %v", data, err)
	}
}

func TestUpdateFromSourceInfoTabWithLongPath(t *testing.T) {
	home, project, storage := newTestPaths(t)
	upstreamDir := filepath.Join(t.TempDir(), "long-upstream-skill-repo")
	if err := os.MkdirAll(upstreamDir, 0755); err != nil {
		t.Fatal(err)
	}
	gitUpstream := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", upstreamDir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitUpstream("init")
	gitUpstream("config", "--local", "user.name", "test")
	gitUpstream("config", "--local", "user.email", "test@local")
	gitUpstream("config", "--local", "commit.gpgsign", "false")
	writeSkill(t, filepath.Join(upstreamDir, "SKILL.md"), "base\n")
	gitUpstream("add", "SKILL.md")
	gitUpstream("commit", "-m", "Base")

	if err := storage.InstallFromGit(upstreamDir, "", "guide"); err != nil {
		t.Fatal(err)
	}
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	press(m, "[")
	view := m.View()
	if !strings.Contains(view, "Press U to update from source") || !strings.Contains(view, "Source: Git") {
		t.Fatalf("long path broke source hint in Info tab:\n%s", view)
	}
}

func TestGuidedShareDialogScrollsDetailWithPinnedOptions(t *testing.T) {
	t.Setenv("APPDATA", "")
	home, project, storage := newTestPaths(t)
	if _, err := storage.CreateSkill("guide", ""); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".claude", ".codex", ".cursor", ".windsurf", ".opencode"} {
		if err := os.MkdirAll(filepath.Join(project, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeSkill(t, filepath.Join(project, ".pi", "skills", "guide", "SKILL.md"), "local pi copy")

	m := testModel(home, project, storage)
	m.detect = func(home, project string) []agents.DetectedAgent { return agents.DetectWith(home, project, nil) }
	deliver(m, m.refresh()())
	m.Update(tea.WindowSizeMsg{Width: 76, Height: 15})

	press(m, "g", "S")
	initial := m.View()
	if !strings.Contains(initial, "Claude Code") || !strings.Contains(initial, "Share with detected agents") || !strings.Contains(initial, "Switch scope") {
		t.Fatalf("initial short-terminal guided dialog missing top detail or options:\n%s", initial)
	}

	for range 10 {
		press(m, "J")
	}
	scrolled := m.View()
	if !strings.Contains(scrolled, "Local copies preserved") || !strings.Contains(scrolled, "Share with detected agents") {
		t.Fatalf("scrolled guided dialog missing conflict preview or pinned options:\n%s", scrolled)
	}

	special(m, tea.KeyPgUp)
	special(m, tea.KeyPgUp)
	backUp := m.View()
	if !strings.Contains(backUp, "Claude Code") {
		t.Fatalf("pgup did not scroll back to top detail:\n%s", backUp)
	}
}

func TestActionsMenuAndEmptyOnboardingT5(t *testing.T) {
	home, project, storage := newTestPaths(t)
	m := New(home, project, storage)
	m.loading = false
	rows := strings.Join(m.skillRows(80, 10), "\n") + strings.Join(m.previewLines(), "\n")
	for _, want := range []string{"Create a skill", "Install Hub", "Actions menu", "Detected CLI agents:"} {
		if !strings.Contains(rows, want) {
			t.Errorf("missing %q: %s", want, rows)
		}
	}
	press(m, "m")
	if m.dialog == nil || !strings.Contains(m.dialog.title, "Actions") {
		t.Fatal("missing actions menu")
	}
}

func TestActionsContextAndSymlinkWarningT5(t *testing.T) {
	home, project, storage := newTestPaths(t)
	m := New(home, project, storage)
	m.loading = false
	m.skills = []agents.Skill{{Name: "guide", StorePath: "guide"}}
	m.matches = []int{0}
	m.actionsDialog()
	labels := func() string {
		var a []string
		for _, o := range m.dialog.options {
			a = append(a, o.label)
		}
		return strings.Join(a, "\n")
	}
	for _, want := range []string{"Import into central store", "Import & share with agents (S)"} {
		if !strings.Contains(labels(), want) {
			t.Fatal(labels())
		}
	}
	m.dialog = nil
	m.skills = nil
	m.matches = nil
	m.actionsDialog()
	for i, option := range m.dialog.options {
		if strings.Contains(option.label, "Create new skill") {
			m.dialog.selected = i
			break
		}
	}
	special(m, tea.KeyEnter)
	if m.dialog == nil || !strings.Contains(m.dialog.title, "New skill") {
		t.Fatalf("action did not open create dialog: %+v", m.dialog)
	}
	m.dialog = nil
	m.skills = []agents.Skill{{Name: "guide", StorePath: "guide"}}
	m.matches = []int{0}
	m.skills[0].InStore = true
	m.dirty = map[string]bool{"guide": true}
	m.actionsDialog()
	for _, want := range []string{"Save local version", "Share / unshare"} {
		if !strings.Contains(labels(), want) {
			t.Fatal(labels())
		}
	}
	t.Cleanup(store.SetSymlinkProbe(func() error { return errors.New("enable symlinks") }))
	m.shareDialog()
	if !strings.Contains(m.dialog.detail, "Warning: enable symlinks") {
		t.Fatal(m.dialog.detail)
	}
	m.skills[0].Installations = []agents.Installation{{AgentID: "claude", PointsToStore: true}}
	m.tabs = 2
	m.width = 120
	m.height = 40
	if !strings.Contains(strings.Join(m.previewLines(), "\n"), "Shared impact: edits apply to") {
		t.Fatal(m.previewLines())
	}
}

func TestMouseClickFocusesPanesSelectsRowsAndSelectsPreviewTab(t *testing.T) {
	home, project, storage := newTestPaths(t)
	writeSkill(t, filepath.Join(project, ".pi/skills/a/SKILL.md"), "a")
	if _, err := storage.CreateSkill("b", "first"); err != nil {
		t.Fatal(err)
	}
	writeSkill(t, filepath.Join(storage.Path, "b", "SKILL.md"), "second body\n")
	if err := storage.UpdateSkill("b", "second version"); err != nil {
		t.Fatal(err)
	}
	m := testModel(home, project, storage)
	m.detect = func(string, string) []agents.DetectedAgent { return agents.DetectWith("", "", nil) }
	m.detected = m.detect(home, project)
	m.width, m.height = 100, 40
	l := m.layout()
	click := func(x, y int) {
		deliver(m, tea.MouseMsg{X: x, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	}
	click(1, 3)
	if m.focus != skillsPane || m.cursor[skillsPane] != 1 || len(m.versions) < 2 {
		t.Fatalf("skills: focus=%v cursor=%v versions=%d", m.focus, m.cursor, len(m.versions))
	}
	click(1, l.skills+3)
	if m.focus != agentsPane || m.cursor[agentsPane] != 1 {
		t.Fatalf("agents: focus=%v cursor=%v", m.focus, m.cursor)
	}
	click(1, l.skills+l.agents+3)
	if m.focus != versionsPane || m.cursor[versionsPane] != 1 || m.tabs != 1 || strings.TrimSpace(m.diff) == "" {
		t.Fatalf("versions: focus=%v cursor=%v tab=%d diff=%q", m.focus, m.cursor, m.tabs, m.diff)
	}
	_, spans := previewHeader(l.right-4, m.tabs)
	click(l.left+2+spans[1][0], 1)
	if m.focus != previewPane || m.tabs != 1 {
		t.Fatalf("clicking active tab switched tabs: focus=%v tab=%d", m.focus, m.tabs)
	}
	click(l.left+2+spans[2][0], 1)
	if m.tabs != 2 {
		t.Fatalf("clicking Info tab: got tab=%d", m.tabs)
	}
	_, spans = previewHeader(l.right-4, m.tabs)
	click(l.left+2+spans[0][0], 1)
	if m.tabs != 0 {
		t.Fatalf("clicking Content tab: got tab=%d", m.tabs)
	}
	click(l.left+2, 1)
	if m.tabs != 0 {
		t.Fatalf("clicking prefix changed tab: got tab=%d", m.tabs)
	}
	m.width = 50
	nl := m.layout()
	title, compactSpans := previewHeader(nl.right-4, m.tabs)
	if !strings.Contains(title, "[1] 2 3") {
		t.Fatalf("expected compact preview header, got %q", title)
	}
	click(nl.left+2+compactSpans[2][0], 1)
	if m.tabs != 2 {
		t.Fatalf("clicking compact tab 3: got tab=%d", m.tabs)
	}
	m.dialog = &dialog{title: "open"}
	tab := m.tabs
	_, spans = previewHeader(nl.right-4, m.tabs)
	click(nl.left+2+spans[0][0], 1)
	if m.tabs != tab {
		t.Fatal("dialog click changed tab")
	}
}

func TestBulkSourceUpdateOnlyTargetsCheckedAvailableSkills(t *testing.T) {
	if testing.Short() {
		t.Skip("uses local Git repositories")
	}
	home, project, storage := newTestPaths(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	initRepo := func(name, content string) string {
		repo := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		git := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %s: %v", args, out, err)
			}
		}
		git("init")
		git("config", "user.name", "test")
		git("config", "user.email", "test@local")
		writeSkill(t, filepath.Join(repo, "SKILL.md"), content)
		git("add", "SKILL.md")
		git("commit", "-m", "base")
		return repo
	}
	u1 := initRepo("u1", "one base\n")
	u2 := initRepo("u2", "two base\n")
	if err := storage.InstallFromGit(u1, "", "one"); err != nil {
		t.Fatal(err)
	}
	if err := storage.InstallFromGit(u2, "", "two"); err != nil {
		t.Fatal(err)
	}
	writeSkill(t, filepath.Join(u1, "SKILL.md"), "one remote\n")
	if out, err := exec.Command("git", "-C", u1, "commit", "-am", "remote 1").CombinedOutput(); err != nil {
		t.Fatalf("commit u1: %s: %v", out, err)
	}
	m := testModel(home, project, storage)
	press(m, "C")
	if m.dialog == nil || m.dialog.title != "Source updates" || len(m.dialog.options) == 0 || m.dialog.options[0].label != "Update available skills (1)" {
		t.Fatalf("unexpected dialog: %+v", m.dialog)
	}
	if m.updates["one"].State != store.CheckUpdateAvailable || m.updates["two"].State != store.CheckUpToDate {
		t.Fatalf("unexpected check states: %+v", m.updates)
	}
	writeSkill(t, filepath.Join(u2, "SKILL.md"), "two remote\n")
	if out, err := exec.Command("git", "-C", u2, "commit", "-am", "remote 2").CombinedOutput(); err != nil {
		t.Fatalf("commit u2: %s: %v", out, err)
	}
	press(m, "1")
	if m.dialog == nil || m.dialog.title != "Update results" {
		t.Fatalf("expected Update results dialog: %+v", m.dialog)
	}
	if strings.Contains(m.dialog.detail, "two:") {
		t.Fatalf("uncounted skill was targeted: %s", m.dialog.detail)
	}
	oneData, err := os.ReadFile(filepath.Join(storage.Path, "one", "SKILL.md"))
	if err != nil || string(oneData) != "one remote\n" {
		t.Fatalf("one content = %q err=%v", oneData, err)
	}
	twoData, err := os.ReadFile(filepath.Join(storage.Path, "two", "SKILL.md"))
	if err != nil || string(twoData) != "two base\n" {
		t.Fatalf("two should stay untouched, got %q err=%v", twoData, err)
	}
}
func TestDoctorDialogShowsIncompleteRegistryGuidance(t *testing.T) {
	home, project, storage := newTestPaths(t)
	missing := filepath.Join(project, "missing")
	data, err := json.Marshal(map[string]interface{}{"incomplete": true, missing: "guide"})
	if err != nil {
		t.Fatal(err)
	}
	writeSkill(t, filepath.Join(storage.Path, ".lazyskill-links.json"), string(data))
	m := testModel(home, project, storage)
	press(m, "D")
	if m.dialog == nil || !strings.Contains(m.dialog.detail, "Registry verification guide") || !strings.Contains(m.dialog.detail, "[missing]") {
		t.Fatalf("dialog: %+v", m.dialog)
	}
}

func TestInfoTabShowsVersionAndProvenance(t *testing.T) {
	home, project, storage := newTestPaths(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	writeSkill(t, filepath.Join(project, ".agents", "skills", "locked", "SKILL.md"), "---\nname: locked\nversion: 1.2.0\n---\n")
	writeSkill(t, filepath.Join(home, ".agents", "skills", "shared", "SKILL.md"), "---\nname: shared\n---\n")
	writeSkill(t, filepath.Join(home, ".claude", "skills", "plain", "SKILL.md"), "# Plain")
	writeSkill(t, filepath.Join(storage.Path, "stored", "SKILL.md"), "# Stored")
	projectLock := filepath.Join(project, "skills-lock.json")
	writeSkill(t, projectLock, `{"version":2,"skills":{"locked":{"source":"acme/skills","sourceType":"github",`+
		`"sourceUrl":"https://example.test/skills.git","ref":"main","commit":"0123456789abcdef",`+
		`"skillPath":"skills/locked/SKILL.md","computedHash":"stale"}}}`)
	writeSkill(t, filepath.Join(home, ".agents", ".skill-lock.json"),
		`{"version":3,"skills":{"shared":{"source":"acme/shared\nManaged by: forged","sourceType":"github"}}}`)

	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 200, Height: 60})
	// Rendering must not read lockfiles again.
	if err := os.Remove(projectLock); err != nil {
		t.Fatal(err)
	}
	m.tabs = 2
	info := func(name string) []string {
		t.Helper()
		for i, index := range m.matches {
			if m.skills[index].Name == name {
				m.cursor[skillsPane] = i
				return m.previewLines()
			}
		}
		t.Fatalf("skill %q not listed", name)
		return nil
	}
	for name, want := range map[string][]string{
		"locked": {
			"Version: 1.2.0", "Managed by: skills CLI (project)", "Source: acme/skills (github)", "Ref: main",
			"Commit: 0123456", "Skill path: skills/locked/SKILL.md",
			"Lock state: modified (differs from skills-lock.json)", "Source URL: https://example.test/skills.git",
		},
		"shared": {"Managed by: skills CLI (global)", "Source: acme/shared Managed by: forged (github)"},
		"plain":  {"Managed by: local (unmanaged)"},
		"stored": {"Managed by: lazyskill store"},
	} {
		lines := info(name)
		for _, line := range want {
			if !slices.Contains(lines, line) {
				t.Errorf("%s: missing %q in:\n%s", name, line, strings.Join(lines, "\n"))
			}
		}
		if name != "locked" && strings.Contains(strings.Join(lines, "\n"), "Version:") &&
			!strings.Contains(strings.Join(lines, "\n"), "Local version:") {
			t.Errorf("%s: unexpected version line", name)
		}
	}

	writeSkill(t, projectLock, "{broken")
	deliver(m, m.refresh()())
	if lines := strings.Join(info("locked"), "\n"); !strings.Contains(lines, "Lock warning: invalid skills lockfile") ||
		!strings.Contains(lines, "Managed by: local (unmanaged)") {
		t.Fatalf("corrupt lockfile:\n%s", lines)
	}
}

func TestImportInheritsSkillsLockSource(t *testing.T) {
	home, project, storage := newTestPaths(t)
	t.Setenv("XDG_STATE_HOME", "")
	writeSkill(t, filepath.Join(home, ".agents", "skills", "guide", "SKILL.md"), "---\nname: guide\n---\n")
	err := skillslock.UpsertGlobalLockEntries(home, map[string]skillslock.GlobalLockEntry{"guide": {
		Source: "own/repo", SourceType: "github", SkillPath: "skills/guide/SKILL.md",
	}})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.ReadFile(skillslock.GlobalLockPath(home))
	if err != nil {
		t.Fatal(err)
	}
	m := testModel(home, project, storage)
	press(m, "i")
	source, err := storage.Upstream("guide")
	if err != nil || source.URL != "https://github.com/own/repo.git" || source.SkillPath != "skills/guide/SKILL.md" || source.ComputedHash == "" {
		t.Fatalf("source = %+v, %v (status %q)", source, err, m.status)
	}
	if after, err := os.ReadFile(skillslock.GlobalLockPath(home)); err != nil || string(after) != string(lock) {
		t.Fatalf("lockfile changed: %v", err)
	}
}

func gitSkillRepo(t *testing.T, path, content string) (repo string, commit func(content string)) {
	t.Helper()
	repo = filepath.Join(t.TempDir(), "repo")
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
	}
	file := filepath.Join(repo, filepath.FromSlash(path))
	writeSkill(t, file, content)
	git("init")
	git("config", "user.name", "test")
	git("config", "user.email", "test@local")
	git("add", "-A")
	git("commit", "-m", "base")
	return repo, func(content string) {
		writeSkill(t, file, content)
		git("add", "-A")
		git("commit", "-m", "change")
	}
}

type lockedFixture struct {
	home, project, dir, link string
	storage                  *store.Store
	repo, lock               string
	upstream                 func(string)
}

const lockedBase = "---\nname: alpha\n---\nbase\n"

// newLockedFixture lays out a project skill as the skills CLI does: files in
// .agents/skills and a link from the Claude directory.
func newLockedFixture(t *testing.T) lockedFixture {
	t.Helper()
	home, project, storage := newTestPaths(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	f := lockedFixture{home: home, project: project, storage: storage, dir: filepath.Join(project, ".agents", "skills", "alpha")}
	f.repo, f.upstream = gitSkillRepo(t, "skills/alpha/SKILL.md", lockedBase)
	writeSkill(t, filepath.Join(f.dir, "SKILL.md"), lockedBase)
	f.link = filepath.Join(project, ".claude", "skills", "alpha")
	if err := os.MkdirAll(filepath.Dir(f.link), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.dir, f.link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	hash, err := skillslock.ComputeSkillFolderHash(f.dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := skillslock.UpsertLocalLockEntries(project, map[string]skillslock.LocalLockEntry{"alpha": {
		Source: "own/repo", SourceType: "git", SourceURL: f.repo, SkillPath: "skills/alpha/SKILL.md", ComputedHash: hash,
	}}); err != nil {
		t.Fatal(err)
	}
	f.lock = readFile(t, skillslock.LocalLockPath(project))
	return f
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func selectSkillNamed(t *testing.T, m *Model, name string) {
	t.Helper()
	for i, index := range m.matches {
		if m.skills[index].Name == name {
			m.cursor[skillsPane] = i
			m.loadVersions()
			return
		}
	}
	t.Fatalf("skill %q not listed", name)
}

func optionLabels(m *Model) []string {
	var labels []string
	if m.dialog != nil {
		for _, option := range m.dialog.options {
			labels = append(labels, option.label)
		}
	}
	return labels
}

func TestBulkUpdateCoversStoreAndLockfileSkills(t *testing.T) {
	f := newLockedFixture(t)
	one, commitOne := gitSkillRepo(t, "SKILL.md", "one base\n")
	two, commitTwo := gitSkillRepo(t, "SKILL.md", "two base\n")
	for key, repo := range map[string]string{"one": one, "two": two} {
		if err := f.storage.InstallFromGit(repo, "", key); err != nil {
			t.Fatal(err)
		}
	}
	commitOne("one remote\n")
	f.upstream("---\nname: alpha\n---\nremote\n")

	m := testModel(f.home, f.project, f.storage)
	m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
	if len(m.updates) != 0 {
		t.Fatal("startup checked sources")
	}
	deliver(m, m.scan(true)())
	if len(m.updates) != 0 {
		t.Fatal("a periodic scan checked sources")
	}
	press(m, "C")
	labels := optionLabels(m)
	if len(labels) == 0 || labels[0] != "Update available skills (2)" || !strings.Contains(m.dialog.detail, "alpha [skills:project]: update_available") {
		t.Fatalf("check dialog: %+v", m.dialog)
	}
	if got := readFile(t, skillslock.LocalLockPath(f.project)); got != f.lock {
		t.Fatal("check changed the lockfile")
	}
	for _, row := range m.skillRows(80, 20) {
		for name, want := range map[string]bool{"alpha": true, "one": true, "two": false} {
			if strings.Contains(row, name+" [") && strings.Contains(row, "↑") != want {
				t.Errorf("badge of %s: %q", name, row)
			}
		}
	}
	// Changed after the check, so it was not confirmed.
	commitTwo("two remote\n")
	press(m, "1")
	if m.dialog == nil || m.dialog.title != "Update results" || !strings.Contains(m.dialog.detail, "alpha [skills:project]: updated") || strings.Contains(m.dialog.detail, "two") {
		t.Fatalf("results: %+v", m.dialog)
	}
	for path, want := range map[string]string{
		filepath.Join(f.storage.Path, "one", "SKILL.md"): "one remote\n",
		filepath.Join(f.storage.Path, "two", "SKILL.md"): "two base\n",
		filepath.Join(f.link, "SKILL.md"):                "---\nname: alpha\n---\nremote\n",
	} {
		if got := readFile(t, path); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	for key, update := range m.updates {
		if update.State == store.CheckUpdateAvailable {
			t.Errorf("%q is still marked available", key)
		}
	}
}

func TestLockedSkillUpdateOffersAdoptOrOverwrite(t *testing.T) {
	const edited, remote = "---\nname: alpha\n---\nmine\n", "---\nname: alpha\n---\nremote\n"
	options := []string{"Adopt into lazyskill store (keep local edits)", "Overwrite from source (discard local changes)", "Cancel"}
	setup := func(t *testing.T) (lockedFixture, *Model) {
		f := newLockedFixture(t)
		f.upstream(remote)
		writeSkill(t, filepath.Join(f.dir, "SKILL.md"), edited)
		m := testModel(f.home, f.project, f.storage)
		m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
		press(m, "U")
		if !slices.Equal(optionLabels(m), options) || !strings.Contains(m.dialog.detail, "skills-lock.json") {
			t.Fatalf("dialog = %+v (status %q)", m.dialog, m.status)
		}
		return f, m
	}
	t.Run("cancel", func(t *testing.T) {
		f, m := setup(t)
		press(m, "3")
		if m.dialog != nil || readFile(t, filepath.Join(f.dir, "SKILL.md")) != edited {
			t.Fatal("cancel changed the skill")
		}
	})
	t.Run("adopt", func(t *testing.T) {
		f, m := setup(t)
		press(m, "1")
		source, err := f.storage.Upstream("alpha")
		if err != nil || source.URL != f.repo || source.SkillPath != "skills/alpha/SKILL.md" {
			t.Fatalf("source = %+v, %v (status %q)", source, err, m.status)
		}
		if got := readFile(t, filepath.Join(f.storage.Path, "alpha", "SKILL.md")); got != edited {
			t.Fatalf("stored = %q", got)
		}
		if got := readFile(t, filepath.Join(f.link, "SKILL.md")); got != edited {
			t.Fatalf("agent link = %q", got)
		}
		if skill := m.selectedSkill(); skill == nil || !skill.InStore || readFile(t, skillslock.LocalLockPath(f.project)) != f.lock {
			t.Fatalf("skill = %+v", skill)
		}
	})
	t.Run("overwrite", func(t *testing.T) {
		f, m := setup(t)
		press(m, "2")
		if !strings.Contains(m.status, "Updated alpha from source") || m.failed {
			t.Fatalf("status = %q", m.status)
		}
		if got := readFile(t, filepath.Join(f.link, "SKILL.md")); got != remote {
			t.Fatalf("installed = %q", got)
		}
	})
}

func TestLockedSkillUpdateAndActions(t *testing.T) {
	const remote = "---\nname: alpha\n---\nremote\n"
	f := newLockedFixture(t)
	m := testModel(f.home, f.project, f.storage)
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 60})
	press(m, "m")
	labels := strings.Join(optionLabels(m), "\n")
	for _, want := range []string{"Adopt into lazyskill store (i)", "Update in-place from source (U)", "Adopt & share with agents (S)"} {
		if !strings.Contains(labels, want) {
			t.Errorf("missing %q in:\n%s", want, labels)
		}
	}
	if strings.Contains(labels, "Import & share") {
		t.Errorf("generic import label for a locked skill:\n%s", labels)
	}
	special(m, tea.KeyEsc)

	press(m, "U")
	if m.dialog != nil || !strings.Contains(m.status, "alpha is already up to date") {
		t.Fatalf("status = %q, dialog = %+v", m.status, m.dialog)
	}

	compare := "https://github.com/own/repo/compare/" + strings.Repeat("a", 40) + "..." + strings.Repeat("b", 40)
	m.Update(checkUpdatesResult{results: []store.UpstreamCheckResult{{
		Key: "alpha", ManagedBy: store.ManagedBySkillsProject, LockScope: agents.Project, State: store.CheckUpdateAvailable,
		CurrentCommit: strings.Repeat("a", 40), RemoteCommit: strings.Repeat("b", 40), CompareURL: compare,
	}}})
	m.dialog = nil
	m.tabs = 2
	lines := m.previewLines()
	for _, want := range []string{"Update available (aaaaaaa → bbbbbbb)", "Compare: " + compare, "Press U to update from source"} {
		if !slices.Contains(lines, want) {
			t.Errorf("missing %q in:\n%s", want, strings.Join(lines, "\n"))
		}
	}

	// Edited after the last scan: the update still refuses and asks.
	f.upstream(remote)
	writeSkill(t, filepath.Join(f.dir, "SKILL.md"), "---\nname: alpha\n---\nmine\n")
	press(m, "U")
	if len(optionLabels(m)) != 3 || readFile(t, filepath.Join(f.dir, "SKILL.md")) != "---\nname: alpha\n---\nmine\n" {
		t.Fatalf("stale scan: status = %q, dialog = %+v", m.status, m.dialog)
	}
}

// hubPaths isolates the home, project, and store of an Install Hub test.
func hubPaths(t *testing.T) (home, project string, storage *store.Store) {
	t.Helper()
	home, project, storage = newTestPaths(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	return home, project, storage
}

// hubStub serves skills.sh searches and a well-known index of alpha and beta.
// replies maps a query to its hits; "{stub}" in a source is the stub address.
func hubStub(t *testing.T, replies map[string][]store.SearchHit) (address string, queries func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/search":
			query := r.URL.Query().Get("q")
			mu.Lock()
			seen = append(seen, query+"|"+r.URL.Query().Get("owner"))
			mu.Unlock()
			if query == "boom" {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			hits := []store.SearchHit{}
			for _, hit := range replies[query] {
				hit.Source = strings.ReplaceAll(hit.Source, "{stub}", server.URL)
				hits = append(hits, hit)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"skills": hits})
		case "/.well-known/agent-skills/index.json":
			fmt.Fprint(w, `{"skills":[{"name":"alpha","description":"First","files":["SKILL.md"]},`+
				`{"name":"beta","description":"Second","files":["SKILL.md"]}]}`)
		case "/.well-known/agent-skills/alpha/SKILL.md":
			fmt.Fprint(w, "---\nname: alpha\ndescription: First\n---\nalpha body\n")
		case "/.well-known/agent-skills/beta/SKILL.md":
			fmt.Fprint(w, "---\nname: beta\ndescription: Second\n---\nbeta body\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("SKILLS_API_URL", server.URL)
	return server.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// hubRepo commits the named skills beneath skills/ of a new local repository.
func hubRepo(t *testing.T, names ...string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("uses a local Git repository")
	}
	repo := filepath.Join(t.TempDir(), "repo")
	for _, name := range names {
		writeSkill(t, filepath.Join(repo, "skills", name, "SKILL.md"), hubBody(name))
	}
	for _, args := range [][]string{{"init"}, {"add", "-A"}, {"-c", "user.name=test", "-c", "user.email=test@local", "commit", "-m", "base"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
	}
	return repo
}

func hubBody(name string) string {
	return "---\nname: " + name + "\ndescription: The " + name + " skill\n---\n" + name + " body\n"
}

// choose runs the option of the open dialog whose label contains text.
func choose(t *testing.T, m *Model, text string) {
	t.Helper()
	for i, label := range optionLabels(m) {
		if strings.Contains(label, text) {
			m.dialog.selected = i
			special(m, tea.KeyEnter)
			return
		}
	}
	t.Fatalf("no option %q in %+v (status %q)", text, m.dialog, m.status)
}

func wantDialog(t *testing.T, m *Model, title string) {
	t.Helper()
	if m.dialog == nil || !strings.Contains(m.dialog.title, title) {
		t.Fatalf("want dialog %q, got %+v (status %q)", title, m.dialog, m.status)
	}
}

// openSource walks the hub from I to the given source.
func openSource(t *testing.T, m *Model, source string) {
	t.Helper()
	press(m, "I")
	choose(t, m, "Install from URL")
	press(m, source)
	special(m, tea.KeyEnter)
}

// submitSearch types a query into the hub search box and runs it.
func submitSearch(t *testing.T, m *Model, query string) {
	t.Helper()
	wantDialog(t, m, "Search skills.sh")
	special(m, tea.KeyCtrlU)
	press(m, query)
	special(m, tea.KeyEnter)
}

func listed(m *Model, name string) bool {
	return slices.ContainsFunc(m.skills, func(skill agents.Skill) bool { return skill.Name == name })
}

func TestHubOpenAndHelp(t *testing.T) {
	home, project, storage := hubPaths(t)
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	press(m, "I")
	wantDialog(t, m, "Install Hub")
	for _, want := range []string{"Search skills.sh", "Install from URL, owner/repo, or path"} {
		if !strings.Contains(m.View(), want) {
			t.Errorf("hub view lacks %q:\n%s", want, m.View())
		}
	}
	special(m, tea.KeyEsc)
	if m.dialog != nil {
		t.Fatalf("Esc left %+v", m.dialog)
	}
	press(m, "m")
	choose(t, m, "Install Hub")
	wantDialog(t, m, "Install Hub")
	special(m, tea.KeyEsc)

	press(m, "?")
	var seen strings.Builder
	for range 4 {
		seen.WriteString(m.View())
		special(m, tea.KeyPgDown)
	}
	for _, want := range []string{"Install Hub: skills.sh search", "lazyskill store or skills lockfile", "Adopt into the store, or Overwrite", "Kg / Kp skills lockfile"} {
		if !strings.Contains(seen.String(), want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

func TestHubSearch(t *testing.T) {
	home, project, storage := hubPaths(t)
	_, queries := hubStub(t, map[string][]store.SearchHit{
		"red": {{ID: "a", Name: "\x1b[31mred\x1b[0m\u202e-skill\n", Source: "own/repo", Installs: 1234}},
	})
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	press(m, "I")
	choose(t, m, "Search skills.sh")

	submitSearch(t, m, "red owner:Acme")
	wantDialog(t, m, "skills.sh results (1)")
	if got := queries(); !slices.Equal(got, []string{"red|acme"}) {
		t.Fatalf("queries = %q", got)
	}
	view := m.View()
	for _, want := range []string{"red-skill · own/repo", "1234 installs", "owner acme"} {
		if !strings.Contains(view, want) {
			t.Errorf("results lack %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "\x1b[31mred") || strings.ContainsRune(view, '\u202e') {
		t.Error("remote text was not sanitized")
	}
	special(m, tea.KeyEsc)
	wantDialog(t, m, "Search skills.sh")
	if m.dialog.text != "red owner:Acme" {
		t.Errorf("query was not kept: %q", m.dialog.text)
	}

	submitSearch(t, m, "nothing")
	wantDialog(t, m, "No skills found")
	choose(t, m, "Edit search")

	submitSearch(t, m, "boom")
	wantDialog(t, m, "Search failed")
	if !m.failed || !strings.Contains(m.dialog.detail, "HTTP 500") {
		t.Fatalf("error = %q", m.dialog.detail)
	}
	choose(t, m, "Back")

	submitSearch(t, m, "owner:")
	wantDialog(t, m, "Search failed")
	choose(t, m, "Back")

	// A canceled search closes at once and its late result is ignored.
	special(m, tea.KeyCtrlU)
	press(m, "red")
	_, pending := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	wantDialog(t, m, "Searching skills.sh")
	special(m, tea.KeyEnter)
	wantDialog(t, m, "Searching skills.sh")
	special(m, tea.KeyEsc)
	deliver(m, pending())
	wantDialog(t, m, "Search skills.sh")
	special(m, tea.KeyEsc)
	wantDialog(t, m, "Install Hub")
	special(m, tea.KeyEsc)
	if m.dialog != nil || m.busy != "" {
		t.Fatalf("left dialog %+v, busy %q", m.dialog, m.busy)
	}
}

func TestHubSearchInstall(t *testing.T) {
	home, project, storage := hubPaths(t)
	local := t.TempDir()
	writeSkill(t, filepath.Join(local, "SKILL.md"), hubBody("local"))
	hubStub(t, map[string][]store.SearchHit{
		"beta":  {{ID: "b", Name: "beta", Source: "{stub}", Installs: 1}},
		"local": {{ID: "l", Name: "local", Source: local}},
	})
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	press(m, "I")
	choose(t, m, "Search skills.sh")

	// A search server cannot point the hub at a local directory.
	submitSearch(t, m, "local")
	special(m, tea.KeyEnter)
	wantDialog(t, m, "Read source failed")
	if !strings.Contains(m.dialog.detail, "local directory") {
		t.Fatalf("error = %q", m.dialog.detail)
	}
	choose(t, m, "Back")
	special(m, tea.KeyEsc)

	submitSearch(t, m, "beta")
	special(m, tea.KeyEnter)
	wantDialog(t, m, "Select skills")
	if m.dialog.selected != 1 || !slices.Equal(m.dialog.marks, []bool{false, true}) {
		t.Fatalf("searched skill not preselected: %d %v", m.dialog.selected, m.dialog.marks)
	}
	special(m, tea.KeyEnter)
	wantDialog(t, m, "Install destination")
	choose(t, m, "lazyskill Git store")
	if m.dialog != nil || m.busy != "" || m.failed {
		t.Fatalf("install: dialog %+v, busy %q, status %q", m.dialog, m.busy, m.status)
	}
	if got := readFile(t, filepath.Join(storage.Path, "beta", "SKILL.md")); !strings.Contains(got, "beta body") {
		t.Fatalf("stored = %q", got)
	}
	if skill := m.selectedSkill(); skill == nil || skill.Name != "beta" || !skill.InStore || listed(m, "alpha") {
		t.Fatalf("selected = %+v", skill)
	}
}

func TestHubPickStore(t *testing.T) {
	repo := hubRepo(t, "alpha", "beta", "gamma")
	home, project, storage := hubPaths(t)
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	openSource(t, m, repo)
	wantDialog(t, m, "Select skills")
	press(m, "a")
	if !slices.Equal(m.dialog.marks, []bool{true, true, true}) {
		t.Fatalf("a did not check all: %v", m.dialog.marks)
	}
	press(m, "a", " ", "j", "j", " ")
	if view := m.View(); !strings.Contains(view, "[x] alpha") || !strings.Contains(view, "[ ] beta") || !strings.Contains(view, "[x] gamma") {
		t.Fatalf("checklist:\n%s", view)
	}
	special(m, tea.KeyEnter)
	wantDialog(t, m, "Install destination")
	if labels := strings.Join(optionLabels(m), "\n"); strings.Contains(labels, "custom key") {
		t.Fatalf("custom key offered for several skills:\n%s", labels)
	}
	choose(t, m, "lazyskill Git store")
	if m.dialog != nil || !strings.Contains(m.status, "Installed alpha, gamma") {
		t.Fatalf("status = %q, dialog = %+v", m.status, m.dialog)
	}
	if skill := m.selectedSkill(); skill == nil || skill.Name != "alpha" || !listed(m, "gamma") || listed(m, "beta") {
		t.Fatalf("selected = %+v of %+v", skill, m.skills)
	}
	rows := strings.Join(m.skillRows(60, 10), "\n")
	if !strings.Contains(rows, "alpha [S]") || !strings.Contains(rows, "gamma [S]") {
		t.Fatalf("rows:\n%s", rows)
	}

	// The store never overwrites a key.
	openSource(t, m, repo)
	press(m, "1")
	special(m, tea.KeyEnter)
	choose(t, m, "lazyskill Git store")
	wantDialog(t, m, "Install failed")
	if !strings.Contains(m.dialog.detail, "already exists") || m.busy != "" {
		t.Fatalf("detail = %q, busy %q", m.dialog.detail, m.busy)
	}
	choose(t, m, "Back")
	wantDialog(t, m, "Install destination")
	choose(t, m, "custom key")
	special(m, tea.KeyCtrlU)
	press(m, "second")
	special(m, tea.KeyEnter)
	if skill := m.selectedSkill(); m.dialog != nil || skill == nil || storeKey(skill) != "second" {
		t.Fatalf("selected = %+v (status %q)", skill, m.status)
	}
}

func TestHubLockfile(t *testing.T) {
	for _, scope := range []string{agents.Global, agents.Project} {
		t.Run(scope, func(t *testing.T) {
			repo := hubRepo(t, "alpha", "beta")
			home, project, storage := hubPaths(t)
			base, lockfile, managed, badge := home, skillslock.GlobalLockPath(home), store.ManagedBySkillsGlobal, "Kg"
			if scope == agents.Project {
				base, lockfile, managed, badge = project, skillslock.LocalLockPath(project), store.ManagedBySkillsProject, "Kp"
			}
			m := testModel(home, project, storage)
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
			install := func() {
				openSource(t, m, repo)
				press(m, "2")
				special(m, tea.KeyEnter)
				choose(t, m, "skills lockfile · "+scope)
				wantDialog(t, m, "Target agents")
				choose(t, m, "Only Claude Code")
			}

			install()
			installed := filepath.Join(base, ".agents", "skills", "beta", "SKILL.md")
			if m.busy != "" || m.failed || !strings.Contains(m.status, "Installed beta [skills:"+scope+"]") {
				t.Fatalf("status = %q, busy %q, dialog %+v", m.status, m.busy, m.dialog)
			}
			m.dialog = nil // Without link support the results list a copy.
			if readFile(t, installed) != hubBody("beta") || !strings.Contains(readFile(t, lockfile), `"beta"`) {
				t.Fatal("canonical directory or lockfile not written")
			}
			if got := readFile(t, filepath.Join(base, ".claude", "skills", "beta", "SKILL.md")); got != hubBody("beta") {
				t.Fatalf("agent entry = %q", got)
			}
			skill := m.selectedSkill()
			if skill == nil || skill.Name != "beta" || m.provenance[skill.Identity()].ManagedBy != managed {
				t.Fatalf("selected = %+v", skill)
			}
			if rows := strings.Join(m.skillRows(60, 10), "\n"); !strings.Contains(rows, badge+"]") {
				t.Fatalf("no %s badge:\n%s", badge, rows)
			}
			if _, err := os.Stat(storage.Path); !os.IsNotExist(err) {
				t.Fatalf("lockfile install touched the store: %v", err)
			}

			const edited = "---\nname: beta\n---\nmine\n"
			writeSkill(t, installed, edited)
			lock := readFile(t, lockfile)
			install()
			wantDialog(t, m, "Skill already exists")
			if !strings.Contains(m.dialog.detail, "skill already exists") || m.busy != "" {
				t.Fatalf("detail = %q, busy %q", m.dialog.detail, m.busy)
			}
			// The highlighted option keeps the existing skill.
			special(m, tea.KeyEnter)
			if m.dialog != nil || readFile(t, installed) != edited || readFile(t, lockfile) != lock {
				t.Fatalf("cancel changed the skill: %+v", m.dialog)
			}
			install()
			choose(t, m, "Force / Replace")
			if m.failed || readFile(t, installed) != hubBody("beta") {
				t.Fatalf("replace: %q (status %q)", readFile(t, installed), m.status)
			}
		})
	}
}

func TestHubBackAndCancel(t *testing.T) {
	repo := hubRepo(t, "alpha", "beta")
	home, project, storage := hubPaths(t)
	m := testModel(home, project, storage)
	m.Update(tea.WindowSizeMsg{Width: 44, Height: 14})

	openSource(t, m, "one two three")
	wantDialog(t, m, "Install failed")
	special(m, tea.KeyEsc)
	wantDialog(t, m, "Install from source")
	special(m, tea.KeyCtrlU)
	press(m, repo)
	special(m, tea.KeyEnter)
	press(m, "2")
	special(m, tea.KeyEnter)
	choose(t, m, "skills lockfile · project")
	wantDialog(t, m, "Target agents")
	// The longest list stays usable at the smallest size.
	for range 20 {
		press(m, "j")
	}
	if view := m.View(); !strings.Contains(view, "Only Pi") || lipgloss.Height(view) != 14 {
		t.Fatalf("agents view:\n%s", view)
	}
	special(m, tea.KeyEsc)
	wantDialog(t, m, "Install destination")
	before := m.View()
	special(m, tea.KeyPgDown)
	press(m, "J")
	if m.View() == before {
		t.Fatal("destination details did not scroll")
	}

	// Canceling an install waits for the installer and reports what happened.
	m.dialog.selected = 0
	_, pending := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	wantDialog(t, m, "Installing")
	if _, quit := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC}); quit != nil {
		t.Fatal("quit during an install")
	}
	special(m, tea.KeyEsc)
	wantDialog(t, m, "Installing")
	deliver(m, pending())
	wantDialog(t, m, "Install destination")
	if m.busy != "" || m.status != "Install canceled" {
		t.Fatalf("busy %q, status %q", m.busy, m.status)
	}
	if entries, err := os.ReadDir(storage.Path); err == nil && len(entries) != 0 {
		t.Fatalf("canceled install wrote %v", entries)
	}

	special(m, tea.KeyEsc)
	wantDialog(t, m, "Select skills")
	if !slices.Equal(m.dialog.marks, []bool{false, true}) {
		t.Fatalf("marks lost: %v", m.dialog.marks)
	}
	special(m, tea.KeyEsc)
	wantDialog(t, m, "Install from source")
	if m.dialog.text != repo {
		t.Fatalf("source lost: %q", m.dialog.text)
	}
	special(m, tea.KeyEsc)
	wantDialog(t, m, "Install Hub")
	special(m, tea.KeyEsc)
	if m.dialog != nil || m.busy != "" || listed(m, "beta") {
		t.Fatalf("left dialog %+v, busy %q", m.dialog, m.busy)
	}
}

func TestHubSingleSkill(t *testing.T) {
	repo := hubRepo(t, "solo")
	home, project, storage := hubPaths(t)
	m := testModel(home, project, storage)
	openSource(t, m, repo)
	// One skill needs no picker, and keeps the key the CLI would give it.
	wantDialog(t, m, "Install destination")
	choose(t, m, "lazyskill Git store")
	if skill := m.selectedSkill(); skill == nil || storeKey(skill) != "solo" {
		t.Fatalf("selected = %+v (status %q)", skill, m.status)
	}
}

func TestWellKnownUpdateFromTUI(t *testing.T) {
	var (
		mu      sync.Mutex
		body    []byte
		digest  string
		publish = func(text string) {
			doc := "---\nname: alpha\ndescription: Well-known skill\n---\n" + text + "\n"
			sum := sha256.Sum256([]byte(doc))
			mu.Lock()
			body = []byte(doc)
			digest = "sha256:" + hex.EncodeToString(sum[:])
			mu.Unlock()
		}
	)
	publish("v1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		currentBody := body
		currentDigest := digest
		mu.Unlock()
		switch r.URL.Path {
		case "/.well-known/agent-skills/index.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"$schema": "https://schemas.agentskills.io/discovery/0.2.0/schema.json",
				"skills": []map[string]any{{
					"name":        "alpha",
					"description": "Well-known skill",
					"type":        "skill-md",
					"url":         "/skills/alpha.md",
					"digest":      currentDigest,
				}},
			})
		case "/skills/alpha.md":
			_, _ = w.Write(currentBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	t.Run("project lockfile U and Adopt or Overwrite", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", "")
		publish("v1")
		home, project, storage := hubPaths(t)
		results, err := store.InstallToSkillsLock(context.Background(), server.URL, store.SkillsInstallOptions{
			Home: home, Project: project, Scope: agents.Project, Agents: []string{"agents"},
		})
		if err != nil || len(results) != 1 {
			t.Fatalf("InstallToSkillsLock = %+v, %v", results, err)
		}

		m := testModel(home, project, storage)
		m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
		if len(m.skills) == 0 {
			t.Fatal("expected scanned skill")
		}
		press(m, "]")
		press(m, "]")
		info := strings.Join(m.previewLines(), "\n")
		if !strings.Contains(info, "Press U to update from source") {
			t.Fatalf("Info tab lacks update hint:\n%s", info)
		}

		press(m, "m")
		labels := strings.Join(optionLabels(m), "\n")
		if !strings.Contains(labels, "Update in-place from source (U)") {
			t.Fatalf("actions menu missing well-known update:\n%s", labels)
		}
		special(m, tea.KeyEsc)

		publish("v2")
		press(m, "U")
		if m.failed || m.status != "Updated alpha from source" || m.dialog != nil {
			t.Fatalf("status=%q failed=%t dialog=%+v", m.status, m.failed, m.dialog)
		}
		if got := readFile(t, filepath.Join(results[0].Path, "SKILL.md")); !strings.Contains(got, "v2") {
			t.Fatalf("updated SKILL.md = %q", got)
		}

		press(m, "U")
		if m.failed || m.status != "alpha is already up to date" || m.dialog != nil {
			t.Fatalf("repeat status=%q failed=%t dialog=%+v", m.status, m.failed, m.dialog)
		}

		writeSkill(t, filepath.Join(results[0].Path, "SKILL.md"), "---\nname: alpha\n---\nlocal edit\n")
		publish("v3")
		press(m, "r")
		press(m, "U")
		wantDialog(t, m, "Local changes")
		if opts := optionLabels(m); !slices.Contains(opts, "Adopt into lazyskill store (keep local edits)") ||
			!slices.Contains(opts, "Overwrite from source (discard local changes)") {
			t.Fatalf("unexpected dialog options: %v", opts)
		}
		choose(t, m, "Overwrite from source")
		if m.failed || m.status != "Updated alpha from source" {
			t.Fatalf("overwrite status=%q failed=%t", m.status, m.failed)
		}
		if got := readFile(t, filepath.Join(results[0].Path, "SKILL.md")); !strings.Contains(got, "v3") {
			t.Fatalf("overwritten SKILL.md = %q", got)
		}
	})

	t.Run("global lockfile U", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", "")
		publish("v1")
		home, project, storage := hubPaths(t)
		results, err := store.InstallToSkillsLock(context.Background(), server.URL, store.SkillsInstallOptions{
			Home: home, Project: project, Scope: agents.Global, Agents: []string{"agents"},
		})
		if err != nil || len(results) != 1 {
			t.Fatalf("InstallToSkillsLock = %+v, %v", results, err)
		}

		m := testModel(home, project, storage)
		m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
		publish("v2")
		press(m, "U")
		if m.failed || m.status != "Updated alpha from source" || m.dialog != nil {
			t.Fatalf("status=%q failed=%t dialog=%+v", m.status, m.failed, m.dialog)
		}
		if got := readFile(t, filepath.Join(results[0].Path, "SKILL.md")); !strings.Contains(got, "v2") {
			t.Fatalf("updated global SKILL.md = %q", got)
		}
	})

	t.Run("stored well-known info tab and U", func(t *testing.T) {
		publish("v1")
		home, project, storage := hubPaths(t)
		if _, err := storage.InstallFromSource(server.URL, store.InstallOptions{}); err != nil {
			t.Fatal(err)
		}

		m := testModel(home, project, storage)
		m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
		press(m, "]")
		press(m, "]")
		info := strings.Join(m.previewLines(), "\n")
		if !strings.Contains(info, "Source: well-known (sha256:") || strings.Contains(info, "Source: Git") {
			t.Fatalf("unexpected stored well-known Info tab:\n%s", info)
		}

		publish("v2")
		press(m, "U")
		if m.failed || m.status != "Updated alpha from source" || m.dialog != nil {
			t.Fatalf("status=%q failed=%t dialog=%+v", m.status, m.failed, m.dialog)
		}
		if got := readFile(t, filepath.Join(storage.Path, "alpha", "SKILL.md")); !strings.Contains(got, "v2") {
			t.Fatalf("updated stored SKILL.md = %q", got)
		}
	})
}
