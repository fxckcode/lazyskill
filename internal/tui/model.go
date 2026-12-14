package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/store"
)

type pane int

const (
	skillsPane pane = iota
	agentsPane
	versionsPane
	paneCount
)

type Model struct {
	home, project string
	store         *store.Store

	skills   []agents.Skill
	matches  []int
	versions []store.Version
	focus    pane
	cursor   [paneCount]int
	scope    string
	query    string
	filter   bool
	help     bool

	width, height int
	previewOffset int
	helpOffset    int
	diff          string
	status        string
	failed        bool
}

func New(home, project string, storage *store.Store) *Model {
	m := &Model{home: home, project: project, store: storage, scope: agents.Global}
	m.refresh()
	return m
}

func (m *Model) Init() tea.Cmd { return nil }

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.previewOffset = min(m.previewOffset, m.previewLimit())
		m.helpOffset = min(m.helpOffset, m.helpLimit())
	case tea.KeyMsg:
		key := msg.String()
		if key == "ctrl+c" || (key == "q" && !m.filter) {
			return m, tea.Quit
		}
		if m.help {
			switch key {
			case "?", "esc":
				m.help = false
			case "j", "J", "down":
				m.helpOffset = min(m.helpOffset+1, m.helpLimit())
			case "k", "K", "up":
				m.helpOffset = max(0, m.helpOffset-1)
			case "pgdown":
				m.helpOffset = min(m.helpOffset+m.helpRows(), m.helpLimit())
			case "pgup":
				m.helpOffset = max(0, m.helpOffset-m.helpRows())
			}
			return m, nil
		}
		if m.filter {
			m.typeFilter(msg)
			return m, nil
		}
		switch key {
		case "1", "2", "3":
			m.setFocus(pane(key[0] - '1'))
		case "tab":
			m.setFocus((m.focus + 1) % paneCount)
		case "shift+tab":
			m.setFocus((m.focus + paneCount - 1) % paneCount)
		case "j", "down":
			m.move(1)
		case "k", "up":
			m.move(-1)
		case "J":
			m.scrollPreview(1)
		case "K":
			m.scrollPreview(-1)
		case "pgdown":
			m.scrollPreview(m.previewRows())
		case "pgup":
			m.scrollPreview(-m.previewRows())
		case "?":
			m.help, m.helpOffset = true, 0
		case "/":
			m.setFocus(skillsPane)
			m.filter = true
		case "esc":
			if m.focus == skillsPane && m.query != "" {
				selected := m.selectedSkill()
				m.query = ""
				m.applyFilter(selected)
			}
		case "g":
			if m.scope == agents.Global {
				m.scope = agents.Project
			} else {
				m.scope = agents.Global
			}
			m.setStatus("Sharing scope: "+m.scope, nil)
		case "i":
			m.importSkill()
		case "u":
			m.updateSkill()
		case "r":
			m.setStatus("Rescanned skills", nil)
			m.refresh()
		case "s", " ":
			if m.focus == agentsPane {
				m.toggleShare()
			}
		case "enter", "c":
			if m.focus == versionsPane {
				m.restoreVersion()
			}
		}
	}
	return m, nil
}

func (m *Model) typeFilter(msg tea.KeyMsg) {
	selected := m.selectedSkill()
	switch msg.Type {
	case tea.KeyEnter, tea.KeyEsc:
		m.filter = false
		return
	case tea.KeyBackspace:
		runes := []rune(m.query)
		if len(runes) > 0 {
			m.query = string(runes[:len(runes)-1])
		}
	case tea.KeySpace:
		m.query += " "
	case tea.KeyRunes:
		m.query += string(msg.Runes)
	default:
		return
	}
	m.applyFilter(selected)
}

func (m *Model) setFocus(focus pane) {
	if (m.focus == versionsPane) != (focus == versionsPane) {
		m.previewOffset = 0
	}
	m.focus = focus
	if focus == versionsPane {
		m.loadDiff()
	}
}

func (m *Model) move(delta int) {
	var count int
	switch m.focus {
	case skillsPane:
		count = len(m.matches)
	case agentsPane:
		count = len(agents.Supported)
	case versionsPane:
		count = len(m.versions)
	}
	next := clampCursor(m.cursor[m.focus]+delta, count)
	if next == m.cursor[m.focus] {
		return
	}
	m.cursor[m.focus] = next
	switch m.focus {
	case skillsPane:
		m.loadVersions()
	case versionsPane:
		m.previewOffset = 0
		m.loadDiff()
	}
}

func clampCursor(cursor, count int) int {
	return max(0, min(cursor, count-1))
}

func (m *Model) selectedSkill() *agents.Skill {
	if len(m.matches) == 0 {
		return nil
	}
	return &m.skills[m.matches[m.cursor[skillsPane]]]
}

func (m *Model) selectedVersion() *store.Version {
	if len(m.versions) == 0 {
		return nil
	}
	return &m.versions[m.cursor[versionsPane]]
}

func (m *Model) refresh() {
	selected := m.selectedSkill()
	skills, err := agents.Scan(m.home, m.project, m.store.Path)
	if err != nil {
		m.setStatus("Scan failed", err)
		return
	}
	m.skills = skills
	m.applyFilter(selected)
}

