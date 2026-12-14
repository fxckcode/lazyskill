package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fxckcode/lazyskill/internal/agents"
)

func (s *Store) linksIn(dir, boundary, key string) ([]string, error) {
	root, path, err := scopedPath(boundary, filepath.Join(dir, ".probe"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	parent := filepath.Dir(path)
	file, err := root.Open(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	entries, err := file.ReadDir(-1)
	file.Close()
	if err != nil {
		return nil, err
	}
	storePath, err := resolvedAbs(s.Path)
	if err != nil {
		return nil, err
	}
	var matches []string
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		link := filepath.Join(root.Name(), parent, entry.Name())
		target, err := filepath.EvalSymlinks(link)
		if err == nil && agents.StoreKeyForTarget(storePath, target) == key {
			matches = append(matches, entry.Name())
		}
	}
	return matches, nil
}

func agentPath(dir, name string, create bool, boundary []string) (*os.Root, string, error) {
	if len(boundary) > 0 {
		root, path, err := scopedPath(boundary[0], filepath.Join(dir, name))
		if err == nil && create {
			if err = root.MkdirAll(filepath.Dir(path), 0755); err != nil {
				root.Close()
			}
		}
		return root, path, err
	}
	if create {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, "", err
		}
	}
	dir, err := resolvedAbs(dir)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(dir)
	return root, name, err
}

func stageSourceLink(root *os.Root, source, destination string, record func(string) error) (func(bool) error, error) {
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, err
	}
	tmp := filepath.Join(filepath.Dir(source), ".lazyskill-"+hex.EncodeToString(suffix[:]))
	if err := record(tmp); err != nil {
		return nil, err
	}
	if err := root.Mkdir(tmp, 0700); err != nil {
		return nil, err
	}
	link, backup := filepath.Join(tmp, "link"), filepath.Join(tmp, "backup")
	if err := scopedSymlink(root, destination, link); err != nil {
		return nil, errors.Join(err, root.RemoveAll(tmp))
	}
	if err := root.Rename(source, backup); err != nil {
		return nil, errors.Join(err, root.RemoveAll(tmp))
	}
	linked := false
	finish := func(commit bool) error {
		if !commit {
			if linked {
				if err := scopedRemoveLink(root, source); err != nil {
					return fmt.Errorf("source backup at %s: %w", filepath.Join(root.Name(), backup), err)
				}
			}
			if err := root.Rename(backup, source); err != nil {
				return fmt.Errorf("source backup at %s: %w", filepath.Join(root.Name(), backup), err)
			}
		}
		return root.RemoveAll(tmp)
	}
	if err := root.Rename(link, source); err != nil {
		return nil, errors.Join(err, finish(false))
	}
	linked = true
	return finish, nil
}

func scopedPath(boundary, path string) (*os.Root, string, error) {
	rootPath, err := resolvedAbs(boundary)
	if err != nil {
		return nil, "", err
	}
	boundary, err = filepath.Abs(boundary)
	if err != nil {
		return nil, "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(boundary, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, "", fmt.Errorf("path is outside %s: %s", boundary, path)
	}
	parts := strings.Split(rel, string(filepath.Separator))
	parent := rootPath
	for i, part := range parts[:len(parts)-1] {
		candidate := filepath.Join(parent, part)
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			parent = filepath.Join(append([]string{parent}, parts[i:len(parts)-1]...)...)
			break
		} else if err != nil {
			return nil, "", err
		}
		parent, err = filepath.EvalSymlinks(candidate)
		if err != nil {
			return nil, "", err
		}
		if !containsPath(rootPath, parent) {
			return nil, "", fmt.Errorf("path resolves outside %s: %s", boundary, path)
		}
	}
	rel, err = filepath.Rel(rootPath, filepath.Join(parent, parts[len(parts)-1]))
	if err != nil || !filepath.IsLocal(rel) {
		return nil, "", fmt.Errorf("path resolves outside %s: %s", boundary, path)
	}
	root, err := os.OpenRoot(rootPath)
	return root, rel, err
}
