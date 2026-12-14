package store

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/fxckcode/lazyskill/internal/agents"
)

func (s *Store) SetAgentLinks(name, agentID, scope, home, project string, remove bool) error {
	_, err := s.SetAgentLinksResults(name, agentID, scope, home, project, remove)
	return err
}

type LinkResult struct {
	Agent string `json:"agent"`
	Path  string `json:"path"`
	Error string `json:"error,omitempty"`
}

func (s *Store) SetAgentLinksResults(name, agentID, scope, home, project string, remove bool) (results []LinkResult, err error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	if scope != agents.Global && scope != agents.Project {
		return nil, fmt.Errorf("invalid scope %q; choose global or project", scope)
	}
	err = s.lock(func() error {
		var errs []error
		seen := map[string]error{}
		found := false
		for _, agent := range agents.Supported {
			if agentID != "all" && agent.ID != agentID {
				continue
			}
			found = true
			dir := agent.SkillDir(home, project, scope)
			opErr, done := seen[dir]
			if scope == agents.Project && filepath.Clean(dir) == filepath.Clean(agent.SkillDir(home, project, agents.Global)) {
				opErr = fmt.Errorf("project and global directories match; switch to global scope")
			} else if !done {
				if remove {
					opErr = s.unshareManaged(name, dir, agent.SkillBoundary(home, project, scope))
				} else {
					opErr = s.share(name, dir, agent.SkillBoundary(home, project, scope))
				}
				seen[dir] = opErr
			}
			result := LinkResult{Agent: agent.ID, Path: dir}
			if opErr != nil {
				result.Error = opErr.Error()
				errs = append(errs, fmt.Errorf("%s: %w", agent.ID, opErr))
			}
			results = append(results, result)
		}
		if !found {
			return fmt.Errorf("unknown agent %q", agentID)
		}
		return errors.Join(errs...)
	})
	return results, err
}

func (s *Store) unshareManaged(name, dir, boundary string) error {
	links, err := s.linksIn(dir, boundary, name)
	if err != nil {
		return err
	}
	for _, link := range links {
		if err := s.unshareLink(name, link, dir, boundary); err != nil {
			return err
		}
	}
	return nil
}
