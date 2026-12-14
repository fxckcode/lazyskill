package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const journalFile = ".lazyskill-journal.json"
const operationTrailer = "Lazyskill-Op: "

type mutationJournal struct {
	Head, OpID, Key, Stage, Next    string
	SourceRoot, Source, SourceStage string
	Links                           map[string]string
	WasExisting                     bool
	RolledBack                      bool
	Manifest                        []byte
	ManifestMode                    os.FileMode
}

func (s *Store) beginMutation(j *mutationJournal) error {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return err
	}
	j.OpID = hex.EncodeToString(id)
	return s.writeMetadata(journalFile, j)
}

func (s *Store) mutationCommitted(j mutationJournal) (bool, error) {
	head, err := s.revision("HEAD")
	if err != nil {
		return false, err
	}
	base, err := s.revision(strings.TrimSpace(j.Head))
	if err != nil {
		return false, err
	}
	if base == head {
		return false, nil
	}
	if id, err := hex.DecodeString(j.OpID); err != nil || len(id) != 16 {
		return false, errors.New("the journal has no valid operation ID and Git HEAD changed")
	}
	if _, err := s.git("merge-base", "--is-ancestor", base, head); err != nil {
		return false, fmt.Errorf("journal HEAD is no longer an ancestor of the current HEAD: %w", err)
	}
	matches, err := s.git("log", "--format=%H", "--grep=^"+operationTrailer+j.OpID+"$", base+".."+head)
	if err != nil {
		return false, err
	}
	switch len(strings.Fields(matches)) {
	case 1:
		return true, nil
	case 0:
		keys := []string{j.Key}
		if j.Next != "" {
			keys = append(keys, j.Next)
		}
		changes, err := s.git(append([]string{"diff", "--name-only", base, head, "--"}, keys...)...)
		if err != nil {
			return false, err
		}
		if changes != "" {
			return false, errors.New("another Git commit changed the interrupted operation's paths")
		}
		return false, nil
	default:
		return false, errors.New("more than one Git commit matches the interrupted operation")
	}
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
	if j.RolledBack {
		return s.cleanMutation(root, j.Stage)
	}
	committed, err := s.mutationCommitted(j)
	if err != nil {
		return fmt.Errorf("cannot verify interrupted operation for %s; recovery files preserved: %w", j.Key, err)
	}
	importing := strings.HasPrefix(j.Stage, ".import-")
	move := j.Next
	if j.Stage != "" && !importing {
		move = filepath.Join(j.Stage, j.Key)
	}
	if committed {
		key := j.Key
		if j.Next != "" {
			key = j.Next
		}
		exists, err := pathExists(root, key)
		if err != nil {
			return err
		}
		if deleting := j.Stage != "" && !importing; exists == deleting {
			return fmt.Errorf("unexpected filesystem state for committed operation on %s; recovery files preserved", key)
		}
	} else {
		if importing {
			backup := filepath.Join(j.Stage, "backup")
			staged := filepath.Join(j.Stage, "skill")
			stagedExists, err := pathExists(root, staged)
			if err != nil {
				return err
			}
			destExists, err := pathExists(root, j.Key)
			if err != nil {
				return err
			}
			backupExists, err := pathExists(root, backup)
			if err != nil {
				return err
			}
			switch {
			case backupExists:
				if destExists && stagedExists {
					return fmt.Errorf("ambiguous recovery for %s: destination, backup and staged copy all exist", j.Key)
				}
				if destExists {
					if err := root.Rename(j.Key, staged); err != nil {
						return err
					}
				}
				if err := root.Rename(backup, j.Key); err != nil {
					return err
				}
			case j.WasExisting && (!stagedExists || !destExists):
				return fmt.Errorf("ambiguous recovery for %s: expected backup at %s; files preserved", j.Key, backup)
			case !j.WasExisting && destExists:
				if stagedExists {
					return fmt.Errorf("ambiguous recovery for %s: destination and staged copy both exist", j.Key)
				}
				if err := root.Rename(j.Key, staged); err != nil {
					return err
				}
			}
		} else if move != "" {
			moved, err := pathExists(root, move)
			if err != nil {
				return err
			}
			original, err := pathExists(root, j.Key)
			if err != nil {
				return err
			}
			if original == moved {
				return fmt.Errorf("ambiguous recovery for %s: expected exactly one of %s and %s; files preserved", j.Key, j.Key, move)
			}
			if moved {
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
		if committed {
			key, _, err := s.linkKey(source, j.Source)
			if err != nil || key != j.Key {
				return fmt.Errorf("source link changed; recovery files preserved at %s", filepath.Join(j.SourceRoot, j.SourceStage))
			}
			if err := s.setLink(filepath.Join(source.Name(), j.Source), j.Key); err != nil {
				return err
			}
		} else if exists, err := pathExists(source, backup); err != nil {
			return err
		} else if exists {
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
		} else {
			exists, err := pathExists(source, j.Source)
			if err != nil {
				return err
			}
			key, _, _ := s.linkKey(source, j.Source)
			if !exists || key == j.Key {
				return fmt.Errorf("ambiguous source recovery: expected backup at %s; files preserved", filepath.Join(j.SourceRoot, backup))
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
				if registry.links[full] == j.Key {
					delete(registry.links, full)
					if j.Next != "" {
						registry.links[full] = j.Next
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
			if err := s.saveRegistry(registry); err != nil {
				return err
			}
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
		j.RolledBack = true
		if err := s.writeMetadata(journalFile, j); err != nil {
			return err
		}
	}
	return s.cleanMutation(root, j.Stage)
}

func (s *Store) cleanMutation(root *os.Root, stage string) error {
	if stage != "" {
		if err := root.RemoveAll(stage); err != nil {
			return err
		}
	}
	return s.clearJournal()
}

func pathExists(root *os.Root, path string) (bool, error) {
	_, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
