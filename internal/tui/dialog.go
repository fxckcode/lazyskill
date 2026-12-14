package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
	"github.com/fxckcode/lazyskill/internal/store"
)

type dialogOption struct {
	label string
	run   func() tea.Cmd
}

type dialog struct {
	options             []dialogOption
	selected            int
	title, text, detail string
	offset              int
	confirm             bool
	submit              func(string) tea.Cmd
	// back replaces closing on Esc with a return to the previous step.
	back func()
	// wait marks a dialog waiting for a command: only Esc acts, by calling it.
	wait func()
	// marks turns options into a checklist that choose receives.
	marks  []bool
	choose func([]int) tea.Cmd
	// notes follow their option and stay visible when its label is clipped.
	notes []string
	hint  string
}

// closeDialog closes d, returning to the previous step when it has one.
func (m *Model) closeDialog(d *dialog) {
	m.dialog = nil
	if d.back != nil {
		d.back()
	}
}

// pick runs option i, or toggles its mark in a checklist.
func (m *Model) pick(d *dialog, i int) tea.Cmd {
	if d.marks != nil {
		d.marks[i] = !d.marks[i]
		return nil
	}
	m.dialog = nil
	return d.options[i].run()
}

// confirmMarks passes the checked rows, or the highlighted one, to choose.
func (m *Model) confirmMarks(d *dialog) tea.Cmd {
	var chosen []int
	for i, marked := range d.marks {
		if marked {
			chosen = append(chosen, i)
		}
	}
	if len(chosen) == 0 {
		chosen = []int{d.selected}
	}
	m.dialog = nil
	return d.choose(chosen)
}

type editorResult struct{ err error }
type operationResult struct {
	text            string
	results         []store.LinkResult
	resultsTitle    string
	err             error
	retryIncomplete func() tea.Cmd
}

func (m *Model) handleDialog(key tea.KeyMsg) tea.Cmd {
	d := m.dialog
	if d.wait != nil {
		if key.Type == tea.KeyEsc {
			d.wait()
		}
		return nil
	}
	if len(d.options) > 0 {
		switch key.String() {
		case "esc":
			m.closeDialog(d)
		case "j", "down":
			d.selected = min(d.selected+1, len(d.options)-1)
		case "k", "up":
			d.selected = max(d.selected-1, 0)
		case "J":
			d.offset = min(d.offset+1, m.dialogDetailLimit(d))
		case "K":
			d.offset = max(0, d.offset-1)
		case "pgdown":
			d.offset = min(d.offset+max(1, m.helpRows()/2), m.dialogDetailLimit(d))
		case "pgup":
			d.offset = max(0, d.offset-max(1, m.helpRows()/2))
		case "enter":
			if d.marks != nil {
				return m.confirmMarks(d)
			}
			return m.pick(d, d.selected)
		case " ":
			if d.marks != nil {
				return m.pick(d, d.selected)
			}
		case "a":
			if d.marks != nil {
				all := !slices.Contains(d.marks, false)
				for i := range d.marks {
					d.marks[i] = !all
				}
			}
		default:
			k := key.String()
			if len(k) == 1 && k[0] >= '1' && k[0] <= '9' {
				i := int(k[0] - '1')
				if i < len(d.options) {
					return m.pick(d, i)
				}
			}
		}
		return nil
	}
	switch key.Type {
	case tea.KeyEsc:
		m.closeDialog(d)
		return nil
	case tea.KeyEnter:
		if d.submit == nil {
			m.dialog = nil
		} else if !d.confirm {
			m.dialog = nil
			return d.submit(d.text)
		}
		return nil
	}
	if d.submit == nil {
		switch key.String() {
		case "j", "down":
			d.offset++
		case "k", "up":
			d.offset = max(0, d.offset-1)
		case "pgdown":
			d.offset += m.helpRows()
		case "pgup":
			d.offset = max(0, d.offset-m.helpRows())
		}
		return nil
	}
	if d.confirm {
		switch key.String() {
		case "y", "Y":
			m.dialog = nil
			return d.submit("y")
		case "n", "N":
			m.dialog = nil
		}
		return nil
	}
	switch key.Type {
	case tea.KeyRunes:
		d.text += string(key.Runes)
	case tea.KeySpace:
		d.text += " "
	case tea.KeyBackspace:
		runes := []rune(d.text)
		if len(runes) > 0 {
			d.text = string(runes[:len(runes)-1])
		}
	case tea.KeyCtrlU:
		d.text = ""
	}
	return nil
}