func (m *Model) applyFilter(selected *agents.Skill) {
	query := strings.ToLower(strings.TrimSpace(m.query))
	m.matches = m.matches[:0]
	match, pathMatch := -1, -1
	for i, skill := range m.skills {
		if !strings.Contains(strings.ToLower(skill.Name+" "+skill.Description), query) {
			continue
		}
		if selected != nil {
			if skill.Name == selected.Name {
				match = len(m.matches)
			}
			if selected.InStore && skill.StorePath == selected.StorePath {
				pathMatch = len(m.matches)
			}
		}
		m.matches = append(m.matches, i)
	}
	if pathMatch >= 0 {
		m.cursor[skillsPane] = pathMatch
	} else if match >= 0 {
		m.cursor[skillsPane] = match
	} else {
		m.cursor[skillsPane] = 0
	}
	m.loadVersions()
}

func (m *Model) loadVersions() {
	m.versions = nil
	m.diff = ""
	m.cursor[versionsPane], m.previewOffset = 0, 0
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		return
	}
	versions, err := m.store.History(storeKey(skill))
	if err != nil {
		m.setStatus("Load versions failed", err)
		return
	}
	m.versions = versions
	if m.focus == versionsPane {
		m.loadDiff()
	}
}

func (m *Model) loadDiff() {
	m.diff = ""
	skill, version := m.selectedSkill(), m.selectedVersion()
	if skill == nil || version == nil {
		return
	}
	diff, err := m.store.Diff(storeKey(skill), version.Hash)
	if err != nil {
		m.setStatus("Load diff failed", err)
		return
	}
	m.diff = diff
}

func storeKey(skill *agents.Skill) string {
	return filepath.Base(skill.StorePath)
}

func (m *Model) setStatus(text string, err error) {
	m.status, m.failed = text, err != nil
	if err != nil {
		m.status += ": " + err.Error()
	}
}

func (m *Model) importSkill() {
	skill := m.selectedSkill()
	if skill == nil {
		m.setStatus("No skill selected", nil)
		return
	}
	if skill.InStore {
		m.setStatus(skill.Name+" is already in the store", nil)
		return
	}
	if len(skill.Installations) == 0 {
		m.setStatus("No installation to import", nil)
		return
	}
	if filepath.IsLocal(skill.Name) && filepath.Base(skill.Name) == skill.Name {
		destination := filepath.Join(m.store.Path, skill.Name)
		if _, err := os.Lstat(destination); err == nil {
			m.setStatus("Import failed", fmt.Errorf("store path %s already exists; choose a different skill name", destination))
			return
		} else if !errors.Is(err, os.ErrNotExist) {
			m.setStatus("Import failed", err)
			return
		}
	}
	source := skill.Installations[0].Path
	if installation := installationFor(skill, agents.Supported[m.cursor[agentsPane]].ID, m.scope); installation != nil {
		source = installation.Path
	}
	if err := m.store.ImportSkill(skill.Name, source, true); err != nil {
		m.setStatus("Import failed", err)
		return
	}
	m.setStatus("Imported "+skill.Name, nil)
	m.refresh()
}

func (m *Model) updateSkill() {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.setStatus("Import a skill with i before saving a version", nil)
		return
	}
	previous := len(m.versions)
	if err := m.store.UpdateSkill(storeKey(skill), ""); err != nil {
		m.setStatus("Save version failed", err)
		return
	}
	m.setStatus("Saved version of "+skill.Name, nil)
	m.refresh()
	if !m.failed && len(m.versions) == previous {
		m.setStatus("No changes to save", nil)
	}
}

func installationFor(skill *agents.Skill, agentID, scope string) *agents.Installation {
	if skill == nil {
		return nil
	}
	var local *agents.Installation
	for i := range skill.Installations {
		installation := &skill.Installations[i]
		if installation.AgentID == agentID && installation.Scope == scope {
			if installation.PointsToStore {
				return installation
			}
			local = installation
		}
	}
	return local
}

func (m *Model) toggleShare() {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.setStatus("Import a skill with i before sharing", nil)
		return
	}
	agent := agents.Supported[m.cursor[agentsPane]]
	dir := agent.SkillDir(m.home, m.project, m.scope)
	if m.scope == agents.Project && filepath.Clean(dir) == filepath.Clean(agent.SkillDir(m.home, m.project, agents.Global)) {
		m.setStatus("Press g to switch to global scope; the project and global skill directories are the same", nil)
		return
	}
	installation := installationFor(skill, agent.ID, m.scope)
	if installation != nil {
		if !installation.PointsToStore {
			m.setStatus("A local installation already exists for "+agent.Name, nil)
			return
		}
		if err := m.store.UnshareFromAgent(filepath.Base(installation.Path), filepath.Dir(installation.Path)); err != nil {
			m.setStatus("Unshare failed", err)
			return
		}
		m.setStatus("Unshared "+skill.Name+" from "+agent.Name, nil)
	} else {
		if err := m.store.ShareToAgent(storeKey(skill), dir); err != nil {
			m.setStatus("Share failed", err)
			return
		}
		m.setStatus("Shared "+skill.Name+" with "+agent.Name, nil)
	}
	m.refresh()
}

func (m *Model) restoreVersion() {
	skill, version := m.selectedSkill(), m.selectedVersion()
	if skill == nil || version == nil {
		m.setStatus("No version selected", nil)
		return
	}
	if err := m.store.CheckoutVersion(storeKey(skill), version.Hash); err != nil {
		m.setStatus("Restore failed", err)
		return
	}
	m.setStatus("Restored "+skill.Name+" to "+version.ShortHash, nil)
	m.refresh()
}
