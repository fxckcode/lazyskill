package tui

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
	"github.com/fxckcode/lazyskill/internal/store"
)

var (
	accent    = lipgloss.AdaptiveColor{Light: "#005E52", Dark: "#72DFC7"}
	muted     = lipgloss.AdaptiveColor{Light: "#59646E", Dark: "#A7B0BA"}
	warning   = lipgloss.AdaptiveColor{Light: "#A52A29", Dark: "#FF8B87"}
	emphasis  = lipgloss.NewStyle().Bold(true)
	selection = emphasis.Foreground(accent)
	faint     = lipgloss.NewStyle().Foreground(muted)
)

var helpText = strings.Join([]string{
	"m                     Open contextual actions menu",
	"1 / 2 / 3 / 4         Focus Skills, Agents, Versions, Preview",
	"Tab / Shift+Tab       Cycle focus forward / back",
	"Click                 Focus pane, select row, or select Preview tab",
	"j / k, ↑ / ↓          Select next / previous row",
	"/                     Filter skills by name or description",
	"Enter / Esc           Leave filter; Esc again clears it",
	"g                     Switch between global and project",
	"a                     Toggle all supported agents",
	"Space / s             Toggle agent sharing or open guided sharing",
	"S                     Open guided share or unshare menu",
	"i                     Import (adopt) and link the selected skill",
	"I                     Install Hub: skills.sh search, URL, or path (also in m)",
	"  Space / a           Toggle one / all skills in the Hub list",
	"  Destination         lazyskill store or skills lockfile",
	"  Esc                 Back one step; cancel a search or install",
	"U                     Update from source (store or lockfile)",
	"  Local edits         Adopt into the store, or Overwrite",
	"C                     Check store and lockfile sources",
	"n / R / x             Create / rename / delete a stored skill",
	"y / z                 Duplicate / restore a deleted skill",
	"e                     Edit the skill in your editor",
	"D                     Doctor and repair broken store links",
	"u                     Save local version (Git snapshot)",
	"Enter / c             Restore the selected version",
	"v                     Pin or clear a comparison version",
	"[ / ]                 Switch Content, Diff, and Info tabs",
	"J / K                 Scroll preview or diff",
	"PgUp / PgDn           Scroll by page",
	"r / Esc               Rescan skills / cancel scan",
	"!                     Show full error details",
	"?                     Toggle help (Esc closes it)",
	"q / Ctrl+C            Quit",
	"",
	"Badges: G global · P project · S store · L linked · * dirty",
	"Kg / Kp skills lockfile (global / project) · ↑ update available",
}, "\n")

type layout struct {
	left, right, body int
	skills, agents    int
}

func (m *Model) layout() layout {
	left, body := m.width*38/100, m.height-2
	return layout{
		left: left, right: m.width - left, body: body,
		skills: max(4, body*33/100), agents: max(4, body*39/100),
	}
}

