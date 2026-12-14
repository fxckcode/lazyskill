package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/fxckcode/lazyskill/internal/agents"
)

var symlinkProbe = probeSymlinkSupport

func CheckSymlinkSupport() error { return symlinkProbe() }
func SetSymlinkProbe(fn func() error) func() {
	old := symlinkProbe
	symlinkProbe = fn
	return func() { symlinkProbe = old }
}
func ExplainSymlinkError(err error) string {
	if err == nil {
		return ""
	}
	if IsSymlinkPrivilegeError(err) {
		return "Windows blocked symlink creation (missing privilege). Enable Developer Mode in Windows Settings -> System -> For developers (or run as Administrator), then retry."
	}
	return err.Error()
}

type RegistryEntryCheck struct {
	Path   string `json:"path"`
	Key    string `json:"key"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}
type RegistryReport struct {
	Incomplete bool                 `json:"incomplete"`
	Entries    []RegistryEntryCheck `json:"entries"`
	Guidance   []string             `json:"guidance,omitempty"`
}

// InspectRegistry verifies recorded paths without modifying the store.
func (s *Store) InspectRegistry() (RegistryReport, error) {
	registry, err := s.readLinks()
	if err != nil {
		return RegistryReport{}, err
	}
	report := RegistryReport{Incomplete: registry.incomplete, Entries: []RegistryEntryCheck{}}
	root, err := resolvedAbs(s.Path)
	if err != nil {
		root = s.Path
	}
	paths := make([]string, 0, len(registry.links))
	for path := range registry.links {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		entry := RegistryEntryCheck{Path: path, Key: registry.links[path]}
		_, err := os.Lstat(path)
		switch {
		case os.IsNotExist(err):
			entry.Status, entry.Detail = "missing", "Link path does not exist"
		case err != nil:
			entry.Status, entry.Detail = "unreadable", err.Error()
		default:
			target, err := filepath.EvalSymlinks(path)
			if err != nil {
				entry.Status, entry.Detail = "unreadable", err.Error()
			} else if agents.StoreKeyForTarget(root, target) == entry.Key {
				entry.Status = "valid"
			} else {
				entry.Status = "wrong_target"
			}
		}
		report.Entries = append(report.Entries, entry)
	}
	if report.Incomplete {
		report.Guidance = []string{
			"1. Close lazyskill and verify managed links across all projects and global agent directories.",
			"2. Update .lazyskill-links.json and .lazyskill-links.json.lkg with all verified absolute link paths and store keys; only then clear the incomplete flag in both files.",
			"3. Alternatively, use --force on rename or delete only if you accept that unrecorded links may become dangling.",
		}
	}
	return report, nil
}

type DoctorIssue struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Agent  string `json:"agent,omitempty"`
	Scope  string `json:"scope,omitempty"`
	Detail string `json:"detail"`
}

func (s *Store) MetadataIssues() []DoctorIssue {
	issues := []DoctorIssue{}
	if registry, err := s.readLinks(); err != nil {
		issues = append(issues, DoctorIssue{Kind: "registry", Path: filepath.Join(s.Path, registryFile), Detail: err.Error() + "; run doctor --fix"})
	} else if registry.incomplete {
		issues = append(issues, DoctorIssue{Kind: "registry", Path: filepath.Join(s.Path, registryFile), Detail: ErrIncompleteRegistry.Error() + "; verify managed links across all projects before clearing the incomplete flag"})
	}
	path := filepath.Join(s.Path, journalFile)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		detail := "Interrupted operation pending recovery; run doctor --fix"
		if err != nil {
			detail = err.Error()
		}
		issues = append(issues, DoctorIssue{Kind: "recovery", Path: path, Detail: detail})
	}
	return issues
}

func (s *Store) Doctor(home, project string) ([]DoctorIssue, error) {
	return s.DoctorContext(context.Background(), home, project)
}

func (s *Store) DoctorContext(ctx context.Context, home, project string) ([]DoctorIssue, error) {
	issues := s.MetadataIssues()
	if err := CheckSymlinkSupport(); err != nil {
		issues = append(issues, DoctorIssue{Kind: "symlink", Path: s.Path, Detail: ExplainSymlinkError(err)})
	}
	ready, err := s.initialized()
	if err != nil {
		return nil, err
	}
	if ready {
		if _, err := s.gitContext(ctx, "fsck", "--connectivity-only", "--no-dangling"); err != nil {
			issues = append(issues, DoctorIssue{Kind: "store", Path: s.Path, Detail: err.Error()})
		}
	}
	skills, err := agents.ScanContext(ctx, home, project, s.Path)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, skill := range skills {
		counts[skill.Name]++
	}
	for _, skill := range skills {
		if skill.InStore && !ready {
			issues = append(issues, DoctorIssue{Kind: "unmanaged", Path: skill.StorePath, Detail: "Store has no Git history"})
		}
		for _, inst := range skill.Installations {
			issue := DoctorIssue{Path: inst.Path, Agent: inst.AgentID, Scope: inst.Scope}
			switch {
			case inst.Broken:
				issue.Kind, issue.Detail = "broken", inst.BrokenReason
			case counts[skill.Name] > 1:
				issue.Kind, issue.Detail = "conflicting", "Multiple skills share the same name"
			case inst.IsSymlink && !inst.PointsToStore && !linksIntoCanonical(home, project, inst):
				issue.Kind, issue.Detail = "unmanaged", "Link does not point to a stored skill"
			default:
				continue
			}
			issues = append(issues, issue)
		}
	}
	return issues, nil
}

func (s *Store) Repair(home, project string) (fixed []DoctorIssue, err error) {
	fixed = []DoctorIssue{}
	err = s.withLock(func() error {
		if _, err := s.readLinks(); errors.Is(err, errCorruptRegistry) || errors.Is(err, errMissingRegistry) {
			detail, err := s.repairRegistry(errors.Is(err, errMissingRegistry))
			if err != nil {
				return err
			}
			fixed = append(fixed, DoctorIssue{Kind: "registry", Path: filepath.Join(s.Path, registryFile), Detail: detail})
		} else if err != nil {
			return err
		}
		journal := filepath.Join(s.Path, journalFile)
		if _, err := os.Lstat(journal); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return err
			}
			if err := s.recoverMutation(); err != nil {
				return fmt.Errorf("pending recovery at %s: %w", journal, err)
			}
			fixed = append(fixed, DoctorIssue{Kind: "recovery", Path: journal, Detail: "Recovered interrupted store operation"})
		}
		issues, err := s.Doctor(home, project)
		if err != nil {
			return err
		}
		registry, err := s.readLinks()
		if err != nil {
			return err
		}
		for _, issue := range issues {
			if issue.Kind != "broken" {
				continue
			}
			parent, err := resolvedAbs(filepath.Dir(issue.Path))
			if err != nil {
				continue
			}
			full := filepath.Join(parent, filepath.Base(issue.Path))
			key, owned := registry.links[full]
			if !owned {
				continue
			}
			root, path, err := registeredPath(full)
			if err != nil {
				return err
			}
			actualKey, _, err := s.linkKey(root, path)
			if errors.Is(err, os.ErrNotExist) {
				root.Close()
				continue
			}
			if err != nil {
				root.Close()
				continue
			}
			_, stateErr := os.Stat(filepath.Join(root.Name(), path))
			if actualKey == key && errors.Is(stateErr, os.ErrNotExist) {
				if err = scopedRemoveLink(root, path); err != nil {
					root.Close()
					return err
				}
				if err := s.setLink(full, ""); err != nil {
					root.Close()
					return err
				}
				fixed = append(fixed, issue)
			}
			root.Close()
		}
		return nil
	})
	return fixed, err
}