func (m *Model) newDialog() {
	m.dialog = &dialog{title: "New skill", submit: func(name string) tea.Cmd {
		name = strings.TrimSpace(name)
		m.query = ""
		m.selectNext = filepath.Join(m.store.Path, name)
		cmd := m.perform("Created "+name, func() error {
			_, err := m.store.CreateSkill(name, "")
			return err
		})
		m.busy = "Creating " + name
		return cmd
	}}
}

func (m *Model) snapshotDialog() tea.Cmd {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.setStatus("Import a skill with i before saving a local version", nil)
		return nil
	}
	key, label, storage, identity := storeKey(skill), skill.Name, m.store, skill.Identity()
	return m.queryStore(func(ctx context.Context) func(*Model) {
		dirty, err := storage.IsDirtyContext(ctx, key)
		return func(m *Model) {
			if current := m.selectedSkill(); current == nil || current.Identity() != identity || m.dialog != nil {
				return
			}
			if err != nil || !dirty {
				m.setStatus("No changes to save", err)
				return
			}
			m.dialog = &dialog{title: "Save local version", detail: "Save local edits to this skill's Git history (does not fetch from remote).", text: "Update " + label, submit: func(message string) tea.Cmd {
				return m.perform("Saved local version of "+key, func() error { return storage.UpdateSkill(key, message) })
			}}
		}
	})
}

func (m *Model) restoreDialog() {
	skill, version := m.selectedSkill(), m.selectedVersion()
	if skill == nil || version == nil {
		m.setStatus("No version selected", nil)
		return
	}
	key, hash := storeKey(skill), version.Hash
	m.dialog = &dialog{title: "Restore version", detail: fmt.Sprintf("Restore %s to %s? (y/n)", skill.Name, version.ShortHash), confirm: true,
		submit: func(string) tea.Cmd {
			return m.perform("Restore "+key, func() error { return m.store.CheckoutVersion(key, hash) })
		}}
}

func (m *Model) deleteDialog() {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.setStatus("No stored skill selected", nil)
		return
	}
	key := storeKey(skill)
	m.dialog = &dialog{title: "Delete skill", detail: fmt.Sprintf("Delete %s from store and unlink its agents? (y/n)", skill.Name), confirm: true,
		submit: func(string) tea.Cmd {
			return m.performKeyChange("Delete "+key, "", func(force bool) error {
				return m.store.DeleteSkillWithOptions(key, m.home, m.project, force)
			})
		}}
}

func (m *Model) renameDialog() {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.setStatus("No stored skill selected", nil)
		return
	}
	key := storeKey(skill)
	m.dialog = &dialog{title: "New skill name", text: key, submit: func(name string) tea.Cmd {
		name = strings.TrimSpace(name)
		return m.performKeyChange("Rename "+key, filepath.Join(m.store.Path, name), func(force bool) error {
			return m.store.RenameSkillWithOptions(key, name, m.home, m.project, force)
		})
	}}
}

func (m *Model) openShareFlow() {
	skill := m.selectedSkill()
	if skill == nil {
		m.setStatus("No skill selected", nil)
		return
	}
	if !skill.InStore {
		m.confirmImportShare(func(m *Model) tea.Cmd { m.shareDialog(); return nil })
		return
	}
	m.shareDialog()
}

func (m *Model) confirmImportShare(next func(*Model) tea.Cmd) {
	skill := m.selectedSkill()
	if skill == nil || len(skill.Installations) == 0 {
		m.setStatus("No installation to import", nil)
		return
	}
	source := m.importSource(skill)
	if source.Broken {
		m.setStatus("Cannot import a broken installation", nil)
		return
	}
	name := source.AgentID
	if a, ok := agents.AgentByID(source.AgentID); ok {
		name = a.Name
	}
	m.dialog = &dialog{title: "Import & share " + skill.Name, confirm: true, detail: fmt.Sprintf("Source: %s (%s)\nImport into the central store (replacing its source with a managed link) and continue sharing? (y/n)", name, source.Scope), submit: func(string) tea.Cmd { m.afterScan = next; return m.importSkill() }}
}

