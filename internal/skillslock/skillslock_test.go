package skillslock

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	emptyHash  = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	singleHash = "93c36952d8843b33e68ae970ebabcc03e1687c9bb0dd1ecaf357060318952f55"
	nestedHash = "b22c4d22aa319d2924312fa18fcbfedc88fa89c74dbd8f298c683e1caf7b7f24"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func folderHash(t *testing.T, dir, rootLimit string) string {
	t.Helper()
	hash, err := ComputeSkillFolderHash(dir, rootLimit)
	if err != nil {
		t.Fatalf("ComputeSkillFolderHash(%q): %v", dir, err)
	}
	return hash
}

func hashOf(files map[string]string) string {
	var list []HashedFile
	for path, content := range files {
		list = append(list, HashedFile{Path: path, Content: []byte(content)})
	}
	return HashSkillFiles(list)
}

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestOfficialHashVectors(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"empty folder", map[string]string{}, emptyHash},
		{"single file", map[string]string{"SKILL.md": "# hi\n"}, singleHash},
		{"nested files", map[string]string{"SKILL.md": "a\n", "docs/b.md": "b\n"}, nestedHash},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeTree(t, dir, tt.files)
			if got := folderHash(t, dir, ""); got != tt.want {
				t.Errorf("folder hash = %s, want %s", got, tt.want)
			}
			if got := hashOf(tt.files); got != tt.want {
				t.Errorf("HashSkillFiles = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestHashSkillFilesNormalizesPathsAndKeepsInput(t *testing.T) {
	files := []HashedFile{
		{Path: `docs\b.md`, Content: []byte("b\r\n")},
		{Path: "SKILL.md", Content: []byte("a\r\n")},
	}
	if got := HashSkillFiles(files); got != nestedHash {
		t.Errorf("hash = %s, want %s", got, nestedHash)
	}
	if files[0].Path != `docs\b.md` || string(files[1].Content) != "a\r\n" {
		t.Errorf("input was mutated: %q", files)
	}
}

func TestNormalizeLineEndings(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"crlf text", "a\r\nb\r\n", "a\nb\n"},
		{"lf text", "a\nb\n", "a\nb\n"},
		{"lone cr", "a\rb", "a\rb"},
		{"binary with nul", "a\r\n\x00b\r\n", "a\r\n\x00b\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeLineEndings([]byte(tt.in)); string(got) != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestIsExcludedPath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"metadata.json", true},
		{"docs/metadata.json", true},
		{".git/config", true},
		{`lib\__pycache__\a.pyc`, true},
		{"__pypackages__/x", true},
		{".git", false},
		{"__pycache__", false},
		{"SKILL.md", false},
		{"docs/metadata.json.bak", false},
	}
	for _, tt := range tests {
		if got := IsExcludedPath(tt.path); got != tt.want {
			t.Errorf("IsExcludedPath(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestFolderHashSkipsExcludedEntries(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"SKILL.md":             "a\n",
		"docs/b.md":            "b\n",
		"metadata.json":        "{}",
		"docs/metadata.json":   "{}",
		".git/HEAD":            "ref",
		"__pycache__/x.pyc":    "x",
		"__pypackages__/y":     "y",
		"docs/__pycache__/z.c": "z",
	})
	if got := folderHash(t, dir, ""); got != nestedHash {
		t.Errorf("hash = %s, want %s", got, nestedHash)
	}
}

func TestFolderHashErrorsOnMissingDir(t *testing.T) {
	if _, err := ComputeSkillFolderHash(filepath.Join(t.TempDir(), "nope"), ""); err == nil {
		t.Fatal("expected an error")
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestFolderHashSymlinks(t *testing.T) {
	base := t.TempDir()
	skill := filepath.Join(base, "repo", "skill")
	writeTree(t, base, map[string]string{
		"repo/skill/SKILL.md":   "a\n",
		"repo/shared/b.md":      "b\n",
		"repo/skill/.git/HEAD":  "ref",
		"outside/secret.txt":    "secret",
		"repo/skill/real/c.txt": "c",
	})
	symlink(t, filepath.Join("..", "..", "shared", "b.md"), filepathWithDir(t, skill, "docs", "b.md"))
	symlink(t, "SKILL.md", filepath.Join(skill, "alias.md"))
	symlink(t, "real", filepath.Join(skill, "linkdir"))
	symlink(t, ".", filepath.Join(skill, "self"))
	symlink(t, "nowhere", filepath.Join(skill, "broken"))
	symlink(t, filepath.Join(base, "outside"), filepath.Join(skill, "escape"))
	symlink(t, filepath.Join(".git", "HEAD"), filepath.Join(skill, "head"))
	symlink(t, "loop-b", filepath.Join(skill, "loop-a"))
	symlink(t, "loop-a", filepath.Join(skill, "loop-b"))

	own := map[string]string{"SKILL.md": "a\n", "alias.md": "a\n", "real/c.txt": "c", "linkdir/c.txt": "c"}
	if got, want := folderHash(t, skill, ""), hashOf(own); got != want {
		t.Errorf("default root limit: hash = %s, want %s", got, want)
	}

	own["docs/b.md"] = "b\n"
	if got, want := folderHash(t, skill, filepath.Join(base, "repo")), hashOf(own); got != want {
		t.Errorf("repo root limit: hash = %s, want %s", got, want)
	}
}

func filepathWithDir(t *testing.T, parts ...string) string {
	t.Helper()
	path := filepath.Join(parts...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func junction(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("junctions are Windows only")
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("junctions unavailable: %v: %s", err, out)
	}
}

func TestFolderHashJunctions(t *testing.T) {
	base := t.TempDir()
	skill := filepath.Join(base, "skill")
	writeTree(t, base, map[string]string{
		"skill/SKILL.md":     "a\n",
		"skill/real/c.txt":   "c",
		"outside/secret.txt": "secret",
	})
	junction(t, filepath.Join(skill, "real"), filepath.Join(skill, "linkdir"))
	junction(t, skill, filepath.Join(skill, "self"))
	junction(t, filepath.Join(base, "outside"), filepath.Join(skill, "escape"))
	installed := filepath.Join(base, "installed")
	junction(t, skill, installed)

	want := hashOf(map[string]string{"SKILL.md": "a\n", "real/c.txt": "c", "linkdir/c.txt": "c"})
	for _, dir := range []string{skill, installed} {
		if got := folderHash(t, dir, ""); got != want {
			t.Errorf("hash of %s = %s, want %s", dir, got, want)
		}
	}
}

func TestComputeSkillFileHash(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"SKILL.md": "# hi\r\n", "other.txt": "ignored"})
	for _, name := range []string{"", "SKILL.md"} {
		got, err := ComputeSkillFileHash(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		if got != singleHash {
			t.Errorf("ComputeSkillFileHash(%q) = %s, want %s", name, got, singleHash)
		}
	}
	if _, err := ComputeSkillFileHash(dir, filepath.Join("..", "x")); err == nil {
		t.Error("expected an error for a path leaving the skill folder")
	}
}

func TestSanitizeName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"My Skill", "my-skill"},
		{"a/b\\c", "a-b-c"},
		{"../../etc/passwd", "etc-passwd"},
		{"..hidden--", "hidden"},
		{"snake_case.v2", "snake_case.v2"},
		{"..", "unnamed-skill"},
		{"", "unnamed-skill"},
		{"代码 审查", "代码-审查"},
		{strings.Repeat("a", 300), strings.Repeat("a", 255)},
	}
	for _, tt := range tests {
		if got := SanitizeName(tt.in); got != tt.want {
			t.Errorf("SanitizeName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestPaths(t *testing.T) {
	home, state, project := t.TempDir(), t.TempDir(), t.TempDir()

	t.Setenv("XDG_STATE_HOME", "")
	if got, want := GlobalLockPath(home), filepath.Join(home, ".agents", ".skill-lock.json"); got != want {
		t.Errorf("GlobalLockPath = %s, want %s", got, want)
	}
	t.Setenv("XDG_STATE_HOME", state)
	if got, want := GlobalLockPath(home), filepath.Join(state, "skills", ".skill-lock.json"); got != want {
		t.Errorf("GlobalLockPath = %s, want %s", got, want)
	}
	if got, want := LocalLockPath(project), filepath.Join(project, "skills-lock.json"); got != want {
		t.Errorf("LocalLockPath = %s, want %s", got, want)
	}
	if got, want := InstalledSkillDir(project, "My Skill"), filepath.Join(project, ".agents", "skills", "my-skill"); got != want {
		t.Errorf("InstalledSkillDir = %s, want %s", got, want)
	}
}

func TestReadMissingLocksCreatesNothing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	home, project := t.TempDir(), t.TempDir()

	global, err := ReadGlobalLock(home)
	if err != nil || global.Version != 3 || global.Skills == nil || len(global.Skills) != 0 {
		t.Errorf("global = %+v, err = %v", global, err)
	}
	local, err := ReadLocalLock(project)
	if err != nil || local.Version != 2 || local.Skills == nil || len(local.Skills) != 0 {
		t.Errorf("local = %+v, err = %v", local, err)
	}
	if removed, err := RemoveGlobalLockEntry(home, "x"); removed || err != nil {
		t.Errorf("RemoveGlobalLockEntry = %v, %v", removed, err)
	}
	if removed, err := RemoveLocalLockEntry(project, "x"); removed || err != nil {
		t.Errorf("RemoveLocalLockEntry = %v, %v", removed, err)
	}
	for _, dir := range []string{home, project} {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Errorf("%s is not empty: %v %v", dir, entries, err)
		}
	}
}

func TestCorruptLocksAreRejectedAndKept(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	contents := map[string]string{
		"not json":           "{",
		"array":              "[]",
		"null":               "null",
		"missing version":    `{"skills":{}}`,
		"string version":     `{"version":"3","skills":{}}`,
		"null version":       `{"version":null,"skills":{}}`,
		"missing skills":     `{"version":3}`,
		"null skills":        `{"version":3,"skills":null}`,
		"array skills":       `{"version":3,"skills":[]}`,
		"non-object entry":   `{"version":2,"skills":{"a":1}}`,
		"trailing garbage":   `{"version":2,"skills":{}} x`,
		"fractional version": `{"version":2.5,"skills":{}}`,
	}
	for name, content := range contents {
		t.Run(name, func(t *testing.T) {
			home, project := t.TempDir(), t.TempDir()
			writeTree(t, home, map[string]string{".agents/.skill-lock.json": content})
			writeTree(t, project, map[string]string{"skills-lock.json": content})

			if _, err := ReadGlobalLock(home); !errors.Is(err, ErrInvalidLock) {
				t.Errorf("global read error = %v", err)
			}
			if _, err := ReadLocalLock(project); !errors.Is(err, ErrInvalidLock) {
				t.Errorf("local read error = %v", err)
			}
			if err := UpsertGlobalLockEntries(home, map[string]GlobalLockEntry{"a": {}}); err == nil {
				t.Error("global upsert must fail")
			}
			if err := UpsertLocalLockEntries(project, map[string]LocalLockEntry{"a": {}}); err == nil {
				t.Error("local upsert must fail")
			}
			if got := readString(t, GlobalLockPath(home)); got != content {
				t.Errorf("global lock changed to %q", got)
			}
			if got := readString(t, LocalLockPath(project)); got != content {
				t.Errorf("local lock changed to %q", got)
			}
		})
	}
}

func TestUnsupportedLocalVersion(t *testing.T) {
	project := t.TempDir()
	writeTree(t, project, map[string]string{"skills-lock.json": `{"version":3,"skills":{}}`})
	_, err := ReadLocalLock(project)
	if !errors.Is(err, ErrInvalidLock) || !strings.Contains(err.Error(), "unsupported lock version 3") {
		t.Fatalf("err = %v", err)
	}
}

// assertUntouched runs fn and verifies that path keeps its bytes and mtime.
func assertUntouched(t *testing.T, path string, fn func()) {
	t.Helper()
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	before := readString(t, path)
	fn()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(old) || readString(t, path) != before {
		t.Errorf("%s was modified by a read", path)
	}
}

func TestReadGlobalLockUpgradesPreV3InMemory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	home := t.TempDir()
	writeTree(t, home, map[string]string{".agents/.skill-lock.json": `{"version":2,"skills":{
		"a":{"source":"o/r","sourceType":"github","sourceUrl":"u","contentHash":"old","installedAt":"t1","updatedAt":"t2"},
		"b":{"source":"o/r","sourceType":"github","sourceUrl":"u","skillFolderHash":7}}}`})

	assertUntouched(t, GlobalLockPath(home), func() {
		lock, err := ReadGlobalLock(home)
		if err != nil {
			t.Fatal(err)
		}
		if lock.Version != 3 || lock.Skills["a"].SkillFolderHash != "" || lock.Skills["b"].SkillFolderHash != "" {
			t.Errorf("lock = %+v", lock)
		}
		if _, ok := lock.Skills["a"].Extra["contentHash"]; ok {
			t.Error("legacy contentHash was kept")
		}
		if lock.Skills["a"].InstalledAt != "t1" {
			t.Errorf("installedAt = %q", lock.Skills["a"].InstalledAt)
		}
	})
}

