package agents

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestScanCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if skills, err := ScanContext(ctx, "", "", ""); skills != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled scan = %+v, %v", skills, err)
	}
}

func writeTestSkill(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func linkTestSkill(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func TestScanAgentPaths(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("APPDATA", "")
	want := []Agent{
		{"claude", "Claude Code", ".claude/skills", ".claude/skills"},
		{"codex", "Codex", ".agents/skills", ".agents/skills"},
		{"cursor", "Cursor", ".cursor/skills", ".cursor/skills"},
		{"windsurf", "Windsurf", ".codeium/windsurf/skills", ".windsurf/skills"},
		{"opencode", "OpenCode", ".config/opencode/skills", ".opencode/skills"},
		{"devin", "Devin", ".config/devin/skills", ".devin/skills"},
		{"agents", ".agents", ".agents/skills", ".agents/skills"},
		{"antigravity", "Antigravity", ".gemini/config/skills", ".agents/skills"},
		{"pi", "Pi", ".pi/agent/skills", ".pi/skills"},
	}
	if runtime.GOOS == "windows" {
		want[5].GlobalPath = "AppData/Roaming/devin/skills"
	}
	for _, agent := range want {
		writeTestSkill(t, filepath.Join(home, agent.GlobalPath, "everywhere", "SKILL.md"), "# Everywhere")
		writeTestSkill(t, filepath.Join(project, agent.ProjectPath, "everywhere.md"), "# Everywhere")
	}
	skills, err := Scan(home, project, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 1 || len(skills[0].Installations) != 2*len(want) {
		t.Fatalf("expected one skill installed in all agent scopes, got %+v", skills)
	}
	for i, agent := range want {
		global := Installation{AgentID: agent.ID, Scope: Global, Path: filepath.Join(home, agent.GlobalPath, "everywhere")}
		local := Installation{AgentID: agent.ID, Scope: Project, Path: filepath.Join(project, agent.ProjectPath, "everywhere.md")}
		if got := skills[0].Installations[2*i : 2*i+2]; !reflect.DeepEqual(got, []Installation{global, local}) {
			t.Fatalf("installations for %s = %+v", agent.ID, got)
		}
	}
}

func TestWindowsDevinAppData(t *testing.T) {
	home, roaming := t.TempDir(), t.TempDir()
	for _, agent := range Supported {
		if agent.ID == "devin" {
			if got := agent.skillDir(home, "", Global, "windows", roaming); got != filepath.Join(roaming, "devin", "skills") {
				t.Fatalf("APPDATA path: %q", got)
			}
			if got := agent.skillDir(home, "", Global, "windows", ""); got != filepath.Join(home, "AppData", "Roaming", "devin", "skills") {
				t.Fatalf("fallback path: %q", got)
			}
			return
		}
	}
	t.Fatal("Devin agent is missing")
}

func TestScanStoreAndSymlinks(t *testing.T) {
	root := t.TempDir()
	home, project, store := filepath.Join(root, "home"), filepath.Join(root, "project"), filepath.Join(root, "store")
	body := "---\r\nname: 'shared'\r\ndescription: >-\r\n  hello\r\n  world\r\n---\r\n# Stored"
	writeTestSkill(t, filepath.Join(store, "different-dir", "SKILL.md"), body)
	writeTestSkill(t, filepath.Join(store, "store-only", "SKILL.md"), "# Store only")
	writeTestSkill(t, filepath.Join(store+"-elsewhere", "outside.MD"), "---\nname: [broken]\n---\n# External")
	writeTestSkill(t, filepath.Join(home, ".claude/skills", "ignored.txt"), "# Ignore me")
	writeTestSkill(t, filepath.Join(home, ".claude/skills", "invalid", "README.md"), "# Ignore me")
	writeTestSkill(t, filepath.Join(project, ".claude/skills", "shared.md"), "# Independent copy")
	t.Setenv("APPDATA", filepath.Join(root, "roaming"))
	linkTestSkill(t, filepath.Join(store, "missing"), filepath.Join(Supported[5].SkillDir(home, project, Global), "broken"))
	linkTestSkill(t, filepath.Join(store+"-elsewhere", "outside.MD"), filepath.Join(home, ".pi/agent/skills", "outside.MD"))
	linkTestSkill(t, store, filepath.Join(root, "store-alias"))
	linkTestSkill(t, "../../../store-alias/different-dir", filepath.Join(home, ".claude/skills", "shared-link"))
	skills, err := Scan(home, project, filepath.Join(root, "store-alias"))
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 5 {
		t.Fatalf("expected broken, outside, two shared copies and store-only, got %+v", skills)
	}
	broken, outside, shared, independent, only := skills[0], skills[1], skills[2], skills[3], skills[4]
	if broken.Name != "broken" || len(broken.Installations) != 1 || !broken.Installations[0].Broken {
		t.Fatalf("broken installation was not reported: %+v", broken)
	}
	if outside.Name != "outside" || outside.InStore || len(outside.Installations) != 1 ||
		!outside.Installations[0].IsSymlink || outside.Installations[0].PointsToStore {
		t.Fatalf("unexpected external skill: %+v", outside)
	}
	if shared.Name != "shared" || shared.Description != "hello world" || shared.Content != body ||
		!shared.InStore || shared.StorePath != filepath.Join(root, "store-alias", "different-dir") ||
		len(shared.Installations) != 1 || !shared.Installations[0].PointsToStore ||
		shared.Installations[0].SymlinkTarget != filepath.FromSlash("../../../store-alias/different-dir") {
		t.Fatalf("unexpected shared skill: %+v", shared)
	}
	if independent.InStore || independent.Name != "shared" || independent.Content != "# Independent copy" ||
		len(independent.Installations) != 1 || independent.Installations[0].IsSymlink {
		t.Fatalf("unexpected independent copy: %+v", independent)
	}
	if only.Name != "store-only" || !only.InStore || len(only.Installations) != 0 {
		t.Fatalf("unexpected store-only skill: %+v", only)
	}
}

func TestScanKeepsStoredSkillsWithMatchingNamesSeparate(t *testing.T) {
	home, project, store := t.TempDir(), t.TempDir(), t.TempDir()
	first, second := filepath.Join(store, "first"), filepath.Join(store, "second")
	firstBody := "---\nname: shared\ndescription: first skill\n---\n"
	secondBody := "---\nname: shared\ndescription: second skill\n---\n"
	writeTestSkill(t, filepath.Join(first, "SKILL.md"), firstBody)
	writeTestSkill(t, filepath.Join(second, "SKILL.md"), secondBody)
	firstLink := filepath.Join(home, ".claude/skills", "first-alias")
	secondLink := filepath.Join(project, ".pi/skills", "second-alias.md")
	linkTestSkill(t, first, firstLink)
	linkTestSkill(t, filepath.Join(second, "SKILL.md"), secondLink)
	t.Setenv("APPDATA", filepath.Join(home, "roaming"))
	writeTestSkill(t, filepath.Join(Supported[5].SkillDir(home, project, Global), "shared.md"), "---\nname: shared\n---\n# Independent")

	skills, err := Scan(home, project, store)
	if err != nil || len(skills) != 3 {
		t.Fatalf("expected two stored skills and the independent local copy: %+v, %v", skills, err)
	}
	for i, tc := range []struct{ path, body, description, link string }{
		{first, firstBody, "first skill", firstLink},
		{second, secondBody, "second skill", secondLink},
	} {
		got := skills[i]
		if !got.InStore || got.Name != filepath.Base(tc.path) || got.StorePath != tc.path ||
			got.Content != tc.body || got.Description != tc.description || len(got.Installations) != 1 ||
			got.Installations[0].Path != tc.link || !got.Installations[0].PointsToStore {
			t.Errorf("unexpected stored skill: %+v", got)
		}
	}
	if skills[2].Name != "shared" || skills[2].InStore || len(skills[2].Installations) != 1 {
		t.Errorf("unexpected independent local skill: %+v", skills[2])
	}
}

func TestScanEmptyAndError(t *testing.T) {
	root := t.TempDir()
	if skills, err := Scan(root, "", filepath.Join(root, "missing")); err != nil || len(skills) != 0 {
		t.Fatalf("empty scan: %v, %v", skills, err)
	}
	writeTestSkill(t, filepath.Join(root, ".claude/skills"), "not a directory")
	if _, err := Scan(root, "", ""); err == nil {
		t.Fatal("expected error scanning an agent skills path that is not a directory")
	}
}

func TestLoopAndNestedLinkDoNotHideOtherSkills(t *testing.T) {
	home, project, store := t.TempDir(), t.TempDir(), t.TempDir()
	dir := filepath.Join(project, ".cursor/skills")
	writeTestSkill(t, filepath.Join(store, "guide", "SKILL.md"), "# stored")
	writeTestSkill(t, filepath.Join(store, "guide", "assets", "SKILL.md"), "# nested")
	writeTestSkill(t, filepath.Join(dir, "valid.md"), "# valid")
	linkTestSkill(t, "loop", filepath.Join(dir, "loop"))
	linkTestSkill(t, filepath.Join(store, "guide", "assets"), filepath.Join(dir, "nested"))
	skills, err := Scan(home, project, store)
	if err != nil || len(skills) != 4 {
		t.Fatalf("unexpected scan: %+v, %v", skills, err)
	}
	if !skills[1].Installations[0].Broken || skills[1].Installations[0].BrokenReason == "" {
		t.Fatalf("loop was not marked broken: %+v", skills[1])
	}
	if inst := skills[2].Installations[0]; !inst.IsSymlink || inst.PointsToStore {
		t.Fatalf("nested directory was treated as a managed link: %+v", inst)
	}
}

func TestSkillVersionMetadata(t *testing.T) {
	tests := []struct {
		name, frontmatter            string
		wantName, wantDesc, wantVers string
	}{
		{"string", "name: guide\nversion: 1.2.3", "guide", "", "1.2.3"},
		{"quoted string", "version: \" v2 \"", "guide", "", "v2"},
		{"integer", "version: 3", "guide", "", "3"},
		{"float keeps its spelling", "version: 1.0", "guide", "", "1.0"},
		{"nested metadata", "description: d\nmetadata:\n  version: \"2.0\"", "guide", "d", "2.0"},
		{"top level wins", "version: 1.0.0\nmetadata:\n  version: 2.0.0", "guide", "", "1.0.0"},
		{"null top level falls back", "version:\nmetadata:\n  version: 4", "guide", "", "4"},
		{"alias", "a: &v 5.1\nversion: *v", "guide", "", "5.1"},
		{"non scalar version", "name: guide\nversion: [1, 2]", "guide", "", ""},
		{"boolean version", "version: true", "guide", "", ""},
		{"scalar metadata keeps other fields", "name: guide\ndescription: d\nmetadata: none", "guide", "d", ""},
		{"no version", "name: guide", "guide", "", ""},
		{"malformed", "name: [broken\nversion: 1", "guide", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "guide")
			writeTestSkill(t, filepath.Join(dir, "SKILL.md"), "---\n"+tt.frontmatter+"\n---\n# Body")
			skill, err := ReadSkillPath(dir)
			if err != nil {
				t.Fatal(err)
			}
			if skill.Name != tt.wantName || skill.Description != tt.wantDesc || skill.Version != tt.wantVers {
				t.Fatalf("got name %q, description %q, version %q; want %q, %q, %q",
					skill.Name, skill.Description, skill.Version, tt.wantName, tt.wantDesc, tt.wantVers)
			}
		})
	}
}

func TestScanPopulatesVersion(t *testing.T) {
	home, project, store := t.TempDir(), t.TempDir(), t.TempDir()
	writeTestSkill(t, filepath.Join(store, "stored", "SKILL.md"), "---\nversion: 1.0.0\n---\n")
	writeTestSkill(t, filepath.Join(home, ".claude/skills", "local", "SKILL.md"), "---\nmetadata:\n  version: 2\n---\n")
	skills, err := Scan(home, project, store)
	if err != nil || len(skills) != 2 {
		t.Fatalf("scan: %+v, %v", skills, err)
	}
	if skills[0].Version != "2" || skills[1].Version != "1.0.0" {
		t.Fatalf("versions = %q, %q", skills[0].Version, skills[1].Version)
	}
}

func TestCanonicalSkillsDir(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	for _, tt := range []struct{ home, project, scope, want string }{
		{home, project, Global, filepath.Join(home, ".agents", "skills")},
		{home, project, Project, filepath.Join(project, ".agents", "skills")},
		{"", project, Global, ""},
		{home, "", Project, ""},
		{home, project, "", ""},
	} {
		if got := CanonicalSkillsDir(tt.home, tt.project, tt.scope); got != tt.want {
			t.Errorf("CanonicalSkillsDir(%q, %q, %q) = %q, want %q", tt.home, tt.project, tt.scope, got, tt.want)
		}
	}
}

func junctionTestSkill(t *testing.T, target, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", path, target).CombinedOutput(); err != nil {
		t.Skipf("junctions unavailable: %v: %s", err, out)
	}
}