func (m *Model) shareDialog() {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		return
	}
	key, name, scope := storeKey(skill), skill.Name, m.scope
	lines := []string{}
	if err := store.CheckSymlinkSupport(); err != nil {
		lines = append(lines, "Warning: "+store.ExplainSymlinkError(err))
	}
	locals := []string{}
	for _, d := range m.detected {
		if !d.Detected() {
			continue
		}
		badge := "(cfg)"
		if d.Status == agents.StatusInstalled {
			badge = "(CLI)"
		}
		state := "[--]"
		if i := installationFor(skill, d.Agent.ID, scope); i != nil {
			state = "[local - preserved]"
			if i.PointsToStore {
				state = "[linked]"
			}
			if i.Broken {
				state = "[broken]"
			}
			if !i.PointsToStore && !i.Broken {
				locals = append(locals, d.Agent.Name)
			}
		} else if dir := d.Agent.SkillDir(m.home, m.project, scope); dir != "" {
			if _, err := os.Lstat(filepath.Join(dir, key)); err == nil {
				state = "[local - preserved]"
				locals = append(locals, d.Agent.Name)
			}
		}
		lines = append(lines, d.Agent.Name+" "+badge+" "+state)
	}
	if len(lines) == 0 {
		lines = append(lines, "No CLI agents detected automatically.")
	}
	seen := map[string]bool{}
	for _, a := range agents.Supported {
		dir := a.SkillDir(m.home, m.project, scope)
		others := agents.SharedConsumers(a.ID, m.home, m.project, scope)
		if len(others) == 0 || seen[dir] {
			continue
		}
		seen[dir] = true
		names := []string{a.Name}
		for _, o := range others {
			names = append(names, o.Name)
		}
		rel, err := filepath.Rel(map[bool]string{true: m.home, false: m.project}[scope == agents.Global], dir)
		if err != nil {
			rel = dir
		}
		lines = append(lines, "Shared path: "+strings.Join(names, ", ")+" ("+filepath.ToSlash(rel)+")")
	}
	if len(locals) > 0 {
		lines = append(lines, "Local copies preserved (not overwritten): "+strings.Join(locals, ", "))
	}
	run := func(remove, all bool) tea.Cmd {
		action := "Shared"
		if remove {
			action = "Unshared"
		}
		m.busy = action + " " + name
		return func() tea.Msg {
			results, err := m.store.SetAgentLinksWithOptions(key, "all", scope, m.home, m.project, remove, store.LinkOptions{Detected: m.detected, IncludeUndetected: all})
			return operationResult{text: action + " " + name, results: results, resultsTitle: name + " (" + scope + ")", err: err}
		}
	}
	options := []dialogOption{}
	if n := m.detectedCount(); n > 0 {
		options = append(options, dialogOption{fmt.Sprintf("Share with detected agents (%d)", n), func() tea.Cmd { return run(false, false) }})
	}
	options = append(options, dialogOption{fmt.Sprintf("Unshare from %s scope", scope), func() tea.Cmd { return run(true, false) }}, dialogOption{fmt.Sprintf("Share with all supported agents (%d)", len(agents.Supported)), func() tea.Cmd { return run(false, true) }})
	other := agents.Global
	if scope == agents.Global {
		other = agents.Project
	}
	options = append(options, dialogOption{"Switch scope to " + other, func() tea.Cmd { m.scope = other; m.shareDialog(); return nil }})
	m.dialog = &dialog{title: "Share · " + name + " (" + scope + ")", detail: strings.Join(lines, "\n"), options: options}
}

func (m *Model) duplicateDialog() {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.setStatus("Select a stored skill to duplicate", nil)
		return
	}
	key, storage := storeKey(skill), m.store
	m.dialog = &dialog{title: "Duplicate " + key, detail: "Enter a new store key", submit: func(input string) tea.Cmd {
		name := strings.TrimSpace(input)
		m.query = ""
		m.selectNext = filepath.Join(storage.Path, name)
		return m.perform("Duplicated "+key+" to "+name, func() error {
			_, err := storage.DuplicateSkill(key, name)
			return err
		})
	}}
}