func TestUpsertAndRemoveGlobalEntries(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	home := t.TempDir()
	writeTree(t, home, map[string]string{".agents/.skill-lock.json": `{
		"version": 3,
		"future": {"z": 1, "a": 12345678901234567890},
		"dismissed": {"findSkillsPrompt": true},
		"lastSelectedAgents": ["cursor", "claude-code"],
		"skills": {
			"old": {"source":"o/r","sourceType":"github","sourceUrl":"u","skillFolderHash":"h1","installedAt":"2020-01-01T00:00:00.000Z","updatedAt":"2020-01-01T00:00:00.000Z","newField":true},
			"keep": {"source":"o/r","sourceType":"github","sourceUrl":"u","skillFolderHash":"","installedAt":"i","updatedAt":"u","newField":"kept"}
		}
	}`})

	err := UpsertGlobalLockEntries(home, map[string]GlobalLockEntry{
		"old": {Source: "o/r", SourceType: "github", SourceURL: "u", SkillFolderHash: "h2"},
		"new": {Source: "o/r", SourceType: "github", SourceURL: "u", InstalledAt: "ignored"},
	})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := ReadGlobalLock(home)
	if err != nil {
		t.Fatal(err)
	}

	old := lock.Skills["old"]
	if old.InstalledAt != "2020-01-01T00:00:00.000Z" || old.SkillFolderHash != "h2" {
		t.Errorf("old = %+v", old)
	}
	const layout = "2006-01-02T15:04:05.000Z"
	updated, err := time.Parse(layout, old.UpdatedAt)
	if err != nil || time.Since(updated) > time.Minute {
		t.Errorf("updatedAt = %q (%v)", old.UpdatedAt, err)
	}
	if got := lock.Skills["new"]; got.InstalledAt != got.UpdatedAt || got.InstalledAt != old.UpdatedAt {
		t.Errorf("new = %+v", got)
	}
	if !lock.Dismissed["findSkillsPrompt"] || !slices.Equal(lock.LastSelectedAgents, []string{"cursor", "claude-code"}) {
		t.Errorf("preferences lost: %+v %v", lock.Dismissed, lock.LastSelectedAgents)
	}
	written := readString(t, GlobalLockPath(home))
	for _, fragment := range []string{`"a": 12345678901234567890`, `"newField": "kept"`, `"skillFolderHash": ""`} {
		if !strings.Contains(written, fragment) {
			t.Errorf("missing %s in:\n%s", fragment, written)
		}
	}
	for _, omitted := range []string{`"commit"`, `"pluginName"`, `"ref"`} {
		if strings.Contains(written, omitted) {
			t.Errorf("%s must be omitted", omitted)
		}
	}

	removed, err := RemoveGlobalLockEntry(home, "old")
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	if removed, err = RemoveGlobalLockEntry(home, "old"); err != nil || removed {
		t.Fatalf("second remove = %v, %v", removed, err)
	}
	lock, err = ReadGlobalLock(home)
	if err != nil || len(lock.Skills) != 2 || !lock.Dismissed["findSkillsPrompt"] {
		t.Errorf("lock = %+v, %v", lock, err)
	}
}

