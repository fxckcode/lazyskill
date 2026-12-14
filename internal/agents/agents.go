package agents

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
	{"codex", "Codex", ".agents/skills", ".agents/skills"},
	{"cursor", "Cursor", ".cursor/skills", ".cursor/skills"},
	{"windsurf", "Windsurf", ".codeium/windsurf/skills", ".windsurf/skills"},
	{"opencode", "OpenCode", ".config/opencode/skills", ".opencode/skills"},
	{"devin", "Devin", ".config/devin/skills", ".devin/skills"},
	{"agents", ".agents", ".agents/skills", ".agents/skills"},
	{"antigravity", "Antigravity", ".gemini/config/skills", ".agents/skills"},
	{"pi", "Pi", ".pi/agent/skills", ".pi/skills"},
}

func (a Agent) SkillDir(homeDir, projectDir, scope string) string {
	return a.skillDir(homeDir, projectDir, scope, runtime.GOOS, os.Getenv("APPDATA"))
}

func (a Agent) SkillBoundary(home, project, scope string) string {
	if scope == Project {
		return project
	}
	if a.ID == "devin" && runtime.GOOS == "windows" {
		if path := os.Getenv("APPDATA"); filepath.IsAbs(path) && path != filepath.Join(home, "AppData", "Roaming") {
			return path
		}
	}
	return home
}

func (a Agent) skillDir(homeDir, projectDir, scope, goos, appData string) string {
	if scope == Global && a.ID == "devin" && goos == "windows" {
		if !filepath.IsAbs(appData) && homeDir != "" {
			appData = filepath.Join(homeDir, "AppData", "Roaming")
		}
		if filepath.IsAbs(appData) {
			return filepath.Join(appData, "devin", "skills")
		}
		return ""
	}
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
	Broken               bool
	BrokenReason         string
}

type Skill struct {
	Name, Description, Content string
	InStore                    bool
	StorePath                  string
	Installations              []Installation
	Version                    string `json:",omitempty"`
}

// CanonicalSkillsDir returns the .agents/skills directory of a scope, where the
// skills CLI keeps the files of the skills it links into agent directories. It
// returns "" when the scope or its base directory is unknown.
func CanonicalSkillsDir(homeDir, projectDir, scope string) string {
	base := ""
	switch scope {
	case Global:
		base = homeDir
	case Project:
		base = projectDir
	}
	if base == "" {
		return ""
	}
	return filepath.Join(base, ".agents", "skills")
}

func (s Skill) Identity() string {
	if s.InStore {
		return s.StorePath
	}
	if len(s.Installations) != 0 {
		return s.Installations[0].Path
	}
	return s.Name
}

// StoreKeyForTarget accepts either a skill directory or its standalone manifest.
func StoreKeyForTarget(root, target string) string {
	if root == "" {
		return ""
	}
	root, err := canonicalPath(root)
	if err != nil {
		return ""
	}
	target, err = canonicalPath(target)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return ""
	}
	key, child, nested := strings.Cut(rel, string(filepath.Separator))
	if key == ".git" || (nested && child != "SKILL.md") {
		return ""
	}
	return key
}

func canonicalPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	resolved, err = canonicalPath(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(path)), nil
}

func Scan(homeDir, projectDir, storeDir string) ([]Skill, error) {
	return ScanContext(context.Background(), homeDir, projectDir, storeDir)
}

