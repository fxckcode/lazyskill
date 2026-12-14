package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	if err := validateName(name); err != nil {
		return "", err
	}
	if ready, err := s.initialized(); err != nil || !ready {
		return "", err
	}
	diff, err := s.git("diff", "--no-ext-diff", "HEAD", "--", name)
	if err != nil {
		return "", err
	}
	status, err := s.git("--no-optional-locks", "status", "--porcelain", "--untracked-files=all", "--ignored=matching", "--", name)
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
	if err := validateName(name); err != nil {
		return "", err
	}
	if ready, err := s.initialized(); err != nil || !ready {
		return "", err
	}
	start, err := s.revision(from)
	if err != nil {
		return "", err
	}
	end, err := s.revision(to)
	if err != nil {
		return "", err
	}
	return s.git("diff", "--no-ext-diff", start, end, "--", name)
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
	return s.changeKey(name, "", home, project)
}

func (s *Store) RenameSkill(old, next, home, project string) error {
	if err := validateName(next); err != nil {
		return err
	}
	return s.changeKey(old, next, home, project)
}

func (s *Store) changeKey(old, next, home, project string) error {
	if err := validateName(old); err != nil {
		return err
	}
	return s.lock(func() error {
		if err := s.ensureInit(); err != nil {
			return err
		}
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
		links, err := s.links(old, home, project)
		if err != nil {
			return err
		}
		defer func() {
			for _, link := range links {
				link.root.Close()
			}
		}()
		target := filepath.Join(s.Path, next)
		msg, keys := "Rename skill "+old+" to "+next, []string{next}
		if next == "" {
			tmp, err := os.MkdirTemp(filepath.Join(s.Path, ".git"), "delete-")
			if err != nil {
				return err
			}
			defer os.Remove(tmp)
			target, msg, keys = filepath.Join(tmp, old), "Delete skill "+old, nil
		}
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("store path %s already exists", target)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(source, target); err != nil {
			return err
		}
		changed := 0
		rollback := func(cause error) error {
			result := errors.Join(cause, os.Rename(target, source))
			for _, link := range links[:changed] {
				if next != "" {
					if err := scopedRemoveLink(link.root, link.path); err != nil && !errors.Is(err, os.ErrNotExist) {
						result = errors.Join(result, err)
					}
				}
				result = errors.Join(result, scopedSymlink(link.root, link.oldTarget, link.path))
			}
			_, err := s.git(append([]string{"reset", "HEAD", "--", old}, keys...)...)
			return errors.Join(result, err)
		}
		for _, link := range links {
			if err := scopedRemoveLink(link.root, link.path); err != nil {
				return rollback(err)
			}
			changed++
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
		if err := s.commitSkill(old, msg, keys...); err != nil {
			return rollback(err)
		}
		if next == "" {
			return os.RemoveAll(target)
		}
		return nil
	})
}

type managedLink struct {
	root            *os.Root
	path, oldTarget string
	manifest        bool
}

func (s *Store) links(name, home, project string) (links []managedLink, retErr error) {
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
	for _, skill := range skills {
		if !skill.InStore || filepath.Base(skill.StorePath) != name {
			continue
		}
		for _, inst := range skill.Installations {
			if !inst.PointsToStore || seen[inst.Path] {
				continue
			}
			boundary := home
			if inst.Scope == agents.Project {
				boundary = project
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