func TestUpsertCreatesGlobalLockAndLeavesNoTemporaries(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if err := UpsertGlobalLockEntries(t.TempDir(), map[string]GlobalLockEntry{"a": {Source: "s"}}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(state, "skills"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != ".skill-lock.json" {
		t.Errorf("entries = %v", entries)
	}
}

func TestUpsertRejectsEmptyName(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	if err := UpsertGlobalLockEntries(t.TempDir(), map[string]GlobalLockEntry{"": {}}); err == nil {
		t.Error("global: expected an error")
	}
	if err := UpsertLocalLockEntries(t.TempDir(), map[string]LocalLockEntry{"": {}}); err == nil {
		t.Error("local: expected an error")
	}
}

func TestConcurrentUpsertsKeepEveryEntry(t *testing.T) {
	project := t.TempDir()
	const writers = 12
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		wg.Go(func() {
			errs <- UpsertLocalLockEntries(project, map[string]LocalLockEntry{
				fmt.Sprintf("skill-%d", i): {Source: "o/r", SourceType: "github"},
			})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	lock, err := ReadLocalLock(project)
	if err != nil || len(lock.Skills) != writers {
		t.Fatalf("got %d entries, err = %v", len(lock.Skills), err)
	}
}

func TestWithFileLock(t *testing.T) {
	previousTimeout, previousStale := lockAcquireTimeout, lockStaleAfter
	t.Cleanup(func() { lockAcquireTimeout, lockStaleAfter = previousTimeout, previousStale })
	lockAcquireTimeout = 100 * time.Millisecond

	target := filepath.Join(t.TempDir(), "file.json")
	mutex := target + ".lock"

	if err := os.WriteFile(mutex, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ran := false
	err := WithFileLock(target, func() error { ran = true; return nil })
	if !errors.Is(err, ErrLockBusy) || ran {
		t.Fatalf("live lock: err = %v, ran = %v", err, ran)
	}

	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(mutex, old, old); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("boom")
	if err := WithFileLock(target, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("stale lock: err = %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil || len(entries) != 0 {
		t.Errorf("lock files left behind: %v %v", entries, err)
	}
}

func TestWriteFileAtomicRespectsReadOnlyTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.json")
	if err := WriteFileAtomic(path, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readString(t, path); got != "two" {
		t.Fatalf("content = %q", got)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		_ = f.Close()
		t.Skip("running with permissions that ignore the read-only mode")
	}
	if err := WriteFileAtomic(path, []byte("three"), 0o644); err == nil {
		t.Error("expected an error for a read-only target")
	}
	if got := readString(t, path); got != "two" {
		t.Errorf("content = %q", got)
	}
}

func TestMarshalSortedLock(t *testing.T) {
	value := struct {
		Z string         `json:"z"`
		A map[string]any `json:"a"`
		L []string       `json:"l"`
		E map[string]int `json:"e"`
	}{Z: "<a&b>", A: map[string]any{"b": 1, "B": 2, "a": map[string]any{"y": 1, "x": 2}}, L: []string{"2", "1"}, E: map[string]int{}}

	want := `{
  "a": {
    "B": 2,
    "a": {
      "x": 2,
      "y": 1
    },
    "b": 1
  },
  "e": {},
  "l": [
    "2",
    "1"
  ],
  "z": "<a&b>"
}
`
	got, err := MarshalSortedLock(value)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("got:\n%s", got)
	}
}

func TestLocalLockRoundTripMatchesUpstreamBytes(t *testing.T) {
	project := t.TempDir()
	content := `{
  "skills": {
    "a": {
      "computedHash": "h",
      "computedHashScope": "skill-file",
      "installMode": "copy",
      "ref": "main",
      "source": "o/r",
      "sourceType": "github",
      "subagents": [],
      "unknown": {
        "k": 1
      }
    },
    "local": {
      "computedHash": "",
      "source": "./vendor/skill",
      "sourceType": "local"
    }
  },
  "version": 2
}
`
	writeTree(t, project, map[string]string{"skills-lock.json": content})
	var lock LocalLockFile
	assertUntouched(t, LocalLockPath(project), func() {
		var err error
		if lock, err = ReadLocalLock(project); err != nil {
			t.Fatal(err)
		}
	})
	if got, want := lock.Skills["local"].Source, filepath.Join(project, "vendor", "skill"); got != want {
		t.Errorf("local source = %s, want %s", got, want)
	}
	if err := WriteLocalLock(LocalLockPath(project), lock); err != nil {
		t.Fatal(err)
	}
	if got := readString(t, LocalLockPath(project)); got != content {
		t.Errorf("got:\n%s", got)
	}
}

func TestUpsertLocalWritesPortableSources(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	entries := map[string]LocalLockEntry{
		"self":   {SourceType: "local", Source: project},
		"inside": {SourceType: "local", Source: filepath.Join(project, "vendor", "x")},
		"parent": {SourceType: "local", Source: base},
		"beside": {SourceType: "local", Source: filepath.Join(base, "other")},
		"rel":    {SourceType: "local", Source: "vendor/y"},
		"remote": {SourceType: "github", Source: "o/r"},
	}
	if err := UpsertLocalLockEntries(project, entries); err != nil {
		t.Fatal(err)
	}
	if entries["self"].Source != project {
		t.Error("caller entries were mutated")
	}

	var written struct {
		Version int
		Skills  map[string]struct{ Source string }
	}
	if err := json.Unmarshal([]byte(readString(t, LocalLockPath(project))), &written); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"self": ".", "inside": "./vendor/x", "parent": "..", "beside": "../other",
		"rel": "./vendor/y", "remote": "o/r",
	}
	for name, source := range want {
		if got := written.Skills[name].Source; got != source {
			t.Errorf("%s = %q, want %q", name, got, source)
		}
	}
	if written.Version != 2 {
		t.Errorf("version = %d", written.Version)
	}

	removed, err := RemoveLocalLockEntry(project, "rel")
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	lock, err := ReadLocalLock(project)
	if err != nil || len(lock.Skills) != 5 {
		t.Errorf("lock = %+v, %v", lock, err)
	}
}

func TestReadLocalLockV1(t *testing.T) {
	project := t.TempDir()
	files := map[string]string{"SKILL.md": "a\n", "docs/b.md": "b\n"}
	writeTree(t, InstalledSkillDir(project, "verified"), files)
	writeTree(t, InstalledSkillDir(project, "changed"), files)

	// v1 sorted paths with localeCompare, so docs/b.md precedes SKILL.md.
	sum := sha256.Sum256([]byte("docs/b.mdb\nSKILL.mda\n"))
	legacy := hex.EncodeToString(sum[:])
	writeTree(t, project, map[string]string{"skills-lock.json": fmt.Sprintf(`{"version":1,"skills":{
		"verified":{"source":"o/r","sourceType":"github","computedHash":%[1]q},
		"changed":{"source":"o/r","sourceType":"github","computedHash":"deadbeef"},
		"absent":{"source":"o/r","sourceType":"github","computedHash":%[1]q}}}`, legacy)})

	assertUntouched(t, LocalLockPath(project), func() {
		lock, err := ReadLocalLock(project)
		if err != nil {
			t.Fatal(err)
		}
		if lock.Version != 2 {
			t.Errorf("version = %d", lock.Version)
		}
		for name, want := range map[string]string{"verified": nestedHash, "changed": "", "absent": ""} {
			if got := lock.Skills[name].ComputedHash; got != want {
				t.Errorf("%s hash = %q, want %q", name, got, want)
			}
		}
	})
}

func TestGetLockedSkillState(t *testing.T) {
	project := t.TempDir()
	writeTree(t, InstalledSkillDir(project, "s"), map[string]string{"SKILL.md": "a\n", "docs/b.md": "b\n"})
	writeTree(t, InstalledSkillDir(project, "single"), map[string]string{"SKILL.md": "# hi\n", "extra.txt": "x"})
	writeTree(t, InstalledSkillDir(project, "lower"), map[string]string{"skill.md": "a\n"})
	writeTree(t, InstalledSkillDir(project, "noskill"), map[string]string{"README.md": "a\n"})
	override := t.TempDir()
	writeTree(t, override, map[string]string{"SKILL.md": "# hi\n"})

	tests := []struct {
		name, skill string
		entry       LocalLockEntry
		dir         string
		want        SkillLockState
	}{
		{"tracked", "s", LocalLockEntry{ComputedHash: nestedHash}, "", StateTracked},
		{"modified", "s", LocalLockEntry{ComputedHash: singleHash}, "", StateModified},
		{"no hash", "s", LocalLockEntry{}, "", StateModified},
		{"skill-file scope", "single", LocalLockEntry{ComputedHash: singleHash, ComputedHashScope: "skill-file"}, "", StateTracked},
		{"folder scope sees extras", "single", LocalLockEntry{ComputedHash: singleHash}, "", StateModified},
		{"lowercase skill.md", "lower", LocalLockEntry{ComputedHash: hashOf(map[string]string{"skill.md": "a\n"})}, "", StateTracked},
		{"no SKILL.md", "noskill", LocalLockEntry{ComputedHash: nestedHash}, "", StateMissing},
		{"no directory", "gone", LocalLockEntry{ComputedHash: nestedHash}, "", StateMissing},
		{"dir override", "gone", LocalLockEntry{ComputedHash: singleHash}, override, StateTracked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := GetLockedSkillState(project, tt.skill, tt.entry, tt.dir); got != tt.want {
				t.Errorf("state = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestWriteGlobalLockDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", ".skill-lock.json")
	if err := WriteGlobalLock(path, GlobalLockFile{}); err != nil {
		t.Fatal(err)
	}
	if got, want := readString(t, path), "{\n  \"skills\": {},\n  \"version\": 3\n}\n"; got != want {
		t.Errorf("got %q", got)
	}
	lock, err := ReadGlobalLockFile(path)
	if err != nil || lock.Version != 3 {
		t.Errorf("lock = %+v, %v", lock, err)
	}
}

func TestReadLinkIfLink(t *testing.T) {
	base := t.TempDir()
	dir, file := filepath.Join(base, "dir"), filepath.Join(base, "file.txt")
	writeTree(t, base, map[string]string{"dir/SKILL.md": "a\n", "file.txt": "x"})
	check := func(t *testing.T, path, wantTarget string, wantLink bool) {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		target, isLink, err := ReadLinkIfLink(info, path)
		if err != nil || isLink != wantLink || target != wantTarget {
			t.Fatalf("ReadLinkIfLink(%s) = %q, %v, %v; want %q, %v", path, target, isLink, err, wantTarget, wantLink)
		}
	}
	t.Run("directory", func(t *testing.T) { check(t, dir, "", false) })
	t.Run("regular file", func(t *testing.T) { check(t, file, "", false) })
	t.Run("symlink", func(t *testing.T) {
		link := filepath.Join(base, "symlink")
		symlink(t, dir, link)
		check(t, link, dir, true)
	})
	t.Run("junction", func(t *testing.T) {
		link := filepath.Join(base, "junction")
		junction(t, dir, link)
		check(t, link, dir, true)
	})
	t.Run("broken junction", func(t *testing.T) {
		missing, link := filepath.Join(base, "missing"), filepath.Join(base, "dangling")
		if err := os.Mkdir(missing, 0o755); err != nil {
			t.Fatal(err)
		}
		junction(t, missing, link)
		if err := os.Remove(missing); err != nil {
			t.Fatal(err)
		}
		check(t, link, missing, true)
	})
}
