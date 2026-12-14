package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/fxckcode/lazyskill/internal/agents"
)

const registryFile = ".lazyskill-links.json"

type linkRegistry map[string]string

func (s *Store) readLinks() (linkRegistry, error) {
	links := make(linkRegistry)
	data, err := os.ReadFile(filepath.Join(s.Path, registryFile))
	if errors.Is(err, os.ErrNotExist) {
		return links, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &links)
	}
	if links == nil {
		links = make(linkRegistry)
	}
	return links, err
}

func (s *Store) setLink(path, key string) error {
	links, err := s.readLinks()
	if err != nil {
		return err
	}
	if key == "" {
		if _, exists := links[path]; !exists {
			return nil
		}
		delete(links, path)
	} else {
		links[path] = key
	}
	return s.writeMetadata(registryFile, links)
}

func (s *Store) writeMetadata(name string, value any) error {
	tmp, err := os.CreateTemp(s.Path, ".lazyskill-meta-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(value)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.Path, name))
}

func (s *Store) linkKey(root *os.Root, path string) (key, raw string, err error) {
	raw, err = root.Readlink(path)
	if err != nil {
		return "", "", err
	}
	target := raw
	if !filepath.IsAbs(target) {
		target = filepath.Join(root.Name(), filepath.Dir(path), target)
	}
	return agents.StoreKeyForTarget(s.Path, target), raw, nil
}

func registeredPath(path string) (*os.Root, string, error) {
	parent := filepath.Dir(path)
	resolved, err := resolvedAbs(parent)
	if err != nil {
		return nil, "", err
	}
	if resolved != parent || !filepath.IsAbs(path) {
		return nil, "", &os.PathError{Op: "validate registered link parent", Path: path, Err: os.ErrInvalid}
	}
	root, err := os.OpenRoot(parent)
	return root, filepath.Base(path), err
}
