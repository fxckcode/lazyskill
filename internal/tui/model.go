package tui

import (
	"context"
	"errors"
	"fmt"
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

	detected      []agents.DetectedAgent
	detect        func(string, string) []agents.DetectedAgent
	showAllAgents bool
	skills        []agents.Skill
	matches       []int
	versions      []store.Version
	upstream      *store.UpstreamStatus
	updates       map[string]store.UpstreamCheckResult
	// provenance is keyed by skill identity and filled by scans, because
	// computing it reads lockfiles and installed files.
	provenance map[string]*store.SkillProvenance
	lockKeys   map[string]string
	focus      pane
	cursor     [paneCount]int
	scope      string
	query      string
	filter     bool
	help       bool
	tabs       int
	origin     pane
	dirty      map[string]bool
	dialog     *dialog
	loading    bool
	scanID     int
	cancel     context.CancelFunc
	busy       string
	selectNext string
	// selectPath selects the skill installed there after the next scan.
	selectPath          string
	hubID               int
	hubCancel           context.CancelFunc
	afterScan           func(*Model) tea.Cmd
	baseHash, baseSkill string
	previewCmd          tea.Cmd
	previewCancel       context.CancelFunc
	queryCancel         context.CancelFunc
	previewID, queryID  int
	reading, checking   bool

	width, height int
	previewOffset int
	helpOffset    int
	diff          string
	status        string
	failed        bool
}

func New(home, project string, storage *store.Store) *Model {
	return &Model{home: home, project: project, store: storage, scope: agents.Global, loading: true, detect: agents.Detect, updates: make(map[string]store.UpstreamCheckResult)}
}

func (m *Model) Init() tea.Cmd { return func() tea.Msg { return startScan{} } }

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	model, cmd := m.update(msg)
	pending := m.previewCmd
	m.previewCmd = nil
	return model, tea.Sequence(pending, cmd)
}

type previewResult struct {
	id, offset int
	history    bool
	versions   []store.Version
	upstream   *store.UpstreamStatus
	hash, diff string
	err        error
}

type queryResult struct {
	id    int
	apply func(*Model)
}

