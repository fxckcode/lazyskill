package agents

import (
	"os"
	"os/exec"
	"path/filepath"
)

type DetectionStatus string

const (
	StatusInstalled    DetectionStatus = "installed"
	StatusConfigFound  DetectionStatus = "config"
	StatusNotInstalled DetectionStatus = "not_installed"
)

type DetectedAgent struct {
	Agent       `json:"-"`
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	GlobalPath  string          `json:"global_path"`
	ProjectPath string          `json:"project_path"`
	Status      DetectionStatus `json:"status"`
	Binary      string          `json:"binary,omitempty"`
	BinaryPath  string          `json:"binary_path,omitempty"`
	ConfigPath  string          `json:"config_path,omitempty"`
	GlobalDir   string          `json:"global_dir,omitempty"`
	ProjectDir  string          `json:"project_dir,omitempty"`
}

func (d DetectedAgent) Detected() bool {
	return d.Status == StatusInstalled || d.Status == StatusConfigFound
}
func AgentByID(id string) (Agent, bool) {
	for _, a := range Supported {
		if a.ID == id {
			return a, true
		}
	}
	return Agent{}, false
}
func SharedConsumers(id, home, project, scope string) []Agent {
	a, ok := AgentByID(id)
	if !ok {
		return nil
	}
	dir := a.SkillDir(home, project, scope)
	if dir == "" {
		return nil
	}
	var out []Agent
	for _, b := range Supported {
		d := b.SkillDir(home, project, scope)
		if b.ID != id && d != "" && filepath.Clean(d) == filepath.Clean(dir) {
			out = append(out, b)
		}
	}
	return out
}
func Detect(home, project string) []DetectedAgent { return DetectWith(home, project, exec.LookPath) }
func DetectWith(home, project string, lookPath func(string) (string, error)) []DetectedAgent {
	type config struct{ bins, global, project []string }
	configs := map[string]config{
		"claude":      {[]string{"claude"}, []string{".claude"}, []string{".claude"}},
		"codex":       {[]string{"codex"}, []string{".codex"}, []string{".codex"}},
		"cursor":      {[]string{"cursor", "cursor-agent"}, []string{".cursor"}, []string{".cursor"}},
		"windsurf":    {[]string{"windsurf"}, []string{".codeium/windsurf"}, []string{".windsurf"}},
		"opencode":    {[]string{"opencode"}, []string{".config/opencode"}, []string{".opencode"}},
		"devin":       {[]string{"devin"}, nil, []string{".devin"}},
		"agents":      {nil, []string{".agents/skills"}, []string{".agents/skills"}},
		"antigravity": {[]string{"antigravity", "agy"}, []string{".gemini/config", ".gemini/antigravity"}, nil},
		"pi":          {[]string{"pi"}, []string{".pi/agent", ".pi"}, []string{".pi"}},
	}
	out := make([]DetectedAgent, 0, len(Supported))
	for _, a := range Supported {
		d := DetectedAgent{Agent: a, ID: a.ID, Name: a.Name, GlobalPath: a.GlobalPath, ProjectPath: a.ProjectPath, Status: StatusNotInstalled, GlobalDir: a.SkillDir(home, project, Global), ProjectDir: a.SkillDir(home, project, Project)}
		c := configs[a.ID]
		var paths []string
		if home != "" {
			for _, p := range c.global {
				paths = append(paths, filepath.Join(home, p))
			}
			if a.ID == "devin" && d.GlobalDir != "" {
				paths = append(paths, filepath.Dir(d.GlobalDir))
			}
		}
		if project != "" {
			for _, p := range c.project {
				paths = append(paths, filepath.Join(project, p))
			}
		}
		for _, p := range paths {
			if info, err := os.Stat(p); err == nil && info.IsDir() {
				d.ConfigPath = p
				d.Status = StatusConfigFound
				break
			}
		}
		if lookPath != nil {
			for _, b := range c.bins {
				if path, err := lookPath(b); err == nil && path != "" {
					d.Binary = b
					d.BinaryPath = path
					d.Status = StatusInstalled
					break
				}
			}
		}
		out = append(out, d)
	}
	return out
}