func (m *Model) View() string {
	if m.width < 44 || m.height < 14 {
		return clip("Resize to at least 44×14 · q quit", m.width)
	}
	if m.help {
		width := min(m.width-4, 70)
		lines := wrap(helpText, width-4)
		start := min(m.helpOffset, m.helpLimit())
		content := box("lazyskill · Keybindings", lines[start:], width, m.helpRows()+3, true)
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, content)
	}
	if m.dialog != nil {
		d := m.dialog
		width := min(m.width-4, 76)
		maxRows := max(1, m.height-5)
		var lines []string
		if len(d.options) > 0 {
			detailLines := wrap(d.detail, width-4)
			optLines := make([]string, 0, len(d.options)+3)
			optLines = append(optLines, "")
			optionStart, optionEnd := 0, len(d.options)
			if len(d.options)+4 > maxRows {
				optionStart, optionEnd = window(d.selected, len(d.options), max(1, maxRows-4))
			}
			for i := optionStart; i < optionEnd; i++ {
				prefix := fmt.Sprintf("%d. ", i+1)
				if d.marks != nil {
					prefix = "[ ] "
					if d.marks[i] {
						prefix = "[x] "
					}
				}
				note := ""
				if i < len(d.notes) {
					note = d.notes[i]
				}
				label := prefix + clip(d.options[i].label, width-6-ansi.StringWidth(prefix+note)) + note
				row := "  " + label
				if i == d.selected {
					row = selection.Render("› " + label)
				}
				optLines = append(optLines, clip(row, width-4))
			}
			hint := "j/k move · J/K scroll · Enter select · 1-9 pick · Esc cancel"
			if d.back != nil {
				hint = "j/k move · J/K scroll · Enter select · 1-9 pick · Esc back"
			}
			if d.hint != "" {
				hint = d.hint
			}
			optLines = append(optLines, "", clip(hint, width-4))
			if len(detailLines)+len(optLines) > maxRows {
				detailRows := max(1, maxRows-len(optLines))
				start := max(0, min(d.offset, max(0, len(detailLines)-detailRows)))
				lines = append(append([]string{}, detailLines[start:min(len(detailLines), start+detailRows)]...), optLines...)
			} else {
				lines = append(detailLines, optLines...)
			}
		} else {
			lines = wrap(d.detail, width-4)
			if d.submit != nil && !d.confirm {
				hint := "Enter confirm · Esc cancel · Ctrl+U clear"
				if d.back != nil {
					hint = "Enter confirm · Esc back · Ctrl+U clear"
				}
				lines = append(lines, clip("> "+inline(d.text)+"▏", width-4), "", hint)
			}
			if d.submit == nil {
				hint := "j/k or Page Up/Down · Esc close"
				if d.hint != "" {
					hint = d.hint
				}
				lines = append(lines, "", hint)
			}
			start := min(d.offset, max(0, len(lines)-min(len(lines), maxRows)))
			lines = lines[start:]
		}
		rows := min(len(lines), maxRows)
		overlay := box(inline(d.title), lines, width, rows+3, true)
		return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center, overlay)
	}

	l := m.layout()
	skillTitle := "[1] Skills"
	if m.filter || m.query != "" {
		skillTitle += " /" + inline(m.query)
		if m.filter {
			skillTitle += "▏"
		}
	}
	skills := box(skillTitle, m.skillRows(l.left-4, l.skills-3), l.left, l.skills, m.focus == skillsPane)
	agentTitle := "[2] Agents (" + m.scope + ")"
	var extra string
	if m.showAllAgents {
		extra = " · all"
	} else if detected := m.detectedCount(); detected == 0 {
		extra = fmt.Sprintf(" · 0/%d (all)", len(agents.Supported))
	} else {
		extra = fmt.Sprintf(" · %d/%d · a:all", detected, len(agents.Supported))
	}
	if ansi.StringWidth(agentTitle+extra) <= l.left-4 {
		agentTitle += extra
	}
	if ansi.StringWidth(agentTitle) > l.left-4 {
		agentTitle = "[2] Agents " + strings.ToUpper(m.scope[:1])
	}
	sharing := box(agentTitle, m.agentRows(l.left-4, l.agents-3), l.left, l.agents, m.focus == agentsPane)
	versionHeight := l.body - l.skills - l.agents
	versions := box("[3] Versions", m.versionRows(l.left-4, versionHeight-3), l.left, versionHeight, m.focus == versionsPane)
	left := lipgloss.JoinVertical(lipgloss.Left, skills, sharing, versions)

	title, _ := previewHeader(l.right-4, m.tabs)
	lines := m.previewLines()
	offset := min(m.previewOffset, max(0, len(lines)-m.previewRows()))
	right := box(title, lines[offset:], l.right, l.body, m.focus == previewPane)
	hints := "lazyskill · m actions · ? help · I install · s/S share · u save · U update · C check · q quit"
	status := m.status
	if status == "" {
		status = "Ready · " + m.project
	}
	if m.loading && m.busy == "" {
		status = "Scanning skills… · Esc cancel"
	}
	if (m.reading || m.checking) && m.busy == "" && !m.failed {
		status = "Reading store… · Esc cancel"
	}
	if m.busy != "" && m.status != operationInProgress {
		status = m.busy + "…"
	}
	statusStyle := faint
	if m.failed {
		statusStyle = emphasis.Foreground(warning)
	}
	footer := faint.Render(clip(hints, m.width)) + "\n" + statusStyle.Render(clip(inline(status), m.width))
	return lipgloss.JoinHorizontal(lipgloss.Top, left, right) + "\n" + footer
}

func previewHeader(inner, active int) (string, [3][2]int) {
	prefix := "[4] Preview · "
	labels := [3]string{"1 Content", "2 Diff", "3 Info"}
	if inner < 39 {
		prefix = "Preview · "
		labels = [3]string{"1", "2", "3"}
	}
	if inner < 17 {
		prefix = ""
	}
	var b strings.Builder
	b.WriteString(prefix)
	pos := ansi.StringWidth(prefix)
	var spans [3][2]int
	for i, label := range labels {
		if i > 0 {
			b.WriteByte(' ')
			pos++
		}
		part := label
		if i == active {
			part = "[" + label + "]"
		}
		w := ansi.StringWidth(part)
		spans[i] = [2]int{pos, pos + w}
		b.WriteString(part)
		pos += w
	}
	return b.String(), spans
}

