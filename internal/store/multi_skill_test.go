package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fxckcode/lazyskill/internal/skillslock"
)

func skillDoc(name, body string) string {
	return "---\nname: " + name + "\ndescription: " + name + " skill\n---\n\n" + body + "\n"
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		writeFile(t, filepath.Join(root, filepath.FromSlash(path)), content)
	}
}

func commitAll(t *testing.T, repo *Store, message string) string {
	t.Helper()
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-m", message)
	return gitRun(t, repo, "rev-parse", "HEAD")
}

func newRepo(t *testing.T, files map[string]string) *Store {
	t.Helper()
	repo := New(filepath.Join(t.TempDir(), "u"))
	if err := repo.EnsureInit(); err != nil {
		t.Fatal(err)
	}
	// The fixture reuses Store for its Git identity; its lock file is not content.
	writeFile(t, filepath.Join(repo.Path, ".git", "info", "exclude"), "/.lazyskill.lock\n")
	writeTree(t, repo.Path, files)
	commitAll(t, repo, "base")
	return repo
}

// monoRepo holds two skills and a shared file outside both.
func monoRepo(t *testing.T) *Store {
	return newRepo(t, map[string]string{
		"skills/alpha/SKILL.md":  skillDoc("alpha", "one\n\ntwo\n\nthree"),
		"skills/alpha/notes.txt": "alpha notes\n",
		"skills/beta/SKILL.md":   skillDoc("beta", "beta"),
		"README.md":              "readme\n",
	})
}