func (m *Model) doctorDialog() tea.Cmd {
	storage, home, project := m.store, m.home, m.project
	return m.queryStore(func(ctx context.Context) func(*Model) {
		issues, err := storage.DoctorContext(ctx, home, project)
		return func(m *Model) { m.showDoctor(issues, err) }
	})
}

func (m *Model) showDoctor(issues []store.DoctorIssue, err error) {
	if err != nil {
		m.setStatus("Doctor failed", err)
		return
	}
	report, reportErr := m.store.InspectRegistry()
	if len(issues) == 0 && (reportErr != nil || !report.Incomplete) {
		m.dialog = &dialog{title: "Doctor", detail: "No issues found"}
		return
	}
	details := []string{"Repair store issues and remove broken managed links? (y/n)", ""}
	for _, issue := range issues {
		details = append(details, issue.Kind+" · "+issue.Path, issue.Detail)
	}
	if reportErr == nil && report.Incomplete {
		details = append(details, "", "Registry verification guide (incomplete registry):")
		for _, entry := range report.Entries {
			details = append(details, "["+entry.Status+"] "+entry.Path+" ("+entry.Key+")")
		}
		details = append(details, report.Guidance...)
	}
	m.dialog = &dialog{title: "Doctor", detail: strings.Join(details, "\n"), confirm: true, submit: func(string) tea.Cmd {
		return m.perform("Repair", func() error {
			_, err := m.store.Repair(m.home, m.project)
			return err
		})
	}}
}

func (m *Model) undoDialog() tea.Cmd {
	storage := m.store
	return m.queryStore(func(ctx context.Context) func(*Model) {
		deleted, err := storage.DeletedSkillsContext(ctx)
		return func(m *Model) {
			if err != nil {
				m.setStatus("Find deleted skills failed", err)
				return
			}
			if len(deleted) == 0 {
				m.dialog = &dialog{title: "Restore deleted skill", detail: "No deleted skills"}
				return
			}
			keys := make([]string, 0, len(deleted))
			for _, skill := range deleted {
				keys = append(keys, skill.Key)
			}
			m.dialog = &dialog{title: "Restore deleted skill", text: keys[0], detail: strings.Join(keys, "\n"), submit: func(input string) tea.Cmd {
				for _, skill := range deleted {
					if skill.Key == strings.TrimSpace(input) {
						m.query = ""
						m.selectNext = filepath.Join(storage.Path, skill.Key)
						return m.perform("Restored "+skill.Key, func() error { return storage.RestoreDeletedSkill(skill.Key, skill.CommitHash) })
					}
				}
				m.setStatus("Choose a deleted skill key", nil)
				return nil
			}}
		}
	})
}

type upstreamResult struct {
	name, key string
	result    store.UpstreamUpdateResult
	err       error
	// Set for a lockfile skill, to ask again when it has local edits.
	identity, lockScope, lockKey string
}

type checkUpdatesResult struct {
	results []store.UpstreamCheckResult
	err     error
}
type batchUpdateResult struct {
	results []store.UpstreamBatchResult
	err     error
}