func ScanContext(ctx context.Context, homeDir, projectDir, storeDir string) ([]Skill, error) {
	var skills []*Skill
	storedByKey := make(map[string]*Skill)
	storedByName := make(map[string][]*Skill)
	type localIdentity struct{ name, content string }
	localSkills := make(map[localIdentity]*Skill)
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
		} else {
			storeRoot, err = filepath.Abs(storeDir)
			if err != nil {
				return nil, err
			}
		}
	}

	collect := func(dir, agentID, scope string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if dir == "" {
			return nil
		}
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			if info, statErr := os.Stat(dir); statErr == nil && !info.IsDir() {
				return fmt.Errorf("skill directory is not a directory: %s", dir)
			}
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.Name() == ".git" {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			installation := Installation{AgentID: agentID, Scope: scope, Path: path}
			linkedKey := ""
			recordBroken := func(err error) {
				if agentID == "" {
					return
				}
				installation.Broken, installation.BrokenReason = true, err.Error()
				target := installation.SymlinkTarget
				if target != "" && !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(path), target)
				}
				if target, absErr := filepath.Abs(target); absErr == nil && installation.SymlinkTarget != "" {
					linkedKey = StoreKeyForTarget(storeRoot, target)
				}
				skill := storedByKey[linkedKey]
				if skill == nil {
					name := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
					skill = &Skill{Name: name}
					skills = append(skills, skill)
				}
				skill.Installations = append(skill.Installations, installation)
			}
			info, err := os.Lstat(path)
			if err != nil {
				recordBroken(err)
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				installation.IsSymlink = true
				installation.SymlinkTarget, err = os.Readlink(path)
				if err != nil {
					recordBroken(err)
					continue
				}
				resolved, err := filepath.EvalSymlinks(path)
				if err != nil {
					recordBroken(err)
					continue
				}
				if storeRoot != "" {
					resolved, err = filepath.Abs(resolved)
					if err != nil {
						return err
					}
					linkedKey = StoreKeyForTarget(storeRoot, resolved)
					installation.PointsToStore = linkedKey != "" && storedByKey[linkedKey] != nil
				}
				info, err = os.Stat(resolved)
				if err != nil {
					recordBroken(err)
					continue
				}
			}

			file, fallback := path, entry.Name()
			if info.IsDir() {
				file = filepath.Join(path, "SKILL.md")
				info, err = os.Stat(file)
				if errors.Is(err, os.ErrNotExist) {
					if installation.IsSymlink {
						recordBroken(err)
					}
					continue
				}
				if err != nil {
					recordBroken(err)
					continue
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
				recordBroken(err)
				continue
			}
			name, description, version := metadata(content, fallback)
			if agentID == "" {
				skill := &Skill{Name: name, Description: description, Version: version, Content: string(content), InStore: true, StorePath: path}
				storedByKey[entry.Name()] = skill
				storedByName[name] = append(storedByName[name], skill)
				skills = append(skills, skill)
				continue
			}
			skill := storedByKey[linkedKey]
			if skill == nil {
				key := localIdentity{name, string(content)}
				skill = localSkills[key]
				if skill == nil {
					skill = &Skill{Name: name, Description: description, Version: version, Content: string(content)}
					localSkills[key] = skill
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

func ReadSkillPath(path string) (Skill, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Skill{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Skill{}, err
	}
	file, fallback := abs, filepath.Base(abs)
	if info.IsDir() {
		file = filepath.Join(abs, "SKILL.md")
	} else if strings.EqualFold(filepath.Ext(abs), ".md") && info.Mode().IsRegular() {
		fallback = strings.TrimSuffix(fallback, filepath.Ext(fallback))
	} else {
		return Skill{}, fmt.Errorf("not a skill directory or Markdown file: %s", abs)
	}
	content, err := os.ReadFile(file)
	if err != nil {
		return Skill{}, err
	}
	name, description, version := metadata(content, fallback)
	return Skill{Name: name, Description: description, Version: version, Content: string(content), Installations: []Installation{{Path: abs}}}, nil
}

func metadata(content []byte, fallback string) (name, description, version string) {
	lines := bytes.Split(content, []byte("\n"))
	if !bytes.Equal(bytes.TrimSpace(lines[0]), []byte("---")) {
		return fallback, "", ""
	}
	for i := 1; i < len(lines); i++ {
		if string(bytes.TrimRight(lines[i], "\r \t")) == "---" {
			// Version fields are decoded as nodes so that an unexpected shape
			// never hides the name, and "1.0" keeps its spelling.
			var fields struct {
				Name        string
				Description string
				Version     yaml.Node
				Metadata    yaml.Node
			}
			if yaml.Unmarshal(bytes.Join(lines[1:i], []byte("\n")), &fields) == nil {
				if version = scalarVersion(&fields.Version); version == "" {
					var nested struct{ Version yaml.Node }
					if fields.Metadata.Decode(&nested) == nil {
						version = scalarVersion(&nested.Version)
					}
				}
				if name := strings.TrimSpace(fields.Name); name != "" {
					return name, fields.Description, version
				}
				return fallback, fields.Description, version
			}
			break
		}
	}
	return fallback, "", ""
}

// scalarVersion returns the text of a string or number node, and "" otherwise.
func scalarVersion(node *yaml.Node) string {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node == nil || node.Kind != yaml.ScalarNode {
		return ""
	}
	switch node.ShortTag() {
	case "!!null", "!!bool":
		return ""
	}
	return strings.TrimSpace(node.Value)
}
