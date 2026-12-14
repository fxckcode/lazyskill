package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
)

// DiscoveredSkill is a skill folder found in a checked out repository.
type DiscoveredSkill struct {
	Name, Description, Version string
	// SkillPath is the "/"-separated path of SKILL.md inside the repository.
	SkillPath string
	// FolderPath is the folder of SkillPath, or "" for the repository root.
	FolderPath string
	AbsDir     string
}

var (
	ErrNoSkillsFound          = errors.New("no skills found in the repository")
	ErrMultipleSkills         = errors.New("multiple skills found")
	ErrSkillDeletedUpstream   = errors.New("skill no longer exists upstream")
	ErrAmbiguousSkillLocation = errors.New("skill location is ambiguous upstream")
)

// MultipleSkillsError carries the skills a caller has to choose from.
type MultipleSkillsError struct{ Skills []DiscoveredSkill }

func (e *MultipleSkillsError) Error() string {
	return fmt.Sprintf("%v; choose one with --skill NAME (or name its subpath): %s", ErrMultipleSkills, describeSkills(e.Skills))
}

func (e *MultipleSkillsError) Unwrap() error { return ErrMultipleSkills }

func describeSkills(skills []DiscoveredSkill) string {
	names := make([]string, len(skills))
	for i, skill := range skills {
		folder := skill.FolderPath
		if folder == "" {
			folder = "."
		}
		names[i] = fmt.Sprintf("%s (%s)", skill.Name, folder)
	}
	// Names and paths come from the repository and are printed to terminals.
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.Join(names, ", "))
}

const (
	containerDepth = 3
	fallbackDepth  = 5
)

var skillContainers = []string{
	"skills", "skills/.curated", "skills/.experimental", "skills/.system", ".agents/skills",
	".claude/skills", ".cursor/skills", ".windsurf/skills", ".opencode/skills", ".devin/skills", ".pi/skills",
}

var skippedDirs = []string{".git", "node_modules", "__pycache__", "__pypackages__", "dist", "build", ".next", ".venv", "venv"}

// DiscoverRepoSkills lists the skills of a checked out repository, or of one of
// its subpaths, sorted by path. Links that leave the repository or enter .git are
// ignored, and a SKILL.md at the searched folder hides the skills below it.
func DiscoverRepoSkills(repoRoot, subpath string) ([]DiscoveredSkill, error) {
	root, err := skillslock.ResolveReal(repoRoot)
	if err != nil {
		return nil, err
	}
	subpath, err = cleanSubpath(subpath)
	if err != nil {
		return nil, err
	}
	base := root
	if subpath != "" {
		base, err = skillslock.ResolveReal(filepath.Join(root, filepath.FromSlash(subpath)))
		if err != nil || !insideRepository(root, base) {
			return nil, fmt.Errorf("%w: subpath %q is not a folder of the repository", ErrNoSkillsFound, subpath)
		}
		if info, err := os.Stat(base); err != nil {
			return nil, err
		} else if !info.IsDir() {
			if !strings.EqualFold(filepath.Base(base), "SKILL.md") {
				return nil, fmt.Errorf("%w: subpath %q is not a folder of the repository", ErrNoSkillsFound, subpath)
			}
			base = filepath.Dir(base)
		}
	}
	if skill, ok := readRepoSkill(root, base); ok {
		return []DiscoveredSkill{skill}, nil
	}
	finder := &skillFinder{root: root}
	for _, container := range skillContainers {
		finder.walk(filepath.Join(base, filepath.FromSlash(container)), containerDepth)
	}
	for _, container := range manifestContainers(root) {
		if dir := filepath.Join(root, filepath.FromSlash(container)); containsPath(base, dir) {
			finder.walk(dir, containerDepth)
		}
	}
	if subpath != "" {
		finder.walk(base, containerDepth)
	}
	if len(finder.skills) == 0 {
		finder.walk(base, fallbackDepth)
	}
	if len(finder.skills) == 0 {
		return nil, ErrNoSkillsFound
	}
	return finder.sorted(), nil
}