func TestScanWindowsJunctions(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions are Windows only")
	}
	root := t.TempDir()
	home, project, store := filepath.Join(root, "home"), filepath.Join(root, "project"), filepath.Join(root, "store")
	t.Setenv("APPDATA", filepath.Join(root, "roaming"))
	canonical := filepath.Join(project, ".agents", "skills", "guide")
	writeTestSkill(t, filepath.Join(canonical, "SKILL.md"), "---\nname: guide\n---\n")
	writeTestSkill(t, filepath.Join(store, "stored", "SKILL.md"), "---\nname: stored\n---\n")
	writeTestSkill(t, filepath.Join(root, "outside", "away", "SKILL.md"), "---\nname: away\n---\n")

	claude := filepath.Join(project, ".claude", "skills")
	junctionTestSkill(t, canonical, filepath.Join(claude, "guide"))
	junctionTestSkill(t, filepath.Join(root, "outside", "away"), filepath.Join(claude, "away"))
	// The store is reached through a junction, and so is one of its links.
	alias := filepath.Join(root, "store-alias")
	junctionTestSkill(t, store, alias)
	junctionTestSkill(t, filepath.Join(alias, "stored"), filepath.Join(claude, "stored"))
	gone := filepath.Join(store, "gone")
	if err := os.Mkdir(gone, 0755); err != nil {
		t.Fatal(err)
	}
	junctionTestSkill(t, gone, filepath.Join(claude, "gone"))
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	skills, err := Scan(home, project, alias)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]Installation{}
	for _, skill := range skills {
		for _, inst := range skill.Installations {
			if inst.AgentID == "claude" {
				found[filepath.Base(inst.Path)] = inst
			}
		}
		if skill.Name == "guide" && len(skill.Installations) < 2 {
			t.Errorf("junction and canonical copy were not grouped: %+v", skill)
		}
	}
	for name, want := range map[string]struct {
		target        string
		points, broke bool
	}{
		"guide":  {canonical, false, false},
		"away":   {filepath.Join(root, "outside", "away"), false, false},
		"stored": {filepath.Join(alias, "stored"), true, false},
		"gone":   {gone, false, true},
	} {
		got, ok := found[name]
		if !ok || !got.IsSymlink || got.SymlinkTarget != want.target || got.PointsToStore != want.points || got.Broken != want.broke {
			t.Errorf("%s: installation = %+v (found %v)", name, got, ok)
		}
	}
	if key := StoreKeyForTarget(alias, gone); key != "gone" {
		t.Errorf("store key of a missing target = %q", key)
	}
	if key := StoreKeyForTarget(store, filepath.Join(claude, "stored")); key != "stored" {
		t.Errorf("store key of a junction = %q", key)
	}
}

// Skill directories reached through a junction keep resolving their links.
func TestScanWindowsLinkBelowJunctionedDirectory(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions are Windows only")
	}
	root := t.TempDir()
	home, project := filepath.Join(root, "home"), filepath.Join(root, "project")
	t.Setenv("APPDATA", filepath.Join(root, "roaming"))
	real := filepath.Join(root, "dotfiles")
	writeTestSkill(t, filepath.Join(root, "target", "SKILL.md"), "---\nname: target\n---\n")
	junctionTestSkill(t, filepath.Join(root, "target"), filepath.Join(real, "nested"))
	junctionTestSkill(t, real, filepath.Join(project, ".claude", "skills"))
	skills, err := Scan(home, project, "")
	if err != nil || len(skills) != 1 || len(skills[0].Installations) != 1 {
		t.Fatalf("scan = %+v, %v", skills, err)
	}
	if inst := skills[0].Installations[0]; !inst.IsSymlink || inst.Broken {
		t.Fatalf("installation = %+v", inst)
	}
}
