package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type DeletedSkill struct {
	Key, CommitHash string
}

func (s *Store) DeletedSkills() ([]DeletedSkill, error) {
	return s.DeletedSkillsContext(context.Background())
}

func (s *Store) DeletedSkillsContext(ctx context.Context) ([]DeletedSkill, error) {
	result := []DeletedSkill{}
	if initialized, err := s.initialized(); !initialized || err != nil {
		return result, err
	}
	log, err := s.gitContext(ctx, "log", "--format=%H%x09%s", "--grep=^Delete skill ")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(log, "\n") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hash, subject, _ := strings.Cut(line, "\t")
		key, ok := strings.CutPrefix(subject, "Delete skill ")
		if !ok || seen[key] || validateName(key) != nil {
			continue
		}
		seen[key] = true
		if _, err := os.Lstat(filepath.Join(s.Path, key)); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if _, err := s.gitContext(ctx, "cat-file", "-e", hash+"^:"+key+"/SKILL.md"); err == nil {
			parent, err := s.revisionContext(ctx, hash+"^")
			if err != nil {
				return nil, err
			}
			result = append(result, DeletedSkill{key, parent})
		}
	}
	return result, nil
}

func (s *Store) RestoreDeletedSkill(key, commitHash string) error {
	return s.lock(func() error {
		if err := validateName(key); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(s.Path, key)); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				return os.ErrExist
			}
			return err
		}
		return s.checkoutVersion(key, commitHash)
	})
}