func shortCommit(hash string) string {
	if len(hash) > 7 {
		return hash[:7]
	}
	return hash
}
func (m *Model) upstreamUpdate() tea.Cmd {
	skill := m.selectedSkill()
	if skill != nil {
		if provenance := m.lockedProvenance(*skill); provenance != nil {
			return m.lockedUpstreamUpdate(*skill, provenance)
		}
	}
	if skill == nil || !skill.InStore {
		m.setStatus("Import a skill first; only Git-installed skills have a remote source", nil)
		return nil
	}
	key, name, identity, storage := storeKey(skill), skill.Name, skill.Identity(), m.store
	return m.queryStore(func(ctx context.Context) func(*Model) {
		status, err := storage.UpstreamStatusContext(ctx, key)
		return func(m *Model) {
			if current := m.selectedSkill(); current == nil || current.Identity() != identity || m.dialog != nil {
				return
			}
			if err != nil {
				m.setStatus("Inspect source failed", err)
				return
			}
			if !status.HasSource {
				m.dialog = &dialog{title: "Update from source · " + name, detail: "No Git source configured.\nThis skill was imported or created locally, so there is no remote repository to update from.\nPress u to save local versions instead."}
				return
			}
			if status.Pinned {
				m.dialog = &dialog{title: "Update from source · " + name, detail: fmt.Sprintf("Pinned to %s (%s)\n%s\nPinned installs are not updated automatically.", status.Source.Ref, shortCommit(status.Source.Commit), status.Source.URL)}
				return
			}
			if status.Dirty {
				m.dialog = &dialog{title: "Unsaved local changes · " + name, detail: "Local edits must be saved first.\nSave local version now? (y/n)", confirm: true, submit: func(string) tea.Cmd { return m.snapshotDialog() }}
				return
			}
			m.busy = "Updating " + name + " from source"
			m.previewCmd = func() tea.Msg {
				result, err := storage.UpdateFromUpstreamResult(key)
				return upstreamResult{name: name, key: key, result: result, err: err}
			}
		}
	})
}

// updatableLockSource reports whether a lockfile entry records a source that
// can be checked and fetched again.
func updatableLockSource(p *store.SkillProvenance) bool {
	if p == nil {
		return false
	}
	switch p.SourceType {
	case store.SourceGitHub, store.SourceGitLab, store.SourceGit:
		return true
	case store.SourceWellKnown:
		base := p.SourceBaseURL
		if p.LockScope == agents.Project {
			base = p.SourceURL
		}
		return base != "" && p.WellKnownDigest != ""
	default:
		return false
	}
}

// lockedUpstreamUpdate updates in place a skill a skills lockfile manages.
func (m *Model) lockedUpstreamUpdate(skill agents.Skill, provenance *store.SkillProvenance) tea.Cmd {
	if !updatableLockSource(provenance) {
		m.dialog = &dialog{title: "Update from source · " + skill.Name, detail: "No updatable source configured.\nThe skills lockfile does not record an updatable Git or well-known source for this skill."}
		return nil
	}
	scope, key := provenance.LockScope, m.lockKeys[skill.Identity()]
	if provenance.LockState == skillslock.StateModified {
		m.modifiedLockDialog(skill, scope, key)
		return nil
	}
	return m.runLockedUpdate(skill, scope, key, false)
}

func (m *Model) runLockedUpdate(skill agents.Skill, scope, key string, force bool) tea.Cmd {
	home, project := m.home, m.project
	message := upstreamResult{name: skill.Name, identity: skill.Identity(), lockScope: scope, lockKey: key}
	managedBy := store.ManagedBySkillsProject
	if scope == agents.Global {
		managedBy = store.ManagedBySkillsGlobal
	}
	message.key = updateKey(managedBy, key)
	m.busy = "Updating " + skill.Name + " from source"
	return func() tea.Msg {
		message.result, message.err = store.UpdateLockedSkill(home, project, scope, key, force)
		return message
	}
}

// modifiedLockDialog asks what to do with local edits of a locked skill. The
// first option keeps them.
func (m *Model) modifiedLockDialog(skill agents.Skill, scope, key string) {
	unchanged := func() bool {
		current := m.selectedSkill()
		if current == nil || current.Identity() != skill.Identity() {
			m.setStatus("The selection changed; nothing was done", nil)
			return false
		}
		return true
	}
	lockfile := "skills-lock.json"
	if scope == agents.Global {
		lockfile = ".skill-lock.json"
	}
	m.dialog = &dialog{
		title:  "Local changes · " + skill.Name,
		detail: "The installed files differ from what " + lockfile + " records.\nUpdating from source in place would discard these edits.",
		options: []dialogOption{
			{"Adopt into lazyskill store (keep local edits)", func() tea.Cmd {
				if !unchanged() {
					return nil
				}
				return m.importSkill()
			}},
			{"Overwrite from source (discard local changes)", func() tea.Cmd {
				if !unchanged() {
					return nil
				}
				return m.runLockedUpdate(skill, scope, key, true)
			}},
			{"Cancel", func() tea.Cmd { return nil }},
		},
	}
}