func box(title string, lines []string, width, height int, active bool) string {
	border, color := lipgloss.RoundedBorder(), muted
	heading := emphasis
	if active {
		border, color, heading = lipgloss.DoubleBorder(), accent, selection
	}
	inner := width - 4
	body := []string{heading.Render(clip(title, inner))}
	body = append(body, lines[:min(len(lines), max(0, height-3))]...)
	return lipgloss.NewStyle().
		Border(border).BorderForeground(color).Padding(0, 1).
		Width(width - 2).Height(height - 2).Render(strings.Join(body, "\n"))
}

func (m *Model) skillRows(width, height int) []string {
	if len(m.matches) == 0 {
		hint := "No skills found"
		if m.loading && len(m.skills) == 0 {
			hint = "Loading skills…"
		} else if m.query != "" {
			hint = "No matching skills"
		}
		rows := []string{faint.Render(clip(hint, width))}
		if !m.loading && m.query != "" && height > 1 {
			rows = append(rows, faint.Render(clip("Esc to clear filter", width)))
		} else if !m.loading && m.query == "" && len(m.skills) == 0 {
			for _, line := range []string{"n  Create a skill", "I  Install Hub", "m  Actions menu"} {
				if len(rows) < height {
					rows = append(rows, faint.Render(clip(line, width)))
				}
			}
		}
		return rows
	}
	rows := make([]string, 0, height)
	cursor := m.cursor[skillsPane]
	start, end := window(cursor, len(m.matches), height)
	for i := start; i < end; i++ {
		skill := m.skills[m.matches[i]]
		badges, linked := skillBadges(skill)
		// Kg and Kp mark a skill the global or project skills lockfile manages.
		if provenance := m.lockedProvenance(skill); provenance != nil {
			badges += "K" + provenance.LockScope[:1]
		}
		dirty := ""
		if m.dirty[skill.StorePath] {
			dirty = "*"
		}
		update := ""
		if m.updates[m.updateKeyFor(skill)].State == store.CheckUpdateAvailable {
			update = "↑"
		}
		rows = append(rows, listRow(skill.Name, fmt.Sprintf(" [%s%s%s] %dL", badges, dirty, update, linked), width, i == cursor))
	}
	return rows
}

func skillBadges(skill agents.Skill) (string, int) {
	global, project := false, false
	linked := make(map[string]bool)
	for _, installation := range skill.Installations {
		global = global || installation.Scope == agents.Global
		project = project || installation.Scope == agents.Project
		if installation.PointsToStore {
			linked[installation.AgentID] = true
		}
	}
	badges := ""
	if global {
		badges += "G"
	}
	if project {
		badges += "P"
	}
	if skill.InStore {
		badges += "S"
	}
	return badges, len(linked)
}

func (m *Model) agentRows(width, height int) []string {
	rows := make([]string, 0, height)
	cursor, skill := m.cursor[agentsPane], m.selectedSkill()
	visible := m.visibleAgents()
	start, end := window(cursor, len(visible), height)
	for i := start; i < end; i++ {
		agent := visible[i]
		status := " [--]"
		if installation := installationFor(skill, agent.Agent.ID, m.scope); installation != nil {
			status = " [local]"
			if installation.PointsToStore {
				status = " [linked]"
			}
			if installation.Broken {
				status = " [broken]"
			}
		}
		badge := " (off)"
		if agent.Status == agents.StatusInstalled {
			badge = " (CLI)"
		} else if agent.Status == agents.StatusConfigFound {
			badge = " (cfg)"
		}
		row := listRow(agent.Agent.Name, badge+status, width, i == cursor)
		if agent.Status == agents.StatusNotInstalled && i != cursor {
			row = faint.Render(row)
		}
		rows = append(rows, row)
	}
	return rows
}

func (m *Model) versionRows(width, height int) []string {
	if len(m.versions) == 0 {
		return []string{faint.Render(clip("No saved versions", width))}
	}
	rows := make([]string, 0, height)
	cursor := m.cursor[versionsPane]
	start, end := window(cursor, len(m.versions), height)
	for i := start; i < end; i++ {
		version := m.versions[i]
		subject, _, _ := strings.Cut(version.Message, "\n")
		label := version.ShortHash + " " + version.Date.Format("2006-01-02") + " " + subject
		rows = append(rows, listRow(label, "", width, i == cursor))
	}
	return rows
}

