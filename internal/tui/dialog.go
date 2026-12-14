package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/fxckcode/lazyskill/internal/store"
)

type dialog struct {
	title, text, detail string
	offset              int
	confirm             bool
	submit              func(string) tea.Cmd
}

type editorResult struct{ err error }
type operationResult struct {
	text            string
	err             error
	retryIncomplete func() tea.Cmd
}

func (m *Model) handleDialog(key tea.KeyMsg) tea.Cmd {
	d := m.dialog
	switch key.Type {
	case tea.KeyEsc:
		m.dialog = nil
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
		m.setStatus("Import a skill with i before saving a version", nil)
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
			m.dialog = &dialog{title: "Snapshot commit message", text: "Update " + label, submit: func(message string) tea.Cmd {
				return m.perform("Snapshot "+key, func() error { return storage.UpdateSkill(key, message) })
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

func (m *Model) batchDialog() {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.setStatus("No stored skill selected", nil)
		return
	}
	key, scope := storeKey(skill), m.scope
	m.dialog = &dialog{title: "All agents · " + scope, detail: "Type share or unshare", submit: func(action string) tea.Cmd {
		if action != "share" && action != "unshare" {
			m.setStatus("Enter share or unshare", nil)
			return nil
		}
		return m.perform(action+" "+key, func() error {
			return m.store.SetAgentLinks(key, "all", scope, m.home, m.project, action == "unshare")
		})
	}}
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
	if len(issues) == 0 {
		m.dialog = &dialog{title: "Doctor", detail: "No issues found"}
		return
	}
	details := []string{"Repair store issues and remove broken managed links? (y/n)", ""}
	for _, issue := range issues {
		details = append(details, issue.Kind+" · "+issue.Path, issue.Detail)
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

func (m *Model) installDialog() {
	m.dialog = &dialog{title: "Install Git skill", detail: "Enter NAME URL [REF]", submit: func(input string) tea.Cmd {
		fields := strings.Fields(input)
		if len(fields) < 2 || len(fields) > 3 {
			m.setStatus("Expected NAME URL [REF]", nil)
			return nil
		}
		ref := ""
		if len(fields) == 3 {
			ref = fields[2]
		}
		return m.perform("Install "+fields[0], func() error { return m.store.InstallFromGit(fields[1], ref, fields[0]) })
	}}
}

func (m *Model) upstreamUpdate() tea.Cmd {
	skill := m.selectedSkill()
	if skill == nil || !skill.InStore {
		m.setStatus("No stored skill selected", nil)
		return nil
	}
	key := storeKey(skill)
	return m.perform("Upstream update "+key, func() error { return m.store.UpdateFromUpstream(key) })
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
