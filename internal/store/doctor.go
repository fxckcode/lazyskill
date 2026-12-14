package store

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/fxckcode/lazyskill/internal/agents"
)

type DoctorIssue struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Agent  string `json:"agent,omitempty"`
	Scope  string `json:"scope,omitempty"`
	Detail string `json:"detail"`
}

func (s *Store) Doctor(home, project string) ([]DoctorIssue, error) {
	issues := []DoctorIssue{}
	ready, err := s.initialized()
	if err != nil {
		return nil, err
	}
	if ready {
		if _, err := s.git("fsck", "--connectivity-only", "--no-dangling"); err != nil {
			issues = append(issues, DoctorIssue{Kind: "store", Path: s.Path, Detail: err.Error()})
		}
	}
	skills, err := agents.Scan(home, project, s.Path)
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
			case inst.IsSymlink && !inst.PointsToStore:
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
	err = s.lock(func() error {
		issues, err := s.Doctor(home, project)
		if err != nil {
			return err
		}
		storePath, err := resolvedAbs(s.Path)
		if err != nil {
			return err
		}
		for _, issue := range issues {
			if issue.Kind != "broken" {
				continue
			}
			boundary := home
			if issue.Scope == agents.Project {
				boundary = project
			}
			root, path, err := scopedPath(boundary, issue.Path)
			if err != nil {
				return err
			}
			target, err := root.Readlink(path)
			if errors.Is(err, os.ErrNotExist) {
				root.Close()
				continue
			}
			if err != nil {
				root.Close()
				continue
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(root.Name(), filepath.Dir(path), target)
			}
			_, stateErr := os.Stat(filepath.Join(root.Name(), path))
			if agents.StoreKeyForTarget(storePath, target) != "" && errors.Is(stateErr, os.ErrNotExist) {
				if err = scopedRemoveLink(root, path); err != nil {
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