func window(cursor, count, height int) (int, int) {
	start := max(0, min(cursor-height/2, count-height))
	return start, min(start+height, count)
}

func listRow(label, suffix string, width int, selected bool) string {
	prefix := "  "
	if selected {
		prefix = "› "
	}
	suffix = clip(suffix, max(0, width-4))
	row := prefix + clip(inline(label), width-2-ansi.StringWidth(suffix)) + suffix
	if selected {
		return selection.Render(row)
	}
	return row
}

func (m *Model) previewLines() []string {
	skill := m.selectedSkill()
	if skill == nil {
		names := []string{}
		for _, d := range m.detected {
			if d.Detected() {
				names = append(names, d.Agent.Name)
			}
		}
		detected := strings.Join(names, ", ")
		if detected == "" {
			detected = "none (press a in Agents to view all)"
		}
		emptyLines := []string{
			"No skill selected",
			"Get started:",
			"  n  Create a new skill in the central store",
			"  I  Install Hub: search skills.sh, or add a URL or path",
			"  m  Open contextual actions menu",
			"  r  Rescan agent skill directories",
			"Detected CLI agents: " + detected,
		}
		if w := m.layout().right - 4; w > 0 {
			return wrap(strings.Join(emptyLines, "\n"), w)
		}
		return emptyLines
	}
	if m.tabs == 1 {
		if m.diff == "" {
			return []string{"No version diff to display"}
		}
		return wrap(m.diff, m.layout().right-4)
	}
	if m.tabs == 0 {
		if len(skill.Installations) != 0 && skill.Installations[0].Broken {
			return wrap(skill.Installations[0].BrokenReason, m.layout().right-4)
		}
		return wrap(skill.Content, m.layout().right-4)
	}
	lines := []string{inline(skill.Name)}
	if skill.Description != "" {
		lines = append(lines, "", skill.Description)
	}
	if skill.InStore {
		lines = append(lines, "", "Store: "+skill.StorePath)
		if _, linked := skillBadges(*skill); linked > 0 {
			lines = append(lines, fmt.Sprintf("Shared impact: edits apply to %d linked agent(s)", linked))
		}
		lines = append(lines, updateLines("  ", m.updates[storeKey(skill)])...)
		if m.dirty[skill.StorePath] {
			lines = append(lines, "Local version: unsaved changes (*) — press u to save local version")
		} else {
			lines = append(lines, "Local version: clean (no unsaved changes)")
		}
		if m.upstream != nil {
			source := m.upstream.Source
			ref := source.Ref
			if ref == "" {
				ref = "HEAD"
			}
			switch {
			case !m.upstream.HasSource:
				lines = append(lines, "Source: local only (no Git upstream)")
			case m.upstream.Pinned:
				pinLabel := ref + " · " + shortCommit(source.Commit)
				if strings.HasPrefix(source.Commit, ref) {
					pinLabel = shortCommit(source.Commit)
				}
				lines = append(lines,
					fmt.Sprintf("Source: Git (%s · pinned)", pinLabel),
					"  "+source.URL,
					"  Pinned install (will not auto-update)",
				)
			case source.SourceType == store.SourceWellKnown:
				label := "Source: well-known"
				if source.WellKnownDigest != "" {
					label = fmt.Sprintf("Source: well-known (%s)", shortDigest(source.WellKnownDigest))
				}
				lines = append(lines,
					label,
					"  "+source.URL,
					"  Press U to update from source",
				)
			default:
				lines = append(lines,
					fmt.Sprintf("Source: Git (%s · %s)", ref, shortCommit(source.Commit)),
					"  "+source.URL,
					"  Press U to update from source",
				)
			}
		}
	} else {
		lines = append(lines, "", "Store: not imported (i to import)")
		if provenance := m.lockedProvenance(*skill); provenance != nil {
			lines = append(lines, updateLines("", m.updates[m.updateKeyFor(*skill)])...)
			if updatableLockSource(provenance) {
				lines = append(lines, "Press U to update from source")
			}
		}
	}
	lines = append(lines, m.provenanceLines(*skill)...)
	if len(skill.Installations) == 0 {
		lines = append(lines, "Installations: none")
	} else {
		lines = append(lines, "Installations:")
		for _, installation := range skill.Installations {
			agentName := installation.AgentID
			for _, agent := range agents.Supported {
				if agent.ID == installation.AgentID {
					agentName = agent.Name
					break
				}
			}
			entry := fmt.Sprintf("  %s (%s)", agentName, installation.Scope)
			switch {
			case installation.Broken:
				entry += " [broken]"
			case installation.PointsToStore:
				entry += " [linked to store]"
			case installation.IsSymlink:
				entry += " [symlink]"
			default:
				entry += " [local]"
			}
			lines = append(lines, entry)
			lines = append(lines, "    "+installation.Path)
			if installation.IsSymlink {
				lines = append(lines, "    → "+installation.SymlinkTarget)
			}
		}
	}
	return wrap(strings.Join(lines, "\n"), m.layout().right-4)
}

