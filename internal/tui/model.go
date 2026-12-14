package tui

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/store"
)

type pane int

const operationInProgress = "Operation in progress, please wait..."

const (
	skillsPane pane = iota
	agentsPane
	versionsPane
	previewPane
	paneCount
)

type Model struct {
	home, project string
	store         *store.Store

	skills              []agents.Skill
	matches             []int
	versions            []store.Version
	focus               pane
	cursor              [paneCount]int
	scope               string
	query               string
	filter              bool
	help                bool
	tabs                int
	origin              pane
	dirty               map[string]bool
	dialog              *dialog
	loading             bool
	scanID              int
	cancel              context.CancelFunc
	busy                string
	selectNext          string
	baseHash, baseSkill string

	width, height int
	previewOffset int
	helpOffset    int
	diff          string
	status        string
	failed        bool
}

func New(home, project string, storage *store.Store) *Model {
	return &Model{home: home, project: project, store: storage, scope: agents.Global}
}

func (m *Model) Init() tea.Cmd { return tea.Batch(m.refresh(), tick()) }

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case scanResult:
		if msg.id == m.scanID {
			m.loading = false
			if msg.err != nil {
				m.setStatus("Scan failed", msg.err)
			} else {
				selected := m.selectedSkill()
				offset, hash := m.previewOffset, ""
				if version := m.selectedVersion(); version != nil {
					hash = version.Hash
				}
				identity := ""
				if selected != nil {
					identity = selected.Identity()
				}
				if m.selectNext != "" {
					selected = &agents.Skill{InStore: true, StorePath: m.selectNext}
					m.selectNext = ""
				}
				m.skills, m.dirty = msg.skills, msg.dirty
				m.applyFilter(selected)
				if skill := m.selectedSkill(); msg.periodic && skill != nil && skill.Identity() == identity {
					for i, version := range m.versions {
						if version.Hash == hash {
							m.cursor[versionsPane] = i
							m.loadDiff()
							break
						}
					}
					m.previewOffset = min(offset, m.previewLimit())
				}
			}
		}
	case refreshTick:
		if m.dialog == nil && !m.help && !m.filter && !m.loading && m.busy == "" {
			return m, tea.Batch(m.scan(true), tick())
		}
		return m, tick()
	case editorResult:
		m.setStatus("Editor closed", msg.err)
		return m, m.refresh()
	case operationResult:
		m.busy = ""
		m.setStatus(msg.text, msg.err)
		if msg.err != nil {
			m.selectNext = ""
		}
		return m, m.refresh()
	case tea.MouseMsg:
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.scrollPreview(-3)
		case tea.MouseButtonWheelDown:
			m.scrollPreview(3)
		}
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.previewOffset = min(m.previewOffset, m.previewLimit())
		m.helpOffset = min(m.helpOffset, m.helpLimit())
	case tea.KeyMsg:
		key := msg.String()
		if key == "ctrl+c" || (key == "q" && !m.filter && m.dialog == nil) {
			if m.busy != "" {
				m.setStatus(operationInProgress, nil)
				return m, nil
			}
			if m.cancel != nil {
				m.cancel()
			}
			return m, tea.Quit
		}
		if m.dialog != nil {
			return m, m.handleDialog(msg)
		}
		if m.busy != "" && strings.Contains("i u n R x e D S r s c enter I U  ", key) {
			return m, nil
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
		case "1", "2", "3", "4":
			m.setFocus(pane(key[0] - '1'))
		case "tab":
			m.setFocus((m.focus + 1) % paneCount)
		case "shift+tab":
			m.setFocus((m.focus + paneCount - 1) % paneCount)
		case "j", "down":
			if m.focus == previewPane {
				m.scrollPreview(1)
			} else {
				m.move(1)
			}
		case "k", "up":
			if m.focus == previewPane {
				m.scrollPreview(-1)
			} else {
				m.move(-1)
			}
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
		case "!":
			if m.failed {
				m.dialog = &dialog{title: "Error details", detail: m.status}
			}
		case "[", "]":
			delta := 1
			if key == "[" {
				delta = -1
			}
			m.tabs = (m.tabs + delta + 3) % 3
			m.previewOffset = 0
			m.loadDiff()
		case "/":
			m.setFocus(skillsPane)
			m.filter = true
		case "esc":
			if m.loading && m.cancel != nil {
				m.cancel()
				m.scanID++
				m.loading = false
				m.setStatus("Scan canceled", nil)
			}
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
			return m, m.importSkill()
		case "u":
			m.snapshotDialog()
		case "n":
			m.newDialog()
		case "R":
			m.renameDialog()
		case "x":
			m.deleteDialog()
		case "e":
			return m, m.editSkill()
		case "D":
			m.doctorDialog()
		case "I":
			m.installDialog()
		case "U":
			return m, m.upstreamUpdate()
		case "v":
			skill, version := m.selectedSkill(), m.selectedVersion()
			if m.origin == versionsPane && skill != nil && version != nil {
				if m.baseHash != "" {
					m.baseHash = ""
					m.setStatus("Cleared version comparison", nil)
				} else {
					m.baseHash, m.baseSkill = version.Hash, storeKey(skill)
					m.setStatus("Compare from "+version.ShortHash, nil)
				}
				m.tabs, m.previewOffset = 1, 0
				m.loadDiff()
			}
		case "S":
			m.batchDialog()
		case "r":
			m.setStatus("Rescanned skills", nil)
			return m, m.refresh()
		case "s", " ":
			if m.focus == agentsPane {
				return m, m.toggleShare()
			}
		case "enter", "c":
			if m.focus == versionsPane {
				m.restoreDialog()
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
	if focus != previewPane {
		m.origin = focus
	}
	if focus != m.focus {
		m.previewOffset = 0
	}
	if focus == versionsPane {
		m.tabs = 1
	} else if m.focus == versionsPane && focus != previewPane {
		m.tabs = 0
	}
	m.focus = focus
	m.loadDiff()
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

type refreshTick struct{}
type scanResult struct {
	id       int
	periodic bool
	skills   []agents.Skill
	dirty    map[string]bool
	err      error
}

func tick() tea.Cmd {
	return tea.Tick(5*time.Second, func(time.Time) tea.Msg { return refreshTick{} })
}

func (m *Model) refresh() tea.Cmd {
	return m.scan(false)
}

func (m *Model) scan(periodic bool) tea.Cmd {
	if m.cancel != nil {
		m.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.scanID++
	m.loading = true
	id, home, project, storage := m.scanID, m.home, m.project, m.store
	return func() tea.Msg {
		skills, err := agents.ScanContext(ctx, home, project, storage.Path)
		result := scanResult{id: id, periodic: periodic, skills: skills, dirty: make(map[string]bool), err: err}
		for _, skill := range skills {
			if ctx.Err() != nil {
				break
			}
			if skill.InStore {
				changed, err := storage.IsDirtyContext(ctx, storeKey(&skill))
				result.dirty[skill.StorePath] = changed
				if err != nil {
					result.err = err
					break
				}
			}
		}
		return result
	}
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
			if skill.Identity() == selected.Identity() {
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
	m.loadDiff()
}

func (m *Model) loadDiff() {
	m.diff = ""
	skill, version := m.selectedSkill(), m.selectedVersion()
	if skill == nil || !skill.InStore || m.tabs != 1 {
		return
	}
	var diff string
	var err error
	if m.origin == versionsPane {
		if version == nil {
			return
		}
		if m.baseHash != "" && m.baseSkill == storeKey(skill) {
			diff, err = m.store.DiffRange(storeKey(skill), m.baseHash, version.Hash)
		} else {
			diff, err = m.store.Diff(storeKey(skill), version.Hash)
		}
	} else {
		diff, err = m.store.WorkingDiff(storeKey(skill))
	}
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

func (m *Model) importSkill() tea.Cmd {
	skill := m.selectedSkill()
	if skill == nil {
		m.setStatus("No skill selected", nil)
		return nil
	}
	if skill.InStore {
		m.setStatus(skill.Name+" is already in the store", nil)
		return nil
	}
	if len(skill.Installations) == 0 {
		m.setStatus("No installation to import", nil)
		return nil
	}
	source := skill.Installations[0]
	if m.focus == agentsPane {
		agent := agents.Supported[m.cursor[agentsPane]]
		if installation := installationFor(skill, agent.ID, m.scope); installation != nil {
			source = *installation
		}
	}
	if source.Broken {
		m.setStatus("Cannot import a broken installation", nil)
		return nil
	}
	boundary := m.home
	if source.Scope == agents.Project {
		boundary = m.project
	}
	if err := m.store.ImportSkill(skill.Name, source.Path, true, boundary); err != nil {
		m.setStatus("Import failed", err)
		return nil
	}
	m.setStatus("Imported "+skill.Name, nil)
	return m.refresh()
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

func (m *Model) toggleShare() tea.Cmd {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.setStatus("Import a skill with i before sharing", nil)
		return nil
	}
	agent := agents.Supported[m.cursor[agentsPane]]
	dir := agent.SkillDir(m.home, m.project, m.scope)
	if m.scope == agents.Project && filepath.Clean(dir) == filepath.Clean(agent.SkillDir(m.home, m.project, agents.Global)) {
		m.setStatus("Press g to switch to global scope; the project and global skill directories are the same", nil)
		return nil
	}
	boundary := m.home
	if m.scope == agents.Project {
		boundary = m.project
	}
	installation := installationFor(skill, agent.ID, m.scope)
	if installation != nil {
		if installation.Broken {
			m.setStatus("Broken link; use D to inspect and repair it", nil)
			return nil
		}
		if !installation.PointsToStore {
			m.setStatus("A local installation already exists for "+agent.Name, nil)
			return nil
		}
		if err := m.store.UnshareFromAgent(filepath.Base(installation.Path), filepath.Dir(installation.Path), boundary); err != nil {
			m.setStatus("Unshare failed", err)
			return nil
		}
		m.setStatus("Unshared "+skill.Name+" from "+agent.Name, nil)
	} else {
		if err := m.store.ShareToAgent(storeKey(skill), dir, boundary); err != nil {
			m.setStatus("Share failed", err)
			return nil
		}
		m.setStatus("Shared "+skill.Name+" with "+agent.Name, nil)
	}
	return m.refresh()
}