// ResolveRelocatedSkill finds the skill recorded at lockedSkillPath, following
// it when it moved. It never guesses between candidates.
func ResolveRelocatedSkill(repoRoot, lockedSkillPath, skillName string) (DiscoveredSkill, error) {
	root, err := skillslock.ResolveReal(repoRoot)
	if err != nil {
		return DiscoveredSkill{}, err
	}
	locked, err := cleanSubpath(lockedSkillPath)
	if err != nil {
		return DiscoveredSkill{}, err
	}

	// The recorded folder is checked on its own: it may be outside the searched
	// directories or hidden by a SKILL.md at the root.
	var direct []DiscoveredSkill
	if strings.EqualFold(path.Base(locked), "SKILL.md") {
		if skill, ok := readRepoSkill(root, filepath.Join(root, filepath.FromSlash(path.Dir(locked)))); ok {
			if skill.SkillPath == locked {
				return skill, nil
			}
			direct = append(direct, skill)
		}
	}

	finder := &skillFinder{root: root}
	if skill, ok := readRepoSkill(root, root); ok {
		finder.add(skill)
	}
	nested := len(finder.skills)
	for _, container := range append(slices.Clone(skillContainers), manifestContainers(root)...) {
		finder.walk(filepath.Join(root, filepath.FromSlash(container)), containerDepth)
	}
	walkedRepository := len(finder.skills) == nested
	if walkedRepository {
		finder.walkBelow(root, fallbackDepth)
	}
	for _, skill := range direct {
		finder.add(skill)
	}

	var byPath []DiscoveredSkill
	for _, skill := range finder.sorted() {
		if skill.SkillPath == locked {
			return skill, nil
		}
		if strings.EqualFold(skill.SkillPath, locked) {
			byPath = append(byPath, skill)
		}
	}
	if len(byPath) == 1 {
		return byPath[0], nil
	}

	named := func() (matches []DiscoveredSkill) {
		if skillName == "" {
			return nil
		}
		wanted := skillslock.SanitizeName(skillName)
		for _, skill := range finder.sorted() {
			if skillslock.SanitizeName(skill.Name) == wanted {
				matches = append(matches, skill)
			}
		}
		return matches
	}
	matches := named()
	if len(matches) == 0 && !walkedRepository {
		finder.walkBelow(root, fallbackDepth)
		matches = named()
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return DiscoveredSkill{}, fmt.Errorf("%w: %q was recorded at %s", ErrSkillDeletedUpstream, skillName, locked)
	default:
		return DiscoveredSkill{}, fmt.Errorf("%w: %q matches %s", ErrAmbiguousSkillLocation, skillName, describeSkills(matches))
	}
}

// exportSkillFolder copies a folder of a checked out repository into dest, which
// must not exist. Links inside the folder stay links, links to other files of
// the repository are copied, and links leaving the repository are refused.
func exportSkillFolder(repoRoot, folder, dest string) error {
	root, err := skillslock.ResolveReal(repoRoot)
	if err != nil {
		return err
	}
	source, err := skillslock.ResolveReal(filepath.Join(root, filepath.FromSlash(folder)))
	if err != nil {
		return err
	}
	if !insideRepository(root, source) {
		return fmt.Errorf("skill folder %q is outside the repository", folder)
	}
	exporter := skillExporter{root: root, skill: source}
	if err := exporter.copy(source, dest, nil); err != nil {
		return err
	}
	// The store requires the canonical spelling.
	entries, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	variant := ""
	for _, entry := range entries {
		if entry.Name() == "SKILL.md" {
			return nil
		}
		if strings.EqualFold(entry.Name(), "SKILL.md") {
			variant = entry.Name()
		}
	}
	if variant == "" {
		return nil
	}
	return os.Rename(filepath.Join(dest, variant), filepath.Join(dest, "SKILL.md"))
}

type skillExporter struct{ root, skill string }

func (e skillExporter) copy(dir, dest string, ancestors []os.FileInfo) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(ancestors, func(ancestor os.FileInfo) bool { return os.SameFile(ancestor, info) }) {
		return fmt.Errorf("skill folder contains a link cycle at %s", e.relative(dir))
	}
	ancestors = append(slices.Clip(ancestors), info)
	if err := os.Mkdir(dest, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), ".git") {
			continue
		}
		file, target := filepath.Join(dir, entry.Name()), filepath.Join(dest, entry.Name())
		info, err := os.Lstat(file)
		if err != nil {
			return err
		}
		link, isLink, err := skillslock.ReadLinkIfLink(info, file)
		if err != nil {
			return err
		}
		if isLink {
			err = e.copyLink(file, link, target, ancestors)
		} else if info.IsDir() {
			err = e.copy(file, target, ancestors)
		} else if info.Mode().IsRegular() {
			err = copyFile(file, target)
		} else {
			err = fmt.Errorf("unsupported file type: %s", e.relative(file))
		}
		if err != nil {
			return err
		}
	}
	return os.Chmod(dest, info.Mode().Perm()|0700)
}

func (e skillExporter) copyLink(file, link, target string, ancestors []os.FileInfo) error {
	dir := filepath.Dir(file)
	leaves := fmt.Errorf("%s links outside the repository", e.relative(file))
	resolved, err := skillslock.ResolveReal(file)
	if errors.Is(err, os.ErrNotExist) {
		// A broken link is kept only when it cannot point out of the folder.
		if filepath.IsAbs(link) || !containsPath(e.skill, filepath.Join(dir, link)) {
			return leaves
		}
		return os.Symlink(link, target)
	}
	if err != nil {
		return err
	}
	if !insideRepository(e.root, resolved) {
		return leaves
	}
	if containsPath(e.skill, resolved) && containsPath(e.skill, dir) {
		relative, err := filepath.Rel(dir, resolved)
		if err != nil {
			return err
		}
		return os.Symlink(relative, target)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return e.copy(resolved, target, ancestors)
	}
	return copyFile(resolved, target)
}

func (e skillExporter) relative(file string) string {
	rel, err := filepath.Rel(e.root, file)
	if err != nil {
		return file
	}
	return filepath.ToSlash(rel)
}