// updateLines renders what the last source check found about a skill. The
// commit a skills CLI installation came from may be unknown.
func updateLines(indent string, update store.UpstreamCheckResult) []string {
	if update.State != store.CheckUpdateAvailable {
		return nil
	}
	line := indent + "Update available"
	if update.CurrentCommit != "" && update.RemoteCommit != "" {
		line += fmt.Sprintf(" (%s → %s)", shortCommit(update.CurrentCommit), shortCommit(update.RemoteCommit))
	}
	lines := []string{line}
	if update.CompareURL != "" {
		lines = append(lines, "Compare: "+inline(update.CompareURL))
	}
	return lines
}

func shortDigest(digest string) string {
	if hexPart, ok := strings.CutPrefix(digest, "sha256:"); ok && len(hexPart) > 12 {
		return "sha256:" + hexPart[:12]
	}
	return digest
}

// provenanceLines renders what the last scan found about the skill. Lockfile
// values are kept on one line each so that they cannot fake other fields.
func (m *Model) provenanceLines(skill agents.Skill) []string {
	provenance := m.provenance[skill.Identity()]
	if provenance == nil {
		return nil
	}
	var lines []string
	add := func(label, value string) {
		if value != "" {
			lines = append(lines, label+": "+inline(value))
		}
	}
	add("Version", provenance.Version)
	switch provenance.ManagedBy {
	case store.ManagedByLazyskill:
		add("Managed by", "lazyskill store")
	case store.ManagedBySkillsProject:
		add("Managed by", "skills CLI (project)")
	case store.ManagedBySkillsGlobal:
		add("Managed by", "skills CLI (global)")
	default:
		add("Managed by", "local (unmanaged)")
	}
	if provenance.LockScope != "" {
		source := provenance.Source
		if source != "" && provenance.SourceType != "" {
			source += " (" + provenance.SourceType + ")"
		}
		add("Source", source)
		add("Ref", provenance.Ref)
		add("Commit", shortCommit(provenance.Commit))
		add("Skill path", provenance.SkillPath)
		if provenance.LockState == skillslock.StateModified {
			add("Lock state", "modified (differs from skills-lock.json)")
		} else {
			add("Lock state", string(provenance.LockState))
		}
		if provenance.SourceURL != provenance.Source {
			add("Source URL", provenance.SourceURL)
		}
	}
	add("Lock warning", provenance.LockWarning)
	return lines
}

func (m *Model) scrollPreview(delta int) {
	m.previewOffset = max(0, min(m.previewOffset+delta, m.previewLimit()))
}

func (m *Model) previewRows() int { return max(1, m.layout().body-3) }

func (m *Model) previewLimit() int {
	return max(0, len(m.previewLines())-m.previewRows())
}

func (m *Model) helpRows() int { return max(1, min(17, m.height-5)) }

func (m *Model) helpLimit() int {
	return max(0, len(wrap(helpText, min(m.width-4, 70)-4))-m.helpRows())
}

func (m *Model) dialogDetailLimit(d *dialog) int {
	if d == nil || len(d.options) == 0 {
		return 0
	}
	width := min(m.width-4, 76)
	detailLines := wrap(d.detail, width-4)
	maxRows := max(1, m.height-5)
	optCount := len(d.options)
	if optCount+4 > maxRows {
		optCount = max(1, maxRows-4)
	}
	optLines := optCount + 3
	detailRows := max(1, maxRows-optLines)
	return max(0, len(detailLines)-detailRows)
}

func wrap(text string, width int) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.Split(ansi.Hardwrap(plain(text), max(1, width), true), "\n")
}

func clip(text string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(text, width, "…")
}

func inline(text string) string {
	return strings.ReplaceAll(plain(text), "\n", " ")
}

func plain(text string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ReplaceAll(ansi.Strip(text), "\t", "    "))
}
