package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fxckcode/lazyskill/internal/agents"
	"gopkg.in/yaml.v3"
)

func (s *Store) initialized() (bool, error) {
	_, err := os.Lstat(filepath.Join(s.Path, ".git"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) IsDirty(name string) (bool, error) {
	return s.IsDirtyContext(context.Background(), name)
}

func (s *Store) IsDirtyContext(ctx context.Context, name string) (bool, error) {
	if err := validateName(name); err != nil {
		return false, err
	}
	if ready, err := s.initialized(); err != nil || !ready {
		return false, err
	}
	out, err := s.gitContext(ctx, "--no-optional-locks", "status", "--porcelain", "--untracked-files=all", "--ignored=matching", "--", name)
	return out != "", err
}

func (s *Store) WorkingDiff(name string) (string, error) {
	return s.WorkingDiffContext(context.Background(), name)
}

func (s *Store) WorkingDiffContext(ctx context.Context, name string) (string, error) {
	if err := validateName(name); err != nil {
		return "", err
	}
	if ready, err := s.initialized(); err != nil || !ready {
		return "", err
	}
	diff, err := s.gitContext(ctx, "diff", "--no-ext-diff", "HEAD", "--", name)
	if err != nil {
		return "", err
	}
	status, err := s.gitContext(ctx, "--no-optional-locks", "status", "--porcelain", "--untracked-files=all", "--ignored=matching", "--", name)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(status, "\n") {
		if strings.HasPrefix(line, "?? ") || strings.HasPrefix(line, "!! ") {
			diff += "Untracked: " + line[3:] + "\n"
		}
	}
	return diff, nil
}

func (s *Store) DiffRange(name, from, to string) (string, error) {
	return s.DiffRangeContext(context.Background(), name, from, to)
}

func (s *Store) DiffRangeContext(ctx context.Context, name, from, to string) (string, error) {
	if err := validateName(name); err != nil {
		return "", err
	}
	if ready, err := s.initialized(); err != nil || !ready {
		return "", err
	}
	start, err := s.revisionContext(ctx, from)
	if err != nil {
		return "", err
	}
	end, err := s.revisionContext(ctx, to)
	if err != nil {
		return "", err
	}
	return s.gitContext(ctx, "diff", "--no-ext-diff", start, end, "--", name)
}

func (s *Store) CreateSkill(name, description string) (path string, err error) {
	if err := validateName(name); err != nil {
		return "", err
	}
	fields := struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}{name, description}
	yamlData, err := yaml.Marshal(fields)
	if err != nil {
		return "", err
	}
	path = filepath.Join(s.Path, name)
	err = s.lock(func() error {
		if err := s.ensureInit(); err != nil {
			return err
		}
		if err := os.Mkdir(path, 0700); err != nil {
			return fmt.Errorf("create skill %s: %w", name, err)
		}
		content := "---\n" + string(yamlData) + "---\n\n# " + name + "\n\nDescribe when to use this skill and what steps to follow.\n"
		if err := os.WriteFile(filepath.Join(path, "SKILL.md"), []byte(content), 0600); err != nil {
			return errors.Join(err, os.RemoveAll(path))
		}
		if err := s.commitSkill(name, "Create skill "+name); err != nil {
			return s.rollbackNew(name, err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return path, nil
}

func (s *Store) rollbackNew(name string, cause error) error {
	_, err := s.git("reset", "HEAD", "--", name)
	return errors.Join(cause, os.RemoveAll(filepath.Join(s.Path, name)), err)
}

func (s *Store) DeleteSkill(name, home, project string) error {
	return s.DeleteSkillWithOptions(name, home, project, false)
}

func (s *Store) DeleteSkillWithOptions(name, home, project string, force bool) error {
	return s.changeKey(name, "", home, project, force)
}

func (s *Store) RenameSkill(old, next, home, project string) error {
	return s.RenameSkillWithOptions(old, next, home, project, false)
}

func (s *Store) RenameSkillWithOptions(old, next, home, project string, force bool) error {
	if err := validateName(next); err != nil {
		return err
	}
	return s.changeKey(old, next, home, project, force)
}

func (s *Store) DuplicateSkill(src, dst string) (string, error) {
	for _, key := range []string{src, dst} {
		if err := validateName(key); err != nil {
			return "", err
		}
	}
	source, target := filepath.Join(s.Path, src), filepath.Join(s.Path, dst)
	err := s.lock(func() error {
		info, err := os.Lstat(source)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("stored skill is not a directory: %s", source)
		}
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				return fmt.Errorf("store path %s already exists", target)
			}
			return err
		}
		if err := s.ensureInit(); err != nil {
			return err
		}
		head, err := s.git("rev-parse", "HEAD")
		if err != nil {
			return err
		}
		tmp, err := os.MkdirTemp(s.Path, ".import-")
		if err != nil {
			return err
		}
		staged := filepath.Join(tmp, "skill")
		if err := os.Mkdir(staged, 0700); err != nil {
			return errors.Join(err, os.RemoveAll(tmp))
		}
		journal := mutationJournal{Head: head, Key: dst, Stage: filepath.Base(tmp)}
		if err := s.beginMutation(&journal); err != nil {
			return errors.Join(err, os.RemoveAll(tmp))
		}
		rollback := func(err error) error { return errors.Join(err, s.recoverMutation()) }
		if err := copyTree(source, staged); err != nil {
			return rollback(err)
		}
		manifest := filepath.Join(staged, "SKILL.md")
		_, content, mode, err := renamedManifest(manifest, dst)
		if err != nil {
			return rollback(err)
		}
		if err := replaceManifest(manifest, content, mode); err != nil {
			return rollback(err)
		}
		if err := os.Rename(staged, target); err != nil {
			return rollback(err)
		}
		if err := s.commitMutation(journal, "Duplicate skill "+src+" to "+dst); err != nil {
			return rollback(err)
		}
		return s.recoverMutation()
	})
	if err != nil {
		return "", err
	}
	return target, nil
}

func renamedManifest(path, name string) (original, updated []byte, mode os.FileMode, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, 0, fmt.Errorf("not a regular manifest: %s", path)
	}
	original, err = os.ReadFile(path)
	if err != nil {
		return nil, nil, 0, err
	}
	mode = info.Mode().Perm()
	lines := bytes.SplitAfter(original, []byte("\n"))
	body := original
	eol := "\n"
	fields := yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if bytes.Equal(bytes.TrimSpace(lines[0]), []byte("---")) {
		if bytes.HasSuffix(lines[0], []byte("\r\n")) {
			eol = "\r\n"
		}
		found := false
		for i := 1; i < len(lines); i++ {
			if !bytes.Equal(bytes.TrimSpace(lines[i]), []byte("---")) {
				continue
			}
			var doc yaml.Node
			if err := yaml.Unmarshal(bytes.Join(lines[1:i], nil), &doc); err != nil {
				return nil, nil, 0, err
			}
			if len(doc.Content) != 0 {
				fields = *doc.Content[0]
				if fields.Kind != yaml.MappingNode {
					return nil, nil, 0, errors.New("skill frontmatter must be a YAML mapping")
				}
			}
			body = bytes.Join(lines[i+1:], nil)
			found = true
			break
		}
		if !found {
			return nil, nil, 0, errors.New("skill frontmatter has no closing delimiter")
		}
	}
	value := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}
	replaced := false
	for i := 0; i < len(fields.Content); i += 2 {
		if fields.Content[i].Value == "name" {
			fields.Content[i+1] = value
			replaced = true
			break
		}
	}
	if !replaced {
		fields.Content = append(fields.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "name"}, value)
	}
	header, err := yaml.Marshal(&fields)
	if err != nil {
		return nil, nil, 0, err
	}
	updated = append([]byte("---"+eol+strings.ReplaceAll(string(header), "\n", eol)+"---"+eol), body...)
	return original, updated, mode, nil
}

