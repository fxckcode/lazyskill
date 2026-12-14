package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fxckcode/lazyskill/internal/agents"
)

const registryFile = ".lazyskill-links.json"
const registryBackup = registryFile + ".bak"
const registrySnapshot = registryFile + ".lkg"

var errCorruptRegistry = errors.New("corrupt link registry")
var errMissingRegistry = errors.New("link registry is missing but a snapshot exists; recovery required")
var ErrIncompleteRegistry = errors.New("link registry is incomplete; links in other projects may become dangling")

type linkRegistry struct {
	links      map[string]string
	incomplete bool
}

func (s *Store) readLinks() (linkRegistry, error) {
	registry, err := readRegistry(filepath.Join(s.Path, registryFile))
	if errors.Is(err, os.ErrNotExist) {
		_, snapshotErr := os.Lstat(filepath.Join(s.Path, registrySnapshot))
		switch {
		case snapshotErr == nil:
			return linkRegistry{}, errMissingRegistry
		case errors.Is(snapshotErr, os.ErrNotExist):
			return linkRegistry{links: make(map[string]string)}, nil
		default:
			return linkRegistry{}, snapshotErr
		}
	}
	return registry, err
}

func readRegistry(path string) (linkRegistry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return linkRegistry{}, err
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return linkRegistry{}, fmt.Errorf("%w at %s: %w", errCorruptRegistry, path, err)
	}
	if entries == nil {
		return linkRegistry{}, fmt.Errorf("%w at %s: expected a JSON object", errCorruptRegistry, path)
	}
	registry := linkRegistry{links: make(map[string]string, len(entries))}
	for link, value := range entries {
		if link == "incomplete" {
			switch string(value) {
			case "true":
				registry.incomplete = true
			case "false":
			default:
				return linkRegistry{}, fmt.Errorf("%w at %s: incomplete must be a boolean", errCorruptRegistry, path)
			}
			continue
		}
		var key string
		if !filepath.IsAbs(link) || filepath.Clean(link) != link || filepath.Dir(link) == link || json.Unmarshal(value, &key) != nil || validateName(key) != nil {
			return linkRegistry{}, fmt.Errorf("%w at %s: invalid entry for %q", errCorruptRegistry, path, link)
		}
		registry.links[link] = key
	}
	return registry, nil
}

func (s *Store) repairRegistry(primaryMissing bool) (string, error) {
	registry, err := readRegistry(filepath.Join(s.Path, registrySnapshot))
	restored := err == nil
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errCorruptRegistry) {
		registry = linkRegistry{}
	} else if err != nil {
		return "", err
	}
	registry.incomplete = true
	if !primaryMissing {
		data, err := os.ReadFile(filepath.Join(s.Path, registryFile))
		if err != nil {
			return "", err
		}
		if err := s.backupCorruptRegistry(data); err != nil {
			return "", err
		}
	}
	if err := s.saveRegistry(registry); err != nil {
		return "", err
	}
	detail := "Rebuilt an empty registry without a valid snapshot"
	if restored {
		detail = "Restored registry from " + registrySnapshot
	}
	detail += "; registry is incomplete"
	if !primaryMissing {
		detail += "; original saved to " + registryBackup
	}
	return detail, nil
}

func (s *Store) backupCorruptRegistry(data []byte) error {
	path := filepath.Join(s.Path, registryBackup)
	backup, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if saved, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(saved, data) {
				return nil
			}
		}
		return fmt.Errorf("cannot back up corrupt registry at %s; move any existing backup aside: %w", path, err)
	}
	_, err = backup.Write(data)
	return errors.Join(err, backup.Sync(), backup.Close())
}

func (s *Store) saveRegistry(registry linkRegistry) error {
	if err := s.excludeMetadata(); err != nil {
		return err
	}
	entries := make(map[string]any, len(registry.links)+1)
	for path, key := range registry.links {
		entries[path] = key
	}
	if registry.incomplete {
		entries["incomplete"] = true
	}
	if err := s.writeMetadata(registrySnapshot, entries); err != nil {
		return err
	}
	return s.writeMetadata(registryFile, entries)
}

func (s *Store) excludeMetadata() error {
	info := filepath.Join(s.Path, ".git", "info")
	if _, err := os.Stat(filepath.Dir(info)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.MkdirAll(info, 0700); err != nil {
		return err
	}
	exclude := filepath.Join(info, "exclude")
	data, err := os.ReadFile(exclude)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	existing := "\n" + strings.ReplaceAll(string(data), "\r\n", "\n") + "\n"
	var missing []string
	for _, name := range []string{registryFile, registryBackup, registrySnapshot, journalFile, ".lazyskill-meta-*"} {
		if rule := "/" + name; !strings.Contains(existing, "\n"+rule+"\n") {
			missing = append(missing, rule)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return os.WriteFile(exclude, append(data, []byte("\n"+strings.Join(missing, "\n")+"\n")...), 0600)
}

func (s *Store) setLink(path, key string) error {
	registry, err := s.readLinks()
	if err != nil {
		return err
	}
	if key == "" {
		if _, exists := registry.links[path]; !exists {
			return nil
		}
		delete(registry.links, path)
	} else {
		registry.links[path] = key
	}
	return s.saveRegistry(registry)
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
