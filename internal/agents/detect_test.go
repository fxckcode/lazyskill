package agents

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestDetectWithEvidence(t *testing.T) {
	missingLookPath := func(string) (string, error) { return "", errors.New("not found") }

	tests := []struct {
		name         string
		setup        func(t *testing.T, home, project string)
		lookPath     func(string) (string, error)
		targetID     string
		wantStatus   DetectionStatus
		wantBinary   string
		wantConfig   bool
		wantDetected bool
	}{
		{
			name: "binary and config found marks installed with both evidences",
			setup: func(t *testing.T, home, project string) {
				if err := os.MkdirAll(filepath.Join(home, ".claude"), 0755); err != nil {
					t.Fatal(err)
				}
			},
			lookPath: func(name string) (string, error) {
				if name == "claude" {
					return "/cli/claude", nil
				}
				return "", errors.New("missing")
			},
			targetID:     "claude",
			wantStatus:   StatusInstalled,
			wantBinary:   "/cli/claude",
			wantConfig:   true,
			wantDetected: true,
		},
		{
			name: "config directory alone marks config not installed",
			setup: func(t *testing.T, home, project string) {
				if err := os.MkdirAll(filepath.Join(project, ".cursor"), 0755); err != nil {
					t.Fatal(err)
				}
			},
			lookPath:     missingLookPath,
			targetID:     "cursor",
			wantStatus:   StatusConfigFound,
			wantConfig:   true,
			wantDetected: true,
		},
		{
			name: "shared .agents/skills only marks agents config",
			setup: func(t *testing.T, home, project string) {
				if err := os.MkdirAll(filepath.Join(project, ".agents", "skills"), 0755); err != nil {
					t.Fatal(err)
				}
			},
			lookPath:     missingLookPath,
			targetID:     "agents",
			wantStatus:   StatusConfigFound,
			wantConfig:   true,
			wantDetected: true,
		},
		{
			name: "shared .agents/skills does not mark codex detected",
			setup: func(t *testing.T, home, project string) {
				if err := os.MkdirAll(filepath.Join(home, ".agents", "skills"), 0755); err != nil {
					t.Fatal(err)
				}
			},
			lookPath:     missingLookPath,
			targetID:     "codex",
			wantStatus:   StatusNotInstalled,
			wantDetected: false,
		},
		{
			name: "shared .agents/skills does not mark antigravity detected",
			setup: func(t *testing.T, home, project string) {
				if err := os.MkdirAll(filepath.Join(project, ".agents", "skills"), 0755); err != nil {
					t.Fatal(err)
				}
			},
			lookPath:     missingLookPath,
			targetID:     "antigravity",
			wantStatus:   StatusNotInstalled,
			wantDetected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home, project := t.TempDir(), t.TempDir()
			t.Setenv("APPDATA", "")
			if tt.setup != nil {
				tt.setup(t, home, project)
			}
			got := DetectWith(home, project, tt.lookPath)
			var target *DetectedAgent
			for i := range got {
				if got[i].ID == tt.targetID {
					target = &got[i]
					break
				}
			}
			if target == nil {
				t.Fatalf("missing agent %q in detection results", tt.targetID)
			}
			if target.Status != tt.wantStatus {
				t.Fatalf("status = %q, want %q (%+v)", target.Status, tt.wantStatus, *target)
			}
			if target.BinaryPath != tt.wantBinary {
				t.Fatalf("binary path = %q, want %q", target.BinaryPath, tt.wantBinary)
			}
			if (target.ConfigPath != "") != tt.wantConfig {
				t.Fatalf("config path = %q, want non-empty=%v", target.ConfigPath, tt.wantConfig)
			}
			if target.Detected() != tt.wantDetected {
				t.Fatalf("Detected() = %v, want %v", target.Detected(), tt.wantDetected)
			}
		})
	}
}

func TestDetectDevinGlobalConfig(t *testing.T) {
	home, roaming := t.TempDir(), t.TempDir()
	t.Setenv("APPDATA", roaming)
	agent, ok := AgentByID("devin")
	if !ok {
		t.Fatal("devin missing from Supported")
	}
	devinConfig := filepath.Dir(agent.SkillDir(home, "", Global))
	if err := os.MkdirAll(devinConfig, 0755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" && filepath.Dir(devinConfig) != roaming {
		t.Fatalf("expected APPDATA parent %q, got %q", roaming, devinConfig)
	}
	got := DetectWith(home, "", nil)
	for _, d := range got {
		if d.ID == "devin" {
			if d.Status != StatusConfigFound || d.ConfigPath != devinConfig {
				t.Fatalf("devin detection = %+v, want config %q", d, devinConfig)
			}
			return
		}
	}
	t.Fatal("devin missing from DetectWith output")
}

func TestAgentByIDAndSharedConsumers(t *testing.T) {
	if a, ok := AgentByID("claude"); !ok || a.Name != "Claude Code" {
		t.Fatalf("AgentByID(claude) = %+v, %v", a, ok)
	}
	if _, ok := AgentByID("unknown"); ok {
		t.Fatal("AgentByID(unknown) unexpectedly succeeded")
	}

	home, project := "/tmp/home", "/tmp/project"
	gotIDs := func(agents []Agent) []string {
		ids := make([]string, 0, len(agents))
		for _, a := range agents {
			ids = append(ids, a.ID)
		}
		return ids
	}

	if got := gotIDs(SharedConsumers("codex", home, project, Global)); !reflect.DeepEqual(got, []string{"agents"}) {
		t.Fatalf("codex global SharedConsumers = %v, want [agents]", got)
	}
	if got := gotIDs(SharedConsumers("codex", home, project, Project)); !reflect.DeepEqual(got, []string{"agents", "antigravity"}) {
		t.Fatalf("codex project SharedConsumers = %v, want [agents antigravity]", got)
	}
	if got := SharedConsumers("claude", home, project, Global); len(got) != 0 {
		t.Fatalf("claude global SharedConsumers = %v, want empty", got)
	}
	if got := SharedConsumers("unknown", home, project, Global); len(got) != 0 {
		t.Fatalf("unknown SharedConsumers = %v, want empty", got)
	}
}