func replaceManifest(path string, content []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".manifest-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(content)
	if err := errors.Join(err, tmp.Chmod(mode), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (s *Store) changeKey(old, next, home, project string, force bool) error {
	if err := validateName(old); err != nil {
		return err
	}
	return s.lock(func() error {
		source := filepath.Join(s.Path, old)
		info, err := os.Lstat(source)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("stored skill is not a directory: %s", source)
		}
		if dirty, err := s.IsDirty(old); err != nil || dirty {
			if err != nil {
				return err
			}
			return fmt.Errorf("skill %s has unsaved changes; save a snapshot first", old)
		}
		registry, err := s.readLinks()
		if err != nil {
			return err
		}
		if registry.incomplete && !force {
			return fmt.Errorf("%w; verify the links or pass --force to proceed", ErrIncompleteRegistry)
		}
		links, err := s.links(old, home, project, registry, next != "" && !force)
		if err != nil {
			return err
		}
		defer func() {
			for _, link := range links {
				link.root.Close()
			}
		}()
		if err := s.ensureInit(); err != nil {
			return err
		}
		target := filepath.Join(s.Path, next)
		head, err := s.git("rev-parse", "HEAD")
		if err != nil {
			return err
		}
		journal := mutationJournal{Head: head, Key: old, Next: next, Links: map[string]string{}}
		var updated []byte
		if next != "" {
			journal.Manifest, updated, journal.ManifestMode, err = renamedManifest(filepath.Join(source, "SKILL.md"), next)
			if err != nil {
				return err
			}
			if journal.Manifest == nil {
				journal.Manifest = []byte{}
			}
		}
		for _, link := range links {
			journal.Links[filepath.Join(link.root.Name(), link.path)] = link.oldTarget
		}
		msg := "Rename skill " + old + " to " + next
		if next == "" {
			tmp, err := os.MkdirTemp(filepath.Join(s.Path, ".git"), "delete-")
			if err != nil {
				return err
			}
			defer os.Remove(tmp)
			journal.Stage = filepath.Join(".git", filepath.Base(tmp))
			target, msg = filepath.Join(tmp, old), "Delete skill "+old
		}
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("store path %s already exists", target)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := s.beginMutation(&journal); err != nil {
			return err
		}
		rollback := func(cause error) error { return errors.Join(cause, s.recoverMutation()) }
		if err := os.Rename(source, target); err != nil {
			return rollback(err)
		}
		if next != "" {
			if err := replaceManifest(filepath.Join(target, "SKILL.md"), updated, journal.ManifestMode); err != nil {
				return rollback(err)
			}
		}
		for _, link := range links {
			if err := scopedRemoveLink(link.root, link.path); err != nil {
				return rollback(err)
			}
			if next != "" {
				newTarget, err := filepath.Abs(target)
				if err != nil {
					return rollback(err)
				}
				if link.manifest {
					newTarget = filepath.Join(newTarget, "SKILL.md")
				}
				if err := scopedSymlink(link.root, newTarget, link.path); err != nil {
					return rollback(err)
				}
			}
		}
		if err := s.commitMutation(journal, msg); err != nil {
			return rollback(err)
		}
		return s.recoverMutation()
	})
}

type managedLink struct {
	root            *os.Root
	path, oldTarget string
	manifest        bool
}

func (s *Store) links(name, home, project string, registry linkRegistry, requireCurrent bool) (links []managedLink, retErr error) {
	skills, err := agents.Scan(home, project, s.Path)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	defer func() {
		if retErr != nil {
			for _, link := range links {
				link.root.Close()
			}
		}
	}()
	var stale []string
	for full, key := range registry.links {
		if key != name {
			continue
		}
		root, path, err := registeredPath(full)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrInvalid) {
			stale = append(stale, full)
			continue
		}
		if err != nil {
			return links, err
		}
		actualKey, raw, err := s.linkKey(root, path)
		if err != nil || actualKey != name {
			root.Close()
			stale = append(stale, full)
			continue
		}
		resolved, err := resolvedAbs(full)
		if err != nil {
			root.Close()
			stale = append(stale, full)
			continue
		}
		seen[full] = true
		links = append(links, managedLink{root, path, raw, filepath.Base(resolved) == "SKILL.md"})
	}
	if requireCurrent && len(stale) > 0 {
		sort.Strings(stale)
		return links, fmt.Errorf("cannot rename %s: missing or stale registered links at %s; restore these paths or explicitly accept dangling links with rename --force", name, strings.Join(stale, ", "))
	}
	for _, skill := range skills {
		if !skill.InStore || filepath.Base(skill.StorePath) != name {
			continue
		}
		for _, inst := range skill.Installations {
			if !inst.PointsToStore || seen[inst.Path] {
				continue
			}
			boundary := home
			for _, agent := range agents.Supported {
				if agent.ID == inst.AgentID {
					boundary = agent.SkillBoundary(home, project, inst.Scope)
					break
				}
			}
			root, path, err := scopedPath(boundary, inst.Path)
			if err != nil {
				return links, err
			}
			fullPath := filepath.Join(root.Name(), path)
			if seen[fullPath] {
				root.Close()
				continue
			}
			resolved, err := filepath.EvalSymlinks(fullPath)
			if err != nil {
				root.Close()
				return links, err
			}
			seen[inst.Path], seen[fullPath] = true, true
			links = append(links, managedLink{root, path, inst.SymlinkTarget, filepath.Base(resolved) == "SKILL.md"})
		}
	}
	return links, nil
}
