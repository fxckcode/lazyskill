package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const journalFile = ".lazyskill-journal.json"

type mutationJournal struct {
	Head, Key, Stage, Next          string
	SourceRoot, Source, SourceStage string
	Links                           map[string]string
	WasExisting                     bool
	Manifest                        []byte
	ManifestMode                    os.FileMode
}

func (s *Store) clearJournal() error {
	err := os.Remove(filepath.Join(s.Path, journalFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) recoverMutation() error {
	data, err := os.ReadFile(filepath.Join(s.Path, journalFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var j mutationJournal
	if err := json.Unmarshal(data, &j); err != nil {
		return fmt.Errorf("read interrupted store operation: %w", err)
	}
	validStage := filepath.IsLocal(j.Stage) && !strings.Contains(j.Stage, "..") &&
		(strings.HasPrefix(j.Stage, ".import-") && filepath.Base(j.Stage) == j.Stage ||
			strings.HasPrefix(j.Stage, filepath.Join(".git", "delete-")) && filepath.Dir(j.Stage) == ".git")
	if validateName(j.Key) != nil || (j.Next != "" && validateName(j.Next) != nil) || (j.Stage != "" && !validStage) {
		return errors.New("invalid store recovery journal")
	}
	root, err := os.OpenRoot(s.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	head, err := s.git("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	committed := strings.TrimSpace(j.Head) != strings.TrimSpace(head)
	importing := strings.HasPrefix(j.Stage, ".import-")
	move := j.Next
	if j.Stage != "" && !importing {
		move = filepath.Join(j.Stage, j.Key)
	}
	if !committed {
		if importing {
			backup := filepath.Join(j.Stage, "backup")
			if _, err := root.Lstat(backup); err == nil {
				if err := root.RemoveAll(j.Key); err != nil {
					return err
				}
				if err := root.Rename(backup, j.Key); err != nil {
					return err
				}
			} else if _, stagedErr := root.Lstat(filepath.Join(j.Stage, "skill")); !j.WasExisting && errors.Is(err, os.ErrNotExist) && errors.Is(stagedErr, os.ErrNotExist) {
				if err := root.RemoveAll(j.Key); err != nil {
					return err
				}
			}
		} else if move != "" {
			if _, err := root.Lstat(move); err == nil {
				if err := root.Rename(move, j.Key); err != nil {
					return err
				}
			}
			if j.Next != "" && j.Manifest != nil {
				if err := replaceManifest(filepath.Join(root.Name(), j.Key, "SKILL.md"), j.Manifest, j.ManifestMode); err != nil {
					return err
				}
			}
		}
	}
	if j.SourceRoot != "" {
		if !filepath.IsLocal(j.Source) || !filepath.IsLocal(j.SourceStage) ||
			filepath.Dir(j.Source) != filepath.Dir(j.SourceStage) || !strings.HasPrefix(filepath.Base(j.SourceStage), ".lazyskill-") {
			return errors.New("invalid source recovery journal")
		}
		source, err := os.OpenRoot(j.SourceRoot)
		if err != nil {
			return err
		}
		defer source.Close()
		backup := filepath.Join(j.SourceStage, "backup")
		if _, err := source.Lstat(backup); err == nil {
			if committed {
				if err := s.setLink(filepath.Join(source.Name(), j.Source), j.Key); err != nil {
					return err
				}
			} else {
				if _, err := source.Lstat(j.Source); err == nil {
					key, _, err := s.linkKey(source, j.Source)
					if err != nil || key != j.Key {
						return fmt.Errorf("source changed; original remains at %s", filepath.Join(j.SourceRoot, backup))
					}
					if err := scopedRemoveLink(source, j.Source); err != nil {
						return err
					}
				}
				if err := source.Rename(backup, j.Source); err != nil {
					return err
				}
			}
		}
		if err := source.RemoveAll(j.SourceStage); err != nil {
			return err
		}
	}
	if j.Links != nil {
		registry, err := s.readLinks()
		if err != nil {
			return err
		}
		for full, raw := range j.Links {
			if committed {
				if registry[full] == j.Key {
					delete(registry, full)
					if j.Next != "" {
						registry[full] = j.Next
					}
				}
				continue
			}
			linkRoot, path, err := registeredPath(full)
			if err != nil {
				return err
			}
			actual, current, readErr := s.linkKey(linkRoot, path)
			if current != raw {
				if j.Next != "" && actual == j.Next {
					readErr = scopedRemoveLink(linkRoot, path)
				}
				if readErr == nil && actual == j.Next || errors.Is(readErr, os.ErrNotExist) {
					readErr = scopedSymlink(linkRoot, raw, path)
				} else if readErr == nil {
					readErr = fmt.Errorf("link changed during recovery: %s", full)
				}
			}
			linkRoot.Close()
			if readErr != nil {
				return readErr
			}
		}
		if committed {
			if err := s.writeMetadata(registryFile, registry); err != nil {
				return err
			}
		}
	}
	if j.Stage != "" {
		if err := root.RemoveAll(j.Stage); err != nil {
			return err
		}
	}
	if !committed {
		keys := []string{j.Key}
		if j.Next != "" {
			keys = append(keys, j.Next)
		}
		if _, err := s.git(append([]string{"reset", "HEAD", "--"}, keys...)...); err != nil {
			return err
		}
	}
	return s.clearJournal()
}
