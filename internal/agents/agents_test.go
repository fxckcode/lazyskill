package agents

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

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
	want := []Agent{
		{"claude", "Claude Code", ".claude/skills", ".claude/skills"},
		{"codex", "Codex", ".codex/skills", ".codex/skills"},
		{"cursor", "Cursor", ".cursor/skills", ".cursor/skills"},
		{"windsurf", "Windsurf", ".codeium/windsurf/skills", ".windsurf/skills"},
		{"opencode", "OpenCode", ".config/opencode/skills", ".opencode/skills"},
		{"devin", "Devin", ".devin/skills", ".devin/skills"},
		{"agents", ".agents", ".agents/skills", ".agents/skills"},
		{"antigravity", "Antigravity", ".gemini/antigravity/skills", ".agent/skills"},
		{"pi", "Pi", ".pi/agent/skills", ".pi/skills"},
	}
	if !reflect.DeepEqual(Supported, want) {
		t.Fatalf("agents = %+v, want %+v", Supported, want)
	}
	for _, agent := range want {
		writeTestSkill(t, filepath.Join(home, agent.GlobalPath, "everywhere", "SKILL.md"), "# Global")
		writeTestSkill(t, filepath.Join(project, agent.ProjectPath, "everywhere.md"), "# Project")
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
	linkTestSkill(t, filepath.Join(store, "missing"), filepath.Join(home, ".codex/skills", "broken"))
	linkTestSkill(t, filepath.Join(store+"-elsewhere", "outside.MD"), filepath.Join(home, ".agents/skills", "outside.MD"))
	linkTestSkill(t, store, filepath.Join(root, "store-alias"))
	linkTestSkill(t, "../../../store-alias/different-dir", filepath.Join(home, ".claude/skills", "shared-link"))
	skills, err := Scan(home, project, filepath.Join(root, "store-alias"))
	if err != nil {
		t.Fatal(err)
	}
	if len(skills) != 3 {
		t.Fatalf("expected outside, shared and store-only, got %+v", skills)
	}
	outside, shared, only := skills[0], skills[1], skills[2]
	if outside.Name != "outside" || outside.InStore || len(outside.Installations) != 1 ||
		!outside.Installations[0].IsSymlink || outside.Installations[0].PointsToStore {
		t.Fatalf("unexpected external skill: %+v", outside)
	}
	if shared.Name != "shared" || shared.Description != "hello world" || shared.Content != body ||
		!shared.InStore || shared.StorePath != filepath.Join(root, "store-alias", "different-dir") ||
		len(shared.Installations) != 2 || !shared.Installations[0].PointsToStore ||
		shared.Installations[0].SymlinkTarget != "../../../store-alias/different-dir" ||
		shared.Installations[1].IsSymlink {
		t.Fatalf("unexpected shared skill: %+v", shared)
	}
	if only.Name != "store-only" || !only.InStore || len(only.Installations) != 0 {
		t.Fatalf("unexpected store-only skill: %+v", only)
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