func (m *Model) editSkill() tea.Cmd {
	skill := m.selectedSkill()
	if skill == nil {
		m.setStatus("No skill selected", nil)
		return nil
	}
	path := skill.StorePath
	if !skill.InStore && len(skill.Installations) > 0 {
		path = skill.Installations[0].Path
	}
	cmd, err := EditorCommand(path)
	if err != nil {
		m.setStatus("Editor failed", err)
		return nil
	}
	return tea.ExecProcess(cmd, func(err error) tea.Msg { return editorResult{err} })
}

func EditorCommand(path string) (*exec.Cmd, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		path = filepath.Join(path, "SKILL.md")
	}
	command := os.Getenv("VISUAL")
	if command == "" {
		command = os.Getenv("EDITOR")
	}
	fields := strings.Fields(command)
	if len(fields) == 0 {
		fields = []string{"vi"}
	}
	return exec.Command(fields[0], append(fields[1:], path)...), nil
}

func (m *Model) perform(action string, job func() error) tea.Cmd {
	m.busy = action
	return func() tea.Msg { return operationResult{text: action, err: job()} }
}

func (m *Model) performKeyChange(action, selectPath string, job func(bool) error) tea.Cmd {
	m.selectNext = selectPath
	m.busy = action
	return func() tea.Msg {
		result := operationResult{text: action, err: job(false)}
		if errors.Is(result.err, store.ErrIncompleteRegistry) {
			result.retryIncomplete = func() tea.Cmd {
				m.selectNext = selectPath
				return m.perform(action, func() error { return job(true) })
			}
		}
		return result
	}
}

func (m *Model) actionsDialog() {
	labels := []string{"Skills", "Agents", "Versions", "Preview"}
	skill := m.selectedSkill()
	detail := "No skill selected"
	if skill != nil {
		_, linked := skillBadges(*skill)
		detail = fmt.Sprintf("%s · stored: %t · dirty: %t · linked agents: %d", skill.Name, skill.InStore, m.dirty[skill.StorePath], linked)
	}
	detail += fmt.Sprintf("\nScope: %s · detected agents: %d", m.scope, m.detectedCount())
	options := []dialogOption{}
	add := func(label, key string) {
		options = append(options, dialogOption{label, func() tea.Cmd {
			msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
			if key == " " {
				msg = tea.KeyMsg{Type: tea.KeySpace}
			}
			if key == "enter" {
				msg = tea.KeyMsg{Type: tea.KeyEnter}
			}
			_, cmd := m.Update(msg)
			return cmd
		}})
	}
	if skill != nil {
		if provenance := m.lockedProvenance(*skill); provenance != nil {
			add("Adopt into lazyskill store (i)", "i")
			if updatableLockSource(provenance) {
				add("Update in-place from source (U)", "U")
			}
			add("Adopt & share with agents (S)", "S")
		} else if !skill.InStore {
			add("Import into central store (i)", "i")
			add("Import & share with agents (S)", "S")
		} else {
			if m.focus == agentsPane && m.selectedAgent() != nil {
				add("Toggle share for "+m.selectedAgent().Agent.Name+" (Space)", " ")
			}
			add("Share / unshare with agents (S)", "S")
			if m.dirty[skill.StorePath] {
				add("Save local version (u)", "u")
			}
			if m.upstream != nil && m.upstream.HasSource && !m.upstream.Pinned {
				add("Update from source (U)", "U")
			}
			if m.focus == versionsPane && m.selectedVersion() != nil {
				add("Restore selected version (Enter)", "enter")
			}
		}
		add("Edit skill in editor (e)", "e")
		if skill.InStore {
			add("Rename skill (R)", "R")
			add("Duplicate skill (y)", "y")
			add("Delete skill (x)", "x")
		}
	}
	add("Check all Git sources for updates (C)", "C")
	add("Create new skill (n)", "n")
	add("Install Hub: search skills.sh or add a source (I)", "I")
	other := agents.Global
	if m.scope == agents.Global {
		other = agents.Project
	}
	add("Switch sharing scope to "+other+" (g)", "g")
	add("Toggle undetected agents (a)", "a")
	add("Doctor & diagnostics (D)", "D")
	m.dialog = &dialog{title: "Actions · " + labels[m.focus], detail: detail, options: options}
}
