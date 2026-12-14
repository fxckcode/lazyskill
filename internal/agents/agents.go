package agents

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	Global  = "global"
	Project = "project"
)

type Agent struct {
	ID, Name                string
	GlobalPath, ProjectPath string
}

var Supported = []Agent{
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

func (a Agent) SkillDir(homeDir, projectDir, scope string) string {
	switch {
	case scope == Global && homeDir != "":
		return filepath.Join(homeDir, a.GlobalPath)
	case scope == Project && projectDir != "":
		return filepath.Join(projectDir, a.ProjectPath)
	default:
		return ""
	}
}

type Installation struct {
	AgentID, Scope, Path string
	IsSymlink            bool
	SymlinkTarget        string
	PointsToStore        bool
}

type Skill struct {
	Name, Description, Content string
	InStore                    bool
	StorePath                  string
	Installations              []Installation
}

func Scan(homeDir, projectDir, storeDir string) ([]Skill, error) {
	var skills []*Skill
	storedByKey := make(map[string]*Skill)
	storedByName := make(map[string][]*Skill)
	localByName := make(map[string]*Skill)
	storeRoot := ""
	if storeDir != "" {
		resolved, err := filepath.EvalSymlinks(storeDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err == nil {
			storeRoot, err = filepath.Abs(resolved)
			if err != nil {
				return nil, err
			}
		}
	}

	collect := func(dir, agentID, scope string) error {
		if dir == "" {
			return nil
		}
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Name() == ".git" {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			installation := Installation{AgentID: agentID, Scope: scope, Path: path}
			linkedKey := ""
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				installation.IsSymlink = true
				installation.SymlinkTarget, err = os.Readlink(path)
				if err != nil {
					return err
				}
				resolved, err := filepath.EvalSymlinks(path)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				if storeRoot != "" {
					resolved, err = filepath.Abs(resolved)
					if err != nil {
						return err
					}
					rel, err := filepath.Rel(storeRoot, resolved)
					installation.PointsToStore = err == nil && rel != "." && rel != ".." &&
						!strings.HasPrefix(rel, ".."+string(filepath.Separator))
					if installation.PointsToStore {
						linkedKey, _, _ = strings.Cut(rel, string(filepath.Separator))
					}
				}
				info, err = os.Stat(resolved)
				if err != nil {
					return err
				}
			}

			file, fallback := path, entry.Name()
			if info.IsDir() {
				file = filepath.Join(path, "SKILL.md")
				info, err = os.Stat(file)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
			} else {
				ext := filepath.Ext(fallback)
				if !strings.EqualFold(ext, ".md") {
					continue
				}
				fallback = strings.TrimSuffix(fallback, ext)
			}
			if !info.Mode().IsRegular() {
				continue
			}
			content, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			name, description := metadata(content, fallback)
			if agentID == "" {
				skill := &Skill{Name: name, Description: description, Content: string(content), InStore: true, StorePath: path}
				storedByKey[entry.Name()] = skill
				storedByName[name] = append(storedByName[name], skill)
				skills = append(skills, skill)
				continue
			}
			skill := storedByKey[linkedKey]
			if candidates := storedByName[name]; skill == nil && len(candidates) == 1 {
				skill = candidates[0]
			}
			if skill == nil {
				skill = localByName[name]
				if skill == nil {
					skill = &Skill{Name: name, Description: description, Content: string(content)}
					localByName[name] = skill
					skills = append(skills, skill)
				}
			}
			skill.Installations = append(skill.Installations, installation)
		}
		return nil
	}

	if err := collect(storeDir, "", ""); err != nil {
		return nil, fmt.Errorf("scan skill store: %w", err)
	}
	for _, agent := range Supported {
		for _, scope := range []string{Global, Project} {
			if err := collect(agent.SkillDir(homeDir, projectDir, scope), agent.ID, scope); err != nil {
				return nil, fmt.Errorf("scan %s %s skills: %w", agent.Name, scope, err)
			}
		}
	}

	for _, sameName := range storedByName {
		if len(sameName) > 1 {
			for _, skill := range sameName {
				skill.Name = filepath.Base(skill.StorePath)
			}
		}
	}
	result := make([]Skill, 0, len(skills))
	for _, skill := range skills {
		result = append(result, *skill)
	}
	sort.SliceStable(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

func metadata(content []byte, fallback string) (string, string) {
	lines := bytes.Split(content, []byte("\n"))
	if !bytes.Equal(bytes.TrimSpace(lines[0]), []byte("---")) {
		return fallback, ""
	}
	for i := 1; i < len(lines); i++ {
		if string(bytes.TrimRight(lines[i], "\r \t")) == "---" {
			var fields struct {
				Name        string
				Description string
			}
			if yaml.Unmarshal(bytes.Join(lines[1:i], []byte("\n")), &fields) == nil {
				if name := strings.TrimSpace(fields.Name); name != "" {
					return name, fields.Description
				}
				return fallback, fields.Description
			}
			break
		}
	}
	return fallback, ""
}
