package store

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/fxckcode/lazyskill/internal/agents"
)

func (s *Store) SetAgentLinks(name, agentID, scope, home, project string, remove bool) error {
	if err := validateName(name); err != nil {
		return err
	}
	if scope != agents.Global && scope != agents.Project {
		return fmt.Errorf("invalid scope %q; choose global or project", scope)
	}
	boundary := home
	if scope == agents.Project {
		boundary = project
	}
	return s.lock(func() error {
		var errs []error
		seen := map[string]bool{}
		found := false
		for _, agent := range agents.Supported {
			if agentID != "all" && agent.ID != agentID {
				continue
			}
			found = true
			dir := agent.SkillDir(home, project, scope)
			if seen[dir] {
				continue
			}
			seen[dir] = true
			if scope == agents.Project && filepath.Clean(dir) == filepath.Clean(agent.SkillDir(home, project, agents.Global)) {
				errs = append(errs, fmt.Errorf("%s: project and global directories match; switch to global scope", agent.Name))
				continue
			}
			if remove {
				errs = append(errs, s.unshareManaged(name, dir, boundary))
			} else {
				errs = append(errs, s.share(name, dir, boundary))
			}
		}
		if !found {
			return fmt.Errorf("unknown agent %q", agentID)
		}
		return errors.Join(errs...)
	})
}

func (s *Store) unshareManaged(name, dir, boundary string) error {
	links, err := s.linksIn(dir, boundary, name)
	if err != nil {
		return err
	}
	for _, link := range links {
		if err := s.unshare(link, dir, boundary); err != nil {
			return err
		}
	}
	return nil
}
