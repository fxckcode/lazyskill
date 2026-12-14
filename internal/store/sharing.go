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

type LinkOptions struct {
	IncludeUndetected bool
	Detected          []agents.DetectedAgent
}

type LinkResult struct {
	Agent  string `json:"agent"`
	Path   string `json:"path"`
	Error  string `json:"error,omitempty"`
	Status string `json:"status,omitempty"`
}

func (s *Store) SetAgentLinksResults(name, agentID, scope, home, project string, remove bool) ([]LinkResult, error) {
	return s.SetAgentLinksWithOptions(name, agentID, scope, home, project, remove, LinkOptions{})
}

func (s *Store) SetAgentLinksWithOptions(name, agentID, scope, home, project string, remove bool, opts LinkOptions) (results []LinkResult, err error) {
	if err := validateName(name); err != nil {
		return nil, err
	}
	if scope != agents.Global && scope != agents.Project {
		return nil, fmt.Errorf("invalid scope %q; choose global or project", scope)
	}
	if agentID != "all" {
		if _, ok := agents.AgentByID(agentID); !ok {
			return nil, fmt.Errorf("unknown agent %q", agentID)
		}
	}
	detected := map[string]bool{}
	if agentID == "all" && !opts.IncludeUndetected {
		ds := opts.Detected
		if ds == nil {
			ds = agents.Detect(home, project)
		}
		for _, d := range ds {
			if d.Detected() {
				id := d.ID
				if id == "" {
					id = d.Agent.ID
				}
				if id != "" {
					detected[id] = true
				}
			}
		}
	}
	err = s.lock(func() error {
		var errs []error
		seen := map[string]error{}
		if remove && agentID == "all" {
			results = []LinkResult{}
		}
		for _, agent := range agents.Supported {
			if agentID != "all" && agent.ID != agentID {
				continue
			}
			dir := agent.SkillDir(home, project, scope)
			if agentID == "all" && !opts.IncludeUndetected && !detected[agent.ID] {
				if !remove {
					continue
				}
				if scope == agents.Project && filepath.Clean(dir) == filepath.Clean(agent.SkillDir(home, project, agents.Global)) {
					continue
				}
				links, e := s.linksIn(dir, agent.SkillBoundary(home, project, scope), name)
				if e != nil {
					errs = append(errs, fmt.Errorf("%s: %w", agent.ID, e))
					continue
				}
				if len(links) == 0 {
					continue
				}
			}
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
			status := "linked"
			if remove {
				status = "unlinked"
			}
			result := LinkResult{Agent: agent.ID, Path: dir, Status: status}
			if opErr != nil {
				result.Error = opErr.Error()
				if IsSymlinkPrivilegeError(opErr) {
					result.Error = ExplainSymlinkError(opErr)
				}
				result.Status = "error"
				errs = append(errs, fmt.Errorf("%s: %w", agent.ID, opErr))
			}
			results = append(results, result)
		}
		if agentID == "all" && !remove && len(results) == 0 {
			return errors.New("no CLI agents detected; specify --agent <id> or pass --include-undetected")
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