func (m *Model) queryStore(run func(context.Context) func(*Model)) tea.Cmd {
	if m.queryCancel != nil {
		m.queryCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.queryCancel = cancel
	m.queryID++
	m.checking = true
	id := m.queryID
	return func() tea.Msg { return queryResult{id, run(ctx)} }
}

func (m *Model) cancelReads() {
	if m.previewCancel != nil {
		m.previewCancel()
	}
	if m.queryCancel != nil {
		m.queryCancel()
	}
	m.previewID++
	m.queryID++
	m.reading, m.checking = false, false
}

func (m *Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case startScan:
		return m, scheduleRefresh(m.refresh())
	case scheduledScan:
		m.update(msg.scanResult)
		return m, tick()
	case hubResult:
		if msg.id == m.hubID {
			return m, msg.apply(m)
		}
	case queryResult:
		if msg.id == m.queryID {
			m.checking = false
			msg.apply(m)
		}
	case previewResult:
		if msg.id == m.previewID {
			m.reading = false
			if msg.err != nil {
				m.setStatus("Load preview failed", msg.err)
			} else if msg.history {
				m.versions = msg.versions
				m.upstream = msg.upstream
				for i, version := range m.versions {
					if version.Hash == msg.hash {
						m.cursor[versionsPane] = i
						break
					}
				}
				m.loadDiffAt(msg.offset)
			} else {
				m.diff = msg.diff
				m.previewOffset = min(msg.offset, m.previewLimit())
			}
		}
	case scanResult:
		if msg.id == m.scanID {
			m.loading = false
			if msg.err != nil {
				m.afterScan = nil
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
				if m.selectPath != "" {
					if installed := installedAt(msg.skills, m.selectPath); installed != nil {
						selected = installed
					}
					m.selectPath = ""
				}
				oldID := ""
				if selected := m.selectedAgent(); selected != nil {
					oldID = selected.Agent.ID
				}
				m.detected = msg.detected
				m.selectAgentID(oldID)
				m.skills, m.dirty, m.provenance, m.lockKeys = msg.skills, msg.dirty, msg.provenance, msg.lockKeys
				m.selectFiltered(selected)
				if skill := m.selectedSkill(); !msg.periodic || skill == nil || skill.Identity() != identity {
					offset, hash = 0, ""
				}
				m.loadVersionsAt(hash, offset)
				if m.afterScan != nil {
					next := m.afterScan
					m.afterScan = nil
					return m, next(m)
				}
			}
		}
	case refreshTick:
		if m.dialog == nil && !m.help && !m.filter && !m.loading && !m.checking && !m.reading && m.busy == "" {
			return m, scheduleRefresh(m.scan(true))
		}
		return m, tick()
	case editorResult:
		m.setStatus("Editor closed", msg.err)
		return m, m.refresh()
	case upstreamResult:
		m.busy = ""
		if errors.Is(msg.err, store.ErrUpstreamConflict) {
			m.status, m.failed = "Upstream merge conflict for "+msg.name, true
			m.dialog = &dialog{title: "Upstream merge conflict · " + msg.name, detail: "Local edits conflicted with upstream; the stored skill was left unchanged.\n\n" + msg.err.Error()}
			return m, nil
		}
		if msg.lockScope != "" && errors.Is(msg.err, store.ErrSkillDirty) {
			// Edited after the last scan: ask before anything is discarded.
			m.setStatus("Update from source not applied", msg.err)
			if skill := m.selectedSkill(); skill != nil && skill.Identity() == msg.identity {
				m.modifiedLockDialog(*skill, msg.lockScope, msg.lockKey)
			}
			return m, m.refresh()
		}
		if msg.err != nil {
			m.setStatus("Update from source failed", msg.err)
			return m, nil
		}
		switch msg.result.Outcome {
		case store.UpstreamUpdated:
			delete(m.updates, msg.key)
			status := fmt.Sprintf("Updated %s from source", msg.name)
			if msg.result.PreviousCommit != "" || msg.result.Commit != "" {
				status = fmt.Sprintf("Updated %s from source (%s)", msg.name, commitChange(msg.result.PreviousCommit, msg.result.Commit))
			}
			m.setStatus(status, nil)
		case store.UpstreamUpToDate:
			delete(m.updates, msg.key)
			status := fmt.Sprintf("%s is already up to date", msg.name)
			if msg.result.Commit != "" {
				status = fmt.Sprintf("%s is already up to date (%s)", msg.name, shortCommit(msg.result.Commit))
			}
			m.setStatus(status, nil)
		case store.UpstreamPinned:
			m.setStatus(fmt.Sprintf("%s is pinned to %s (%s); not updated", msg.name, msg.result.Ref, shortCommit(msg.result.Commit)), nil)
		}
		return m, m.refresh()
	case checkUpdatesResult:
		m.busy = ""
		m.updates = make(map[string]store.UpstreamCheckResult, len(msg.results))
		var lines []string
		var available []store.UpdateTarget
		for _, result := range msg.results {
			m.updates[updateKey(result.ManagedBy, result.Key)] = result
			label := skillLabel(result.Key, result.LockScope)
			line := fmt.Sprintf("%s: %s", label, result.State)
			if result.State == store.CheckUpdateAvailable && result.CurrentCommit != "" && result.RemoteCommit != "" {
				line = fmt.Sprintf("%s: update available (%s → %s)", label, shortCommit(result.CurrentCommit), shortCommit(result.RemoteCommit))
			}
			if result.Dirty {
				line += " [dirty]"
			}
			if result.Error != "" {
				line += " — " + result.Error
			}
			lines = append(lines, line)
			if result.State == store.CheckUpdateAvailable && result.Error == "" {
				available = append(available, store.UpdateTarget{Key: result.Key, ManagedBy: result.ManagedBy, LockScope: result.LockScope})
			}
		}
		if len(lines) == 0 {
			lines = append(lines, "No stored skills to check.")
		}
		m.setStatus(fmt.Sprintf("%d updates available", len(available)), msg.err)
		options := []dialogOption{}
		if len(available) > 0 {
			options = append(options, dialogOption{fmt.Sprintf("Update available skills (%d)", len(available)), func() tea.Cmd {
				m.busy = "Updating sources"
				storage, home, project := m.store, m.home, m.project
				return func() tea.Msg {
					// Only the skills confirmed by this check are updated.
					results, err := storage.UpdateSelectedSources(home, project, available, false)
					return batchUpdateResult{results, err}
				}
			}})
		}
		options = append(options, dialogOption{"Close", func() tea.Cmd { return nil }})
		m.dialog = &dialog{title: "Source updates", detail: strings.Join(lines, "\n"), options: options}
		return m, nil
	case batchUpdateResult:
		m.busy = ""
		var lines []string
		updated, failed := 0, 0
		for _, result := range msg.results {
			label := skillLabel(result.Key, result.LockScope)
			line := fmt.Sprintf("%s: %s", label, result.Outcome)
			if result.Outcome == store.BatchUpdated && result.PreviousCommit != "" && result.Commit != "" {
				line = fmt.Sprintf("%s: updated (%s → %s)", label, shortCommit(result.PreviousCommit), shortCommit(result.Commit))
			}
			if result.Error != "" {
				line += " — " + result.Error
				failed++
			}
			lines = append(lines, line)
			if result.Outcome == store.BatchUpdated || result.Outcome == store.BatchUpToDate {
				delete(m.updates, updateKey(result.ManagedBy, result.Key))
			}
			if result.Outcome == store.BatchUpdated {
				updated++
			}
		}
		if len(lines) == 0 {
			lines = append(lines, "No stored skills to update.")
		}
		m.status, m.failed = fmt.Sprintf("%d updated, %d failed", updated, failed), failed > 0 || msg.err != nil
		m.dialog = &dialog{title: "Update results", detail: strings.Join(lines, "\n"), options: []dialogOption{{"Close", func() tea.Cmd { return nil }}}}
		return m, m.refresh()
	case operationResult:
		m.busy = ""
		if msg.retryIncomplete != nil {
			m.selectNext = ""
			m.dialog = &dialog{
				title: "Incomplete link registry", confirm: true,
				detail: "Links in other projects may become dangling.\n" + msg.text + " anyway? (y/n)",
				submit: func(string) tea.Cmd { return msg.retryIncomplete() },
			}
			return m, nil
		}
		if msg.results != nil {
			ok, failed := 0, 0
			names := []string{}
			lines := []string{}
			for _, r := range msg.results {
				if r.Error != "" {
					failed++
					lines = append(lines, r.Agent+": [error] "+r.Error)
				} else {
					ok++
					names = append(names, r.Agent)
					lines = append(lines, r.Agent+": [ok] "+r.Status)
				}
			}
			if failed > 0 {
				m.status = fmt.Sprintf("%s: %d ok, %d failed", msg.text, ok, failed)
				m.failed = true
				m.dialog = &dialog{title: "Share results · " + msg.resultsTitle, detail: strings.Join(lines, "\n")}
			} else if msg.err != nil {
				m.setStatus(msg.text, msg.err)
			} else if ok == 0 {
				m.setStatus(msg.text+": no managed links in "+m.scope, nil)
			} else {
				prep := "with"
				if strings.HasPrefix(msg.text, "Unshared ") {
					prep = "from"
				}
				noun := "agents"
				if ok == 1 {
					noun = "agent"
				}
				m.setStatus(fmt.Sprintf("%s %s %d %s (%s)", msg.text, prep, ok, noun, strings.Join(names, ", ")), nil)
			}
		} else {
			m.setStatus(msg.text, msg.err)
		}
		if msg.err != nil {
			m.afterScan = nil
			m.selectNext = ""
		}
		return m, m.refresh()
	case tea.MouseMsg:
		if msg.Button == tea.MouseButtonLeft && msg.Action == tea.MouseActionPress && m.dialog == nil && !m.help && !m.filter {
			l := m.layout()
			if msg.X < 0 || msg.Y < 0 || msg.Y >= l.body || msg.X >= m.width {
				break
			}
			if msg.X < l.left {
				if msg.Y < l.skills {
					if m.focus != skillsPane {
						m.setFocus(skillsPane)
					}
					row := msg.Y - 2
					if row >= 0 && row < l.skills-3 && len(m.matches) > 0 {
						start, end := window(m.cursor[skillsPane], len(m.matches), l.skills-3)
						idx := start + row
						if idx < end && idx != m.cursor[skillsPane] {
							m.cursor[skillsPane] = idx
							m.loadVersions()
						}
					}
				} else if msg.Y < l.skills+l.agents {
					if m.focus != agentsPane {
						m.setFocus(agentsPane)
					}
					visible := m.visibleAgents()
					row := msg.Y - l.skills - 2
					if row >= 0 && row < l.agents-3 {
						start, end := window(m.cursor[agentsPane], len(visible), l.agents-3)
						idx := start + row
						if idx < end {
							m.cursor[agentsPane] = idx
						}
					}
				} else {
					if m.focus != versionsPane {
						m.setFocus(versionsPane)
					}
					vh := l.body - l.skills - l.agents
					row := msg.Y - l.skills - l.agents - 2
					if row >= 0 && row < vh-3 && len(m.versions) > 0 {
						start, end := window(m.cursor[versionsPane], len(m.versions), vh-3)
						idx := start + row
						if idx < end && idx != m.cursor[versionsPane] {
							m.cursor[versionsPane] = idx
							m.previewOffset = 0
							m.loadDiff()
						}
					}
				}
			} else {
				if m.focus != previewPane {
					m.setFocus(previewPane)
				}
				if msg.Y == 1 {
					col := msg.X - l.left - 2
					_, spans := previewHeader(l.right-4, m.tabs)
					for tab, span := range spans {
						if col >= span[0] && col < span[1] {
							if m.tabs != tab {
								m.tabs = tab
								m.previewOffset = 0
								m.loadDiff()
							}
							break
						}
					}
				}
			}
		}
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
			m.cancelReads()
			if m.hubCancel != nil {
				m.hubCancel()
			}
			return m, tea.Quit
		}
		if m.dialog != nil {
			return m, m.handleDialog(msg)
		}
		if m.busy != "" && strings.Contains("i u n R x e D S r s c enter I U C y z m  ", key) {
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
		case "m":
			m.actionsDialog()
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
			if m.checking || m.reading {
				m.cancelReads()
				m.setStatus("Store read canceled", nil)
			}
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
		case "a":
			if m.busy != "" {
				return m, nil
			}
			id := ""
			if selected := m.selectedAgent(); selected != nil {
				id = selected.Agent.ID
			}
			m.showAllAgents = !m.showAllAgents
			m.selectAgentID(id)
			if m.showAllAgents {
				m.setStatus("Showing all supported agents", nil)
			} else {
				m.setStatus("Showing detected agents only", nil)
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
			return m, m.snapshotDialog()
		case "n":
			m.newDialog()
		case "R":
			m.renameDialog()
		case "y":
			m.duplicateDialog()
		case "x":
			m.deleteDialog()
		case "e":
			return m, m.editSkill()
		case "D":
			return m, m.doctorDialog()
		case "z":
			return m, m.undoDialog()
		case "I":
			m.installDialog()
		case "U":
			return m, m.upstreamUpdate()
		case "C":
			if m.busy != "" {
				return m, nil
			}
			m.busy = "Checking Git sources"
			storage, home, project := m.store, m.home, m.project
			return m, func() tea.Msg {
				results, err := storage.CheckAllUpstreamsWithLocksContext(context.Background(), home, project)
				return checkUpdatesResult{results, err}
			}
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
			m.openShareFlow()
		case "r":
			m.setStatus("Rescanned skills", nil)
			return m, m.refresh()
		case "s", " ":
			if m.focus == agentsPane {
				return m, m.toggleShare()
			}
			if m.focus == skillsPane && key == "s" {
				m.openShareFlow()
				return m, nil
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

func (m *Model) detectedCount() int {
	count := 0
	for _, d := range m.detected {
		if d.Detected() {
			count++
		}
	}
	return count
}

func (m *Model) visibleAgents() []agents.DetectedAgent {
	if m.detected == nil {
		return agents.DetectWith("", "", nil)
	}
	var detected []agents.DetectedAgent
	for _, d := range m.detected {
		if d.Detected() {
			detected = append(detected, d)
		}
	}
	if m.showAllAgents || len(detected) == 0 {
		return m.detected
	}
	return detected
}
func (m *Model) selectedAgent() *agents.DetectedAgent {
	list := m.visibleAgents()
	i := m.cursor[agentsPane]
	if i < 0 || i >= len(list) {
		return nil
	}
	return &list[i]
}
func (m *Model) selectAgentID(id string) {
	list := m.visibleAgents()
	for i, d := range list {
		if id != "" && d.Agent.ID == id {
			m.cursor[agentsPane] = i
			return
		}
	}
	m.cursor[agentsPane] = clampCursor(m.cursor[agentsPane], len(list))
}
func (m *Model) move(delta int) {
	var count int
	switch m.focus {
	case skillsPane:
		count = len(m.matches)
	case agentsPane:
		count = len(m.visibleAgents())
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

type startScan struct{}
type refreshTick struct{}
type scanResult struct {
	id         int
	periodic   bool
	skills     []agents.Skill
	detected   []agents.DetectedAgent
	dirty      map[string]bool
	provenance map[string]*store.SkillProvenance
	lockKeys   map[string]string
	err        error
}

type scheduledScan struct{ scanResult }

func scheduleRefresh(scan tea.Cmd) tea.Cmd {
	return func() tea.Msg { return scheduledScan{scan().(scanResult)} }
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
	id, home, project, storage, detect := m.scanID, m.home, m.project, m.store, m.detect
	if detect == nil {
		detect = agents.Detect
	}
	return func() tea.Msg {
		skills, err := agents.ScanContext(ctx, home, project, storage.Path)
		result := scanResult{id: id, periodic: periodic, skills: skills, detected: detect(home, project), dirty: make(map[string]bool), provenance: make(map[string]*store.SkillProvenance, len(skills)), lockKeys: make(map[string]string), err: err}
		locks := store.LoadLockSnapshot(home, project)
		for _, skill := range skills {
			if ctx.Err() != nil {
				break
			}
			result.provenance[skill.Identity()] = locks.ProvenanceFor(home, project, skill)
			if !skill.InStore {
				result.lockKeys[skill.Identity()] = locks.LockKey(home, project, skill)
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
	m.selectFiltered(selected)
	m.loadVersions()
}

func (m *Model) selectFiltered(selected *agents.Skill) {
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
}

func (m *Model) loadVersions() {
	m.loadVersionsAt("", 0)
}

func (m *Model) startPreview() (context.Context, int) {
	if m.previewCancel != nil {
		m.previewCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.previewCancel = cancel
	m.previewID++
	m.reading = false
	return ctx, m.previewID
}

func (m *Model) loadVersionsAt(hash string, offset int) {
	ctx, id := m.startPreview()
	m.versions = nil
	m.upstream = nil
	m.diff = ""
	m.cursor[versionsPane], m.previewOffset = 0, 0
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.previewOffset = min(offset, m.previewLimit())
		return
	}
	key, storage := storeKey(skill), m.store
	m.reading = true
	m.previewCmd = func() tea.Msg {
		versions, err := storage.HistoryContext(ctx, key)
		status, statusErr := storage.UpstreamStatusContext(ctx, key)
		if err == nil {
			err = statusErr
		}
		return previewResult{id: id, history: true, versions: versions, upstream: &status, hash: hash, offset: offset, err: err}
	}
}

func (m *Model) loadDiff() {
	m.loadDiffAt(m.previewOffset)
}

func (m *Model) loadDiffAt(offset int) {
	if m.reading && m.versions == nil && m.selectedSkill() != nil && m.selectedSkill().InStore {
		return
	}
	ctx, id := m.startPreview()
	m.diff = ""
	skill, version := m.selectedSkill(), m.selectedVersion()
	if skill == nil || !skill.InStore || m.tabs != 1 {
		m.previewOffset = min(offset, m.previewLimit())
		return
	}
	key, storage := storeKey(skill), m.store
	run := func() (string, error) { return storage.WorkingDiffContext(ctx, key) }
	if m.origin == versionsPane {
		if version == nil {
			return
		}
		base, hash := m.baseHash, version.Hash
		if base != "" && m.baseSkill == key {
			run = func() (string, error) { return storage.DiffRangeContext(ctx, key, base, hash) }
		} else {
			run = func() (string, error) { return storage.DiffContext(ctx, key, hash) }
		}
	} else {
		run = func() (string, error) { return storage.WorkingDiffContext(ctx, key) }
	}
	m.reading = true
	m.previewCmd = func() tea.Msg {
		diff, err := run()
		return previewResult{id: id, diff: diff, offset: offset, err: err}
	}
}

func storeKey(skill *agents.Skill) string {
	return filepath.Base(skill.StorePath)
}

// updateKey keys m.updates: a stored skill by its store key, and a lockfile
// skill by its lockfile and name.
func updateKey(managedBy, key string) string {
	if managedBy == "" || managedBy == store.ManagedByLazyskill {
		return key
	}
	return managedBy + "\x00" + key
}

func (m *Model) updateKeyFor(skill agents.Skill) string {
	if skill.InStore {
		return storeKey(&skill)
	}
	if provenance := m.lockedProvenance(skill); provenance != nil {
		return updateKey(provenance.ManagedBy, m.lockKeys[skill.Identity()])
	}
	return ""
}

// lockedProvenance returns the provenance of a skill a skills lockfile manages,
// or nil.
func (m *Model) lockedProvenance(skill agents.Skill) *store.SkillProvenance {
	provenance := m.provenance[skill.Identity()]
	if skill.InStore || provenance == nil ||
		(provenance.ManagedBy != store.ManagedBySkillsProject && provenance.ManagedBy != store.ManagedBySkillsGlobal) {
		return nil
	}
	return provenance
}

func skillLabel(key, lockScope string) string {
	if lockScope == "" {
		return key
	}
	return key + " [skills:" + lockScope + "]"
}

func commitChange(previous, current string) string {
	return strings.TrimSpace(shortCommit(previous) + " → " + shortCommit(current))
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
	if m.focus == agentsPane && m.selectedAgent() == nil {
		return nil
	}
	source := m.importSource(skill)
	if source.Broken {
		m.setStatus("Cannot import a broken installation", nil)
		return nil
	}
	boundary := m.home
	for _, agent := range agents.Supported {
		if agent.ID == source.AgentID {
			boundary = agent.SkillBoundary(m.home, m.project, source.Scope)
			break
		}
	}
	name, storage, home, project := skill.Name, m.store, m.home, m.project
	return m.perform("Imported "+name, func() error {
		return storage.ImportSkillWithProvenance(name, source.Path, true, home, project, boundary)
	})
}

// importSource picks the installation an import adopts: the one of the
// highlighted agent, or the first one.
func (m *Model) importSource(skill *agents.Skill) agents.Installation {
	source := skill.Installations[0]
	if m.focus == agentsPane {
		if agent := m.selectedAgent(); agent != nil {
			if installation := installationFor(skill, agent.ID, m.scope); installation != nil {
				source = *installation
			}
		}
	}
	// The skills CLI links agent directories to the copy it keeps, which is the
	// one that can be adopted.
	if provenance := m.lockedProvenance(*skill); provenance != nil && source.IsSymlink {
		for _, installation := range skill.Installations {
			if !installation.IsSymlink && !installation.Broken && installation.Scope == provenance.LockScope {
				return installation
			}
		}
	}
	return source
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
	if skill == nil {
		m.setStatus("No skill selected", nil)
		return nil
	}
	if !skill.InStore {
		var targetID, targetName string
		if target := m.selectedAgent(); target != nil {
			targetID, targetName = target.ID, target.Name
		}
		targetScope := m.scope
		m.confirmImportShare(func(m *Model) tea.Cmd {
			if targetID != "" {
				if refreshed := m.selectedSkill(); refreshed != nil {
					if inst := installationFor(refreshed, targetID, targetScope); inst != nil && inst.PointsToStore {
						m.setStatus("Imported and linked "+refreshed.Name+" for "+targetName, nil)
						return nil
					}
				}
			}
			return m.toggleShare()
		})
		return nil
	}
	agent := m.selectedAgent()
	if agent == nil {
		return nil
	}
	dir := agent.SkillDir(m.home, m.project, m.scope)
	if m.scope == agents.Project && filepath.Clean(dir) == filepath.Clean(agent.SkillDir(m.home, m.project, agents.Global)) {
		m.setStatus("Press g to switch to global scope; the project and global skill directories are the same", nil)
		return nil
	}
	boundary := agent.SkillBoundary(m.home, m.project, m.scope)
	key, storage := storeKey(skill), m.store
	installation := installationFor(skill, agent.ID, m.scope)
	others := agents.SharedConsumers(agent.ID, m.home, m.project, m.scope)
	names := []string{}
	for _, o := range others {
		names = append(names, o.Name)
	}
	if installation != nil {
		if installation.Broken {
			m.setStatus("Broken link; use D to inspect and repair it", nil)
			return nil
		}
		if !installation.PointsToStore {
			m.setStatus("A local installation already exists for "+agent.Name, nil)
			return nil
		}
		path := installation.Path
		run := func() tea.Cmd {
			return m.perform("Unshared "+skill.Name+" from "+agent.Name, func() error { return storage.UnshareInstallation(key, path, boundary) })
		}
		if len(names) > 0 {
			m.dialog = &dialog{title: "Unshare shared path", confirm: true, detail: fmt.Sprintf("%s shares this path with %s. Unshare from all of them? (y/n)", agent.Name, strings.Join(names, ", ")), submit: func(string) tea.Cmd { return run() }}
			return nil
		}
		return run()
	}
	action := "Shared " + skill.Name + " with " + agent.Name
	if len(names) > 0 {
		action += " (shared with " + strings.Join(names, ", ") + ")"
	}
	return m.perform(action, func() error { return storage.ShareToAgent(key, dir, boundary) })
}