// selectSkill picks the skill named by filter, or the only one when filter is
// empty.
func selectSkill(skills []DiscoveredSkill, filter string) (DiscoveredSkill, error) {
	matches := skills
	if filter != "" {
		matches = nil
		wanted := skillslock.SanitizeName(filter)
		for _, skill := range skills {
			if strings.EqualFold(skill.Name, filter) || skillslock.SanitizeName(skill.Name) == wanted ||
				(skill.FolderPath != "" && strings.EqualFold(path.Base(skill.FolderPath), filter)) {
				matches = append(matches, skill)
			}
		}
		if len(matches) == 0 {
			return DiscoveredSkill{}, fmt.Errorf("%w: no skill named %q; available: %s", ErrNoSkillsFound, filter, describeSkills(skills))
		}
	}
	if len(matches) > 1 {
		return DiscoveredSkill{}, &MultipleSkillsError{Skills: matches}
	}
	return matches[0], nil
}

// insideRepository reports whether a resolved path belongs to the repository and
// is not Git metadata.
func insideRepository(root, resolved string) bool {
	rel, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	return !slices.ContainsFunc(strings.Split(filepath.ToSlash(rel), "/"), func(part string) bool {
		return strings.EqualFold(part, ".git")
	})
}

// readRepoSkill describes dir when it holds a SKILL.md of the repository.
func readRepoSkill(root, dir string) (DiscoveredSkill, bool) {
	real, err := skillslock.ResolveReal(dir)
	if err != nil || !insideRepository(root, real) {
		return DiscoveredSkill{}, false
	}
	entries, err := os.ReadDir(real)
	if err != nil {
		return DiscoveredSkill{}, false
	}
	name := ""
	for _, entry := range entries {
		if entry.Name() == "SKILL.md" {
			name = entry.Name()
			break
		}
		if strings.EqualFold(entry.Name(), "SKILL.md") {
			name = entry.Name()
		}
	}
	if name == "" {
		return DiscoveredSkill{}, false
	}
	file, err := skillslock.ResolveReal(filepath.Join(real, name))
	if err != nil || !insideRepository(root, file) {
		return DiscoveredSkill{}, false
	}
	if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
		return DiscoveredSkill{}, false
	}
	read, err := agents.ReadSkillPath(file)
	if err != nil {
		return DiscoveredSkill{}, false
	}
	// Without a frontmatter name a skill is named after its folder.
	if read.Name == strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)) {
		read.Name = filepath.Base(real)
	}
	rel, err := filepath.Rel(root, real)
	if err != nil {
		return DiscoveredSkill{}, false
	}
	folder := filepath.ToSlash(rel)
	if folder == "." {
		folder = ""
	}
	return DiscoveredSkill{
		Name: read.Name, Description: read.Description, Version: read.Version,
		SkillPath: path.Join(folder, name), FolderPath: folder, AbsDir: real,
	}, true
}

type skillFinder struct {
	root   string
	skills []DiscoveredSkill
}

func (f *skillFinder) add(skill DiscoveredSkill) {
	if !slices.ContainsFunc(f.skills, func(known DiscoveredSkill) bool { return known.AbsDir == skill.AbsDir }) {
		f.skills = append(f.skills, skill)
	}
}

func (f *skillFinder) sorted() []DiscoveredSkill {
	result := slices.Clone(f.skills)
	slices.SortFunc(result, func(a, b DiscoveredSkill) int { return strings.Compare(a.SkillPath, b.SkillPath) })
	return result
}

// walk collects the skill at dir, or the skills up to depth levels below it.
func (f *skillFinder) walk(dir string, depth int) {
	if skill, ok := readRepoSkill(f.root, dir); ok {
		f.add(skill)
		return
	}
	f.walkBelow(dir, depth)
}

func (f *skillFinder) walkBelow(dir string, depth int) {
	real, err := skillslock.ResolveReal(dir)
	if depth == 0 || err != nil || !insideRepository(f.root, real) {
		return
	}
	entries, err := os.ReadDir(real)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if slices.ContainsFunc(skippedDirs, func(skipped string) bool { return strings.EqualFold(skipped, entry.Name()) }) {
			continue
		}
		child := filepath.Join(real, entry.Name())
		if info, err := os.Stat(child); err == nil && info.IsDir() {
			f.walk(child, depth-1)
		}
	}
}

// manifestContainers returns the extra skill folders named by skills.sh.json.
func manifestContainers(root string) []string {
	file, err := skillslock.ResolveReal(filepath.Join(root, "skills.sh.json"))
	if err != nil || !insideRepository(root, file) {
		return nil
	}
	if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var manifest struct {
		Paths []string `json:"paths"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return nil
	}
	var containers []string
	for _, entry := range manifest.Paths {
		rest, relative := strings.CutPrefix(entry, "./")
		if !relative {
			continue
		}
		if cleaned, err := cleanSubpath(rest); err == nil && cleaned != "" {
			containers = append(containers, cleaned)
		}
	}
	return containers
}