func readSource(t *testing.T, s *Store, key string) Upstream {
	t.Helper()
	source, err := s.Upstream(key)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func TestParseSource(t *testing.T) {
	local := t.TempDir()
	const sha = "0123456789abcdef0123456789abcdef01234567"
	github := func(ref, subpath, filter string) ParsedSource {
		return ParsedSource{Type: SourceGitHub, Source: "own/repo", URL: "https://github.com/own/repo.git", Ref: ref, Subpath: subpath, SkillFilter: filter}
	}
	ssh := func(kind, source, raw string) ParsedSource { return ParsedSource{Type: kind, Source: source, URL: raw} }
	for raw, want := range map[string]ParsedSource{
		"own/repo":                                            github("", "", ""),
		"own/repo@my-skill":                                   github("", "", "my-skill"),
		"own/repo@v1.2.3":                                     github("v1.2.3", "", ""),
		"own/repo@2.0.0-rc.1":                                 github("2.0.0-rc.1", "", ""),
		"own/repo@" + sha:                                     github(sha, "", ""),
		"own/repo#main":                                       github("main", "", ""),
		"own/repo#main@my-skill":                              github("main@my-skill", "", ""),
		"own/repo/skills/alpha":                               github("", "skills/alpha", ""),
		"https://github.com/own/repo":                         github("", "", ""),
		"https://github.com/own/repo.git":                     github("", "", ""),
		"https://github.com/own/repo/":                        github("", "", ""),
		"https://github.com/own/repo/tree/v2":                 github("v2", "", ""),
		"https://github.com/own/repo/tree/main/skills/alpha":  github("main", "skills/alpha", ""),
		"https://github.com/own/repo/blob/main/a/b/SKILL.md":  github("main", "a/b", ""),
		"https://github.com/own/repo/blob/main/a/b/skill.MD":  github("main", "a/b", ""),
		"https://github.com/own/repo/blob/main/SKILL.md":      github("main", "", ""),
		"git@github.com:own/repo.git":                         ssh(SourceGitHub, "own/repo", "git@github.com:own/repo.git"),
		"ssh://git@github.com/own/repo.git":                   ssh(SourceGitHub, "own/repo", "ssh://git@github.com/own/repo.git"),
		"git@example.com:team/repo.git":                       ssh(SourceGit, "team/repo", "git@example.com:team/repo.git"),
		"git@gitlab.com:org/repo.git":                         ssh(SourceGitLab, "org/repo", "git@gitlab.com:org/repo.git"),
		"https://example.com/team/repo.git":                   ssh(SourceGit, "team/repo", "https://example.com/team/repo.git"),
		"https://gitlab.com/org/group/repo":                   {Type: SourceGitLab, Source: "org/group/repo", URL: "https://gitlab.com/org/group/repo.git"},
		"https://gitlab.com/org/repo/-/tree/main/skills/beta": {Type: SourceGitLab, Source: "org/repo", URL: "https://gitlab.com/org/repo.git", Ref: "main", Subpath: "skills/beta"},
		local: {Type: SourceLocal, Source: local, URL: local},
	} {
		if got, err := ParseSource(raw); err != nil || got != want {
			t.Errorf("ParseSource(%q) = %+v, %v; want %+v", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"", "  ", "-own/repo", "--upload-pack=x", "own/repo\n", "own/re\x00po", "ext::sh -c id", "fd::17",
		"repo", "./missing", "../missing", "/missing/dir", `own\repo`, "own/repo@", "own/repo@v1.0#main",
		"own/repo/../other", "own/repo//x", "own/repo/.git/hooks", "own/..@skill", "own/repo#-x",
		"http://github.com/own/repo", "file:///tmp/repo", "https://user:pass@github.com/own/repo",
		"https://github.com/own/repo?ref=x", "https://github.com/own/repo#frag", "https://github.com/own",
		"https://github.com/own/repo/issues", "https://github.com/own/repo/tree/main/%2e%2e/x",
		"https://github.com/own/repo/tree/-x", "https://gitlab.com/org/repo/-/issues/1",
		"ssh://git:secret@github.com/own/repo", "ssh://-oProxyCommand=x/own/repo", "git@-oProxyCommand=x:own/repo", "git@github.com:",
	} {
		if got, err := ParseSource(raw); err == nil {
			t.Errorf("ParseSource(%q) accepted %+v", raw, got)
		}
	}
}

func discovered(t *testing.T, root, subpath string) []string {
	t.Helper()
	skills, err := DiscoverRepoSkills(root, subpath)
	if errors.Is(err, ErrNoSkillsFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{}
	for _, skill := range skills {
		paths = append(paths, skill.SkillPath)
	}
	return paths
}

func TestDiscoverRepoSkills(t *testing.T) {
	md := skillDoc("x", "x")
	for name, tt := range map[string]struct {
		files   []string
		subpath string
		want    []string
	}{
		"priority containers": {
			files: []string{"skills/a/SKILL.md", "skills/.curated/b/SKILL.md", "skills/.experimental/c/SKILL.md", "skills/.system/d/SKILL.md",
				".agents/skills/e/SKILL.md", ".claude/skills/f/SKILL.md", ".pi/skills/g/SKILL.md", "docs/hidden/SKILL.md", "skills/cat/h/SKILL.md"},
			want: []string{".agents/skills/e/SKILL.md", ".claude/skills/f/SKILL.md", ".pi/skills/g/SKILL.md", "skills/.curated/b/SKILL.md",
				"skills/.experimental/c/SKILL.md", "skills/.system/d/SKILL.md", "skills/a/SKILL.md", "skills/cat/h/SKILL.md"},
		},
		"root shadows nested":   {files: []string{"SKILL.md", "skills/a/SKILL.md"}, want: []string{"SKILL.md"}},
		"subpath ignores root":  {files: []string{"SKILL.md", "skills/a/SKILL.md", "skills/b/SKILL.md"}, subpath: "skills", want: []string{"skills/a/SKILL.md", "skills/b/SKILL.md"}},
		"subpath is one skill":  {files: []string{"skills/a/SKILL.md", "skills/b/SKILL.md"}, subpath: "skills/b", want: []string{"skills/b/SKILL.md"}},
		"subpath is its file":   {files: []string{"skills/a/SKILL.md"}, subpath: "skills/a/SKILL.md", want: []string{"skills/a/SKILL.md"}},
		"missing subpath":       {files: []string{"skills/a/SKILL.md"}, subpath: "nope"},
		"skipped directories":   {files: []string{"node_modules/a/SKILL.md", "dist/b/SKILL.md", ".venv/c/SKILL.md", "x/build/SKILL.md"}},
		"recursive fallback":    {files: []string{"plugins/p/tools/a/SKILL.md", "1/2/3/4/5/6/SKILL.md"}, want: []string{"plugins/p/tools/a/SKILL.md"}},
		"case variant manifest": {files: []string{"skills/a/skill.md"}, want: []string{"skills/a/skill.md"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for _, file := range tt.files {
				writeFile(t, filepath.Join(root, filepath.FromSlash(file)), md)
			}
			if got := discovered(t, root, tt.subpath); !slices.Equal(got, tt.want) {
				t.Errorf("discovered %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDiscoverManifestPathsAndMetadata(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"skills/a/SKILL.md":        "---\nname: Alpha\ndescription: First\nmetadata:\n  version: \"1.0\"\n---\n",
		"extra/deep/nest/SKILL.md": "no frontmatter\n",
		"other/SKILL.md":           skillDoc("other", "x"),
		"skills.sh.json":           `{"paths":["./extra","other","./../outside",".","./a\\b"]}`,
	})
	skills, err := DiscoverRepoSkills(root, "")
	if err != nil || len(skills) != 2 {
		t.Fatalf("skills = %+v, %v", skills, err)
	}
	// Folders without a frontmatter name use the folder name, and only "./"
	// manifest paths are searched.
	if skills[0].Name != "nest" || skills[0].FolderPath != "extra/deep/nest" {
		t.Errorf("manifest skill = %+v", skills[0])
	}
	if got := skills[1]; got.Name != "Alpha" || got.Description != "First" || got.Version != "1.0" || got.FolderPath != "skills/a" {
		t.Errorf("container skill = %+v", got)
	}
	if info, err := os.Stat(filepath.Join(skills[1].AbsDir, "SKILL.md")); err != nil || !info.Mode().IsRegular() {
		t.Errorf("AbsDir = %q, %v", skills[1].AbsDir, err)
	}
	writeFile(t, filepath.Join(root, "skills.sh.json"), "{broken")
	if got := discovered(t, root, ""); !slices.Equal(got, []string{"skills/a/SKILL.md"}) {
		t.Errorf("broken manifest: %v", got)
	}
}

func TestDiscoverIgnoresEscapingLinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(outside, "evil", "SKILL.md"), skillDoc("evil", "x"))
	writeFile(t, filepath.Join(root, ".git", "stash", "SKILL.md"), skillDoc("stash", "x"))
	writeFile(t, filepath.Join(root, "skills", "a", "SKILL.md"), skillDoc("a", "x"))
	for link, target := range map[string]string{
		"skills/out":    filepath.Join(outside, "evil"),
		"skills/git":    filepath.Join(root, ".git", "stash"),
		"skills/b":      "a",
		".claude/alias": filepath.Join(root, "skills"),
	} {
		path := filepath.Join(root, filepath.FromSlash(link))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "skills", "c"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "evil", "SKILL.md"), filepath.Join(root, "skills", "c", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if got := discovered(t, root, ""); !slices.Equal(got, []string{"skills/a/SKILL.md"}) {
		t.Errorf("discovered %v", got)
	}
	for _, subpath := range []string{"skills/out", "skills/git"} {
		if got := discovered(t, root, subpath); got != nil {
			t.Errorf("subpath %s escaped: %v", subpath, got)
		}
	}
}

func TestResolveRelocatedSkill(t *testing.T) {
	for name, tt := range map[string]struct {
		files        map[string]string
		locked, name string
		want         string
		wantErr      error
	}{
		"exact":                   {files: map[string]string{"skills/a/SKILL.md": "a", "other/a/SKILL.md": "a"}, locked: "skills/a/SKILL.md", name: "a", want: "skills/a/SKILL.md"},
		"outside searched dirs":   {files: map[string]string{"x/y/z/w/a/SKILL.md": "a", "skills/b/SKILL.md": "b"}, locked: "x/y/z/w/a/SKILL.md", name: "a", want: "x/y/z/w/a/SKILL.md"},
		"casing":                  {files: map[string]string{"skills/Alpha/SKILL.md": "a"}, locked: "skills/alpha/SKILL.md", name: "", want: "skills/Alpha/SKILL.md"},
		"moved":                   {files: map[string]string{"skills/.curated/a/SKILL.md": skillDoc("My A", "a")}, locked: "skills/a/SKILL.md", name: "my-a", want: "skills/.curated/a/SKILL.md"},
		"moved behind root skill": {files: map[string]string{"SKILL.md": skillDoc("root", "r"), "skills/b/a/SKILL.md": skillDoc("a", "a")}, locked: "skills/a/SKILL.md", name: "a", want: "skills/b/a/SKILL.md"},
		"moved outside searched":  {files: map[string]string{"skills/b/SKILL.md": "b", "plugins/a/SKILL.md": skillDoc("a", "a")}, locked: "skills/a/SKILL.md", name: "a", want: "plugins/a/SKILL.md"},
		"deleted":                 {files: map[string]string{"skills/b/SKILL.md": skillDoc("b", "b")}, locked: "skills/a/SKILL.md", name: "a", wantErr: ErrSkillDeletedUpstream},
		"ambiguous":               {files: map[string]string{"skills/x/SKILL.md": skillDoc("a", "1"), "skills/y/SKILL.md": skillDoc("a", "2")}, locked: "skills/a/SKILL.md", name: "a", wantErr: ErrAmbiguousSkillLocation},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeTree(t, root, tt.files)
			got, err := ResolveRelocatedSkill(root, tt.locked, tt.name)
			if !errors.Is(err, tt.wantErr) || got.SkillPath != tt.want {
				t.Fatalf("got %q, %v; want %q, %v", got.SkillPath, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestInstallFromSourceSelectsOneSkill(t *testing.T) {
	upstream := monoRepo(t)
	head := gitRun(t, upstream, "rev-parse", "HEAD")
	s := New(filepath.Join(t.TempDir(), "s"))

	_, err := s.InstallFromSource(upstream.Path, InstallOptions{})
	var several *MultipleSkillsError
	if !errors.Is(err, ErrMultipleSkills) || !errors.As(err, &several) || len(several.Skills) != 2 ||
		!strings.Contains(err.Error(), "alpha (skills/alpha)") || !strings.Contains(err.Error(), "beta (skills/beta)") {
		t.Fatalf("ambiguous install = %v", err)
	}
	if _, err := s.InstallFromSource(upstream.Path, InstallOptions{Skill: "gamma"}); !errors.Is(err, ErrNoSkillsFound) || !strings.Contains(err.Error(), "alpha") {
		t.Fatalf("unknown skill = %v", err)
	}
	if _, err := s.InstallFromSource(upstream.Path, InstallOptions{Skill: "alpha", Name: ".git"}); !errors.Is(err, ErrInvalidSkillName) {
		t.Fatalf("invalid name = %v", err)
	}
	if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused install wrote the store: %v", err)
	}

	result, err := s.InstallFromSource(upstream.Path, InstallOptions{Skill: "alpha"})
	want := InstalledSkillResult{Key: "alpha", SkillName: "alpha", Source: upstream.Path, SkillPath: "skills/alpha/SKILL.md", Commit: head}
	if err != nil || result != want {
		t.Fatalf("install = %+v, %v; want %+v", result, err, want)
	}
	dir := filepath.Join(s.Path, "alpha")
	assertContent(t, filepath.Join(dir, "notes.txt"), "alpha notes\n")
	for _, absent := range []string{"skills", "README.md", ".git"} {
		if _, err := os.Lstat(filepath.Join(dir, absent)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was installed: %v", absent, err)
		}
	}
	hash, err := skillslock.ComputeSkillFolderHash(filepath.Join(upstream.Path, "skills", "alpha"), "")
	if err != nil {
		t.Fatal(err)
	}
	source := readSource(t, s, "alpha")
	wantSource := Upstream{URL: upstream.Path, Commit: head, Source: upstream.Path, SourceType: SourceLocal,
		SkillPath: "skills/alpha/SKILL.md", SkillName: "alpha", FolderHash: gitRun(t, upstream, "rev-parse", "HEAD:skills/alpha"), ComputedHash: hash}
	if source != wantSource {
		t.Fatalf("source = %+v, want %+v", source, wantSource)
	}
	if dirty, err := s.IsDirty("alpha"); err != nil || dirty {
		t.Fatalf("install left the skill dirty: %v, %v", dirty, err)
	}
	if _, err := s.InstallFromSource(upstream.Path, InstallOptions{Skill: "alpha"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("reinstall = %v", err)
	}
	result, err = s.InstallFromSource(upstream.Path, InstallOptions{Subpath: "skills/beta", Name: "second"})
	if err != nil || result.Key != "second" || result.SkillName != "beta" || result.SkillPath != "skills/beta/SKILL.md" {
		t.Fatalf("subpath install = %+v, %v", result, err)
	}
}

func TestInstallFromSourceRootSkill(t *testing.T) {
	upstream := newRepo(t, map[string]string{"SKILL.md": "base\n", "extra.txt": "asset\n"})
	s := New(filepath.Join(t.TempDir(), "s"))
	result, err := s.InstallFromSource(upstream.Path, InstallOptions{})
	// The key of a root skill stays the repository name.
	if err != nil || result.Key != "u" || result.SkillPath != "SKILL.md" {
		t.Fatalf("install = %+v, %v", result, err)
	}
	source := readSource(t, s, "u")
	if source.FolderHash != gitRun(t, upstream, "rev-parse", "HEAD^{tree}") || source.SkillName != "u" {
		t.Fatalf("source = %+v", source)
	}
	assertContent(t, filepath.Join(s.Path, "u", "extra.txt"), "asset\n")
	writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), "remote\n")
	commitAll(t, upstream, "remote")
	update, err := s.UpdateFromUpstreamResult("u")
	if err != nil || update.Outcome != UpstreamUpdated {
		t.Fatalf("update = %+v, %v", update, err)
	}
	assertContent(t, filepath.Join(s.Path, "u", "SKILL.md"), "remote\n")
}

func TestInstallFromSourcePinsTags(t *testing.T) {
	upstream := monoRepo(t)
	gitRun(t, upstream, "tag", "v1.0.0")
	s := New(filepath.Join(t.TempDir(), "s"))
	if _, err := s.InstallFromSource(upstream.Path, InstallOptions{Skill: "alpha", Ref: "v1.0.0"}); err != nil {
		t.Fatal(err)
	}
	if source := readSource(t, s, "alpha"); !source.Pinned || source.Ref != "v1.0.0" {
		t.Fatalf("source = %+v", source)
	}
}

func TestLegacyInstallRecordsHashes(t *testing.T) {
	upstream := newRepo(t, map[string]string{"SKILL.md": "base\n"})
	s := New(filepath.Join(t.TempDir(), "s"))
	if err := s.InstallFromGit(upstream.Path, "", "guide"); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"base\n", "remote\n"} {
		if body != "base\n" {
			writeFile(t, filepath.Join(upstream.Path, "SKILL.md"), body)
			commitAll(t, upstream, "remote")
			if err := s.UpdateFromUpstream("guide"); err != nil {
				t.Fatal(err)
			}
		}
		hash := skillslock.HashSkillFiles([]skillslock.HashedFile{{Path: "SKILL.md", Content: []byte(body)}})
		source := readSource(t, s, "guide")
		if source.SkillPath != "" || source.ComputedHash != hash || source.FolderHash != gitRun(t, upstream, "rev-parse", "HEAD^{tree}") {
			t.Fatalf("%q source = %+v", body, source)
		}
	}
}

func installAlpha(t *testing.T) (upstream, s *Store, dir string) {
	t.Helper()
	upstream = monoRepo(t)
	s = New(filepath.Join(t.TempDir(), "s"))
	if _, err := s.InstallFromSource(upstream.Path, InstallOptions{Skill: "alpha"}); err != nil {
		t.Fatal(err)
	}
	return upstream, s, filepath.Join(s.Path, "alpha")
}

func TestFolderUpdateIgnoresOtherSkills(t *testing.T) {
	upstream, s, _ := installAlpha(t)
	before := readSource(t, s, "alpha")
	writeFile(t, filepath.Join(upstream.Path, "skills", "beta", "SKILL.md"), skillDoc("beta", "changed"))
	commitAll(t, upstream, "beta only")
	head := gitRun(t, s, "rev-parse", "HEAD")
	update, err := s.UpdateFromUpstreamResult("alpha")
	if err != nil || update.Outcome != UpstreamUpToDate || update.Commit != before.Commit {
		t.Fatalf("update = %+v, %v", update, err)
	}
	if got := gitRun(t, s, "rev-parse", "HEAD"); got != head || readSource(t, s, "alpha") != before {
		t.Fatalf("an unrelated change mutated the store: %s", got)
	}
}

func TestFolderUpdateMergesAndRefusesConflicts(t *testing.T) {
	upstream, s, dir := installAlpha(t)
	writeFile(t, filepath.Join(dir, "SKILL.md"), skillDoc("alpha", "one local\n\ntwo\n\nthree"))
	writeFile(t, filepath.Join(dir, "local.txt"), "mine\n")
	if err := s.UpdateSkill("alpha", "local"); err != nil {
		t.Fatal(err)
	}
	writeTree(t, upstream.Path, map[string]string{
		"skills/alpha/SKILL.md": skillDoc("alpha", "one\n\ntwo\n\nthree remote"),
		"skills/alpha/new.txt":  "added\n",
		"skills/beta/SKILL.md":  skillDoc("beta", "changed"),
	})
	if err := os.Remove(filepath.Join(upstream.Path, "skills", "alpha", "notes.txt")); err != nil {
		t.Fatal(err)
	}
	head := commitAll(t, upstream, "remote")
	update, err := s.UpdateFromUpstreamResult("alpha")
	if err != nil || update.Outcome != UpstreamUpdated || update.Commit != head {
		t.Fatalf("update = %+v, %v", update, err)
	}
	assertContent(t, filepath.Join(dir, "SKILL.md"), skillDoc("alpha", "one local\n\ntwo\n\nthree remote"))
	assertContent(t, filepath.Join(dir, "local.txt"), "mine\n")
	assertContent(t, filepath.Join(dir, "new.txt"), "added\n")
	if _, err := os.Lstat(filepath.Join(dir, "notes.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed upstream file kept: %v", err)
	}
	source := readSource(t, s, "alpha")
	hash, err := skillslock.ComputeSkillFolderHash(filepath.Join(upstream.Path, "skills", "alpha"), "")
	if err != nil {
		t.Fatal(err)
	}
	if source.Commit != head || source.ComputedHash != hash || source.FolderHash != gitRun(t, upstream, "rev-parse", "HEAD:skills/alpha") {
		t.Fatalf("source = %+v", source)
	}

	writeFile(t, filepath.Join(upstream.Path, "skills", "alpha", "SKILL.md"), skillDoc("alpha", "conflicting\n\ntwo\n\nthree remote"))
	commitAll(t, upstream, "conflict")
	storeHead := gitRun(t, s, "rev-parse", "HEAD")
	if err := s.UpdateFromUpstream("alpha"); !errors.Is(err, ErrUpstreamConflict) {
		t.Fatalf("update = %v, want conflict", err)
	}
	assertContent(t, filepath.Join(dir, "SKILL.md"), skillDoc("alpha", "one local\n\ntwo\n\nthree remote"))
	if got := gitRun(t, s, "rev-parse", "HEAD"); got != storeHead || readSource(t, s, "alpha") != source {
		t.Fatalf("a conflicting update mutated the store: %s", got)
	}
}

func TestFolderUpdateFollowsMovedSkill(t *testing.T) {
	upstream, s, dir := installAlpha(t)
	if err := os.MkdirAll(filepath.Join(upstream.Path, "skills", ".curated"), 0755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, upstream, "mv", "skills/alpha", "skills/.curated/alpha")
	head := commitAll(t, upstream, "move")
	update, err := s.UpdateFromUpstreamResult("alpha")
	if err != nil || update.Outcome != UpstreamUpdated {
		t.Fatalf("update = %+v, %v", update, err)
	}
	if source := readSource(t, s, "alpha"); source.SkillPath != "skills/.curated/alpha/SKILL.md" || source.Commit != head {
		t.Fatalf("source = %+v", source)
	}
	assertContent(t, filepath.Join(dir, "notes.txt"), "alpha notes\n")

	gitRun(t, upstream, "rm", "-r", "-q", "skills/.curated/alpha")
	commitAll(t, upstream, "delete")
	storeHead := gitRun(t, s, "rev-parse", "HEAD")
	if err := s.UpdateFromUpstream("alpha"); !errors.Is(err, ErrSkillDeletedUpstream) {
		t.Fatalf("update = %v, want deleted upstream", err)
	}
	assertContent(t, filepath.Join(dir, "notes.txt"), "alpha notes\n")
	if got := gitRun(t, s, "rev-parse", "HEAD"); got != storeHead {
		t.Fatalf("store changed: %s", got)
	}
}

func TestInstallRejectsLinkLeavingRepository(t *testing.T) {
	upstream := monoRepo(t)
	gitRun(t, upstream, "config", "core.symlinks", "true")
	secret := filepath.Join(t.TempDir(), "secret")
	writeFile(t, secret, "secret")
	if err := os.Symlink(secret, filepath.Join(upstream.Path, "skills", "alpha", "stolen")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	commitAll(t, upstream, "link")
	if !strings.HasPrefix(gitRun(t, upstream, "ls-files", "--stage", "skills/alpha/stolen"), "120000") {
		t.Skip("Git does not record symlinks here")
	}
	s := New(filepath.Join(t.TempDir(), "s"))
	_, err := s.InstallFromSource(upstream.Path, InstallOptions{Skill: "alpha"})
	// Git may check out a link as a plain file holding its target, which is
	// harmless; a real link must be refused.
	if err != nil {
		if !strings.Contains(err.Error(), "outside the repository") {
			t.Fatal(err)
		}
		return
	}
	info, err := os.Lstat(filepath.Join(s.Path, "alpha", "stolen"))
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("link was installed: %v, %v", info, err)
	}
}

func TestExportSkillFolderLinks(t *testing.T) {
	repo, outside := t.TempDir(), t.TempDir()
	writeTree(t, repo, map[string]string{"skills/a/SKILL.md": "a", "skills/a/docs/x.md": "x", "shared/s.md": "shared"})
	writeFile(t, filepath.Join(outside, "secret"), "secret")
	link := func(target, name string) {
		if err := os.Symlink(target, filepath.Join(repo, "skills", "a", name)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	link(filepath.Join("docs", "x.md"), "inside")
	link(filepath.Join("..", "..", "shared"), "shared")
	out := filepath.Join(t.TempDir(), "out")
	if err := exportSkillFolder(repo, "skills/a", out); err != nil {
		t.Fatal(err)
	}
	assertContent(t, filepath.Join(out, "inside"), "x")
	assertContent(t, filepath.Join(out, "shared", "s.md"), "shared")
	if info, err := os.Lstat(filepath.Join(out, "shared")); err != nil || !info.IsDir() {
		t.Fatalf("a link to shared content was not copied: %v", err)
	}
	for name, target := range map[string]string{"escape": filepath.Join(outside, "secret"), "dangling": filepath.Join(outside, "missing")} {
		link(target, name)
		if err := exportSkillFolder(repo, "skills/a", filepath.Join(t.TempDir(), "out")); err == nil {
			t.Errorf("%s link accepted", name)
		}
		if err := os.Remove(filepath.Join(repo, "skills", "a", name)); err != nil {
			t.Fatal(err)
		}
	}
}

// lockedSetup is a skill installed by the skills CLI as a copy in .agents/skills.
type lockedSetup struct {
	upstream, store     *Store
	home, project, dir  string
	lockPath, lockBytes string
}

func newLockedSetup(t *testing.T, scope string, installed map[string]string) lockedSetup {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", "")
	setup := lockedSetup{
		upstream: newRepo(t, map[string]string{
			"skills/alpha/SKILL.md":      skillDoc("alpha", "one\n\ntwo\n\nthree"),
			"skills/alpha/metadata.json": "{\"version\":\"1\"}\n",
		}),
		store: New(filepath.Join(t.TempDir(), "s")),
		home:  t.TempDir(), project: t.TempDir(),
	}
	base := setup.home
	if scope == "project" {
		base = setup.project
	}
	setup.dir = filepath.Join(base, ".agents", "skills", "alpha")
	writeTree(t, setup.dir, installed)
	return setup
}

func (l *lockedSetup) lockGlobal(t *testing.T) {
	t.Helper()
	err := skillslock.UpsertGlobalLockEntries(l.home, map[string]skillslock.GlobalLockEntry{"alpha": {
		Source: "own/repo", SourceType: SourceGit, SourceURL: l.upstream.Path, SkillPath: "skills/alpha/SKILL.md",
		SkillFolderHash: gitRun(t, l.upstream, "rev-parse", "HEAD:skills/alpha"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	l.snapshotLock(t, skillslock.GlobalLockPath(l.home))
}

func (l *lockedSetup) lockProject(t *testing.T) {
	t.Helper()
	hash, err := skillslock.ComputeSkillFolderHash(filepath.Join(l.upstream.Path, "skills", "alpha"), "")
	if err != nil {
		t.Fatal(err)
	}
	err = skillslock.UpsertLocalLockEntries(l.project, map[string]skillslock.LocalLockEntry{"alpha": {
		Source: "own/repo", SourceType: SourceGit, SourceURL: l.upstream.Path, SkillPath: "skills/alpha/SKILL.md", ComputedHash: hash,
	}})
	if err != nil {
		t.Fatal(err)
	}
	l.snapshotLock(t, skillslock.LocalLockPath(l.project))
}

func (l *lockedSetup) snapshotLock(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	l.lockPath, l.lockBytes = path, string(data)
}

func (l *lockedSetup) importSkill(t *testing.T) {
	t.Helper()
	if err := l.store.ImportSkillWithProvenance("alpha", l.dir, false, l.home, l.project); err != nil {
		t.Fatal(err)
	}
	assertContent(t, l.lockPath, l.lockBytes)
}

func (l *lockedSetup) changeUpstream(t *testing.T) string {
	t.Helper()
	writeTree(t, l.upstream.Path, map[string]string{
		"skills/alpha/SKILL.md":      skillDoc("alpha", "one\n\ntwo\n\nthree remote"),
		"skills/alpha/metadata.json": "{\"version\":\"2\"}\n",
	})
	return commitAll(t, l.upstream, "remote")
}

func TestImportInheritsLockProvenance(t *testing.T) {
	// The skills CLI does not install metadata.json.
	original := map[string]string{"SKILL.md": skillDoc("alpha", "one\n\ntwo\n\nthree")}
	for _, scope := range []string{"global", "project"} {
		t.Run(scope, func(t *testing.T) {
			setup := newLockedSetup(t, scope, original)
			if scope == "global" {
				setup.lockGlobal(t)
			} else {
				setup.lockProject(t)
			}
			setup.importSkill(t)
			dir := filepath.Join(setup.store.Path, "alpha")
			hash, err := skillslock.ComputeSkillFolderHash(setup.dir, "")
			if err != nil {
				t.Fatal(err)
			}
			source := readSource(t, setup.store, "alpha")
			if source.URL != setup.upstream.Path || source.Source != "own/repo" || source.SourceType != SourceGit ||
				source.SkillPath != "skills/alpha/SKILL.md" || source.SkillName != "alpha" || source.ComputedHash != hash ||
				source.Commit != "" || source.Pinned || (source.FolderHash != "") != (scope == "global") {
				t.Fatalf("source = %+v", source)
			}
			if dirty, err := setup.store.IsDirty("alpha"); err != nil || dirty {
				t.Fatalf("imported skill is dirty: %v, %v", dirty, err)
			}

			writeFile(t, filepath.Join(dir, "SKILL.md"), skillDoc("alpha", "one local\n\ntwo\n\nthree"))
			if err := setup.store.UpdateSkill("alpha", "local"); err != nil {
				t.Fatal(err)
			}
			head := setup.changeUpstream(t)
			update, err := setup.store.UpdateFromUpstreamResult("alpha")
			if err != nil || update.Outcome != UpstreamUpdated || update.Commit != head {
				t.Fatalf("update = %+v, %v", update, err)
			}
			assertContent(t, filepath.Join(dir, "SKILL.md"), skillDoc("alpha", "one local\n\ntwo\n\nthree remote"))
			if _, err := os.Lstat(filepath.Join(dir, "metadata.json")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a file the skills CLI leaves out appeared: %v", err)
			}
		})
	}
}

func TestInheritedSkillWithoutKnownBaseIsNotOverwritten(t *testing.T) {
	// The project copy was edited before the import, so no upstream version
	// matches its content.
	edited := skillDoc("alpha", "edited before import")
	setup := newLockedSetup(t, "project", map[string]string{"SKILL.md": edited})
	setup.lockProject(t)
	setup.importSkill(t)
	setup.changeUpstream(t)
	// The lock hash is not trusted for the edited content.
	head := gitRun(t, setup.store, "rev-parse", "HEAD")
	if err := setup.store.UpdateFromUpstream("alpha"); !errors.Is(err, ErrUpstreamConflict) {
		t.Fatalf("update = %v, want conflict", err)
	}
	assertContent(t, filepath.Join(setup.store.Path, "alpha", "SKILL.md"), edited)
	if got := gitRun(t, setup.store, "rev-parse", "HEAD"); got != head {
		t.Fatalf("store changed: %s", got)
	}
}

func TestUpdateWithoutBaseCommitDoesNotOverwrite(t *testing.T) {
	upstream := newRepo(t, map[string]string{"SKILL.md": "remote\n"})
	s := New(filepath.Join(t.TempDir(), "s"))
	source := filepath.Join(t.TempDir(), "guide")
	writeTree(t, source, map[string]string{"SKILL.md": "local\n", sourceManifest: `{"url":` + quoteJSON(upstream.Path) + `}`})
	if err := s.ImportSkill("guide", source, false); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateFromUpstream("guide"); !errors.Is(err, ErrUpstreamConflict) {
		t.Fatalf("update = %v, want conflict", err)
	}
	assertContent(t, filepath.Join(s.Path, "guide", "SKILL.md"), "local\n")
}

func quoteJSON(value string) string {
	return `"` + strings.ReplaceAll(value, `\`, `\\`) + `"`
}

func TestImportWithoutMatchingLockHasNoSource(t *testing.T) {
	setup := newLockedSetup(t, "global", map[string]string{"SKILL.md": skillDoc("alpha", "x")})
	setup.lockGlobal(t)
	// Same name, but not the installation the lockfile tracks.
	other := filepath.Join(t.TempDir(), "alpha")
	writeTree(t, other, map[string]string{"SKILL.md": skillDoc("alpha", "unrelated")})
	standalone := filepath.Join(setup.home, ".claude", "skills", "alpha.md")
	writeFile(t, standalone, skillDoc("alpha", "standalone"))
	for key, path := range map[string]string{"other": other, "standalone": standalone} {
		if err := setup.store.ImportSkillWithProvenance(key, path, false, setup.home, setup.project); err != nil {
			t.Fatal(err)
		}
		if _, err := setup.store.Upstream(key); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was given a source: %v", key, err)
		}
	}
	assertContent(t, setup.lockPath, setup.lockBytes)
}

func TestSkillChoicesCarryNoControlCharacters(t *testing.T) {
	_, err := selectSkill([]DiscoveredSkill{{Name: "a\x1b[31m", FolderPath: "x\ny"}, {Name: "b"}}, "")
	if !errors.Is(err, ErrMultipleSkills) || strings.ContainsAny(err.Error(), "\x1b\n") {
		t.Fatalf("error = %q", err)
	}
}
