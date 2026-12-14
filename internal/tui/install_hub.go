package tui

// The Install Hub finds skills on skills.sh or in any source, and installs them
// into the lazyskill Git store or the lockfiles of the skills CLI. Network, Git,
// and install calls run in tea.Cmd messages; only their results touch the model.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
	"github.com/fxckcode/lazyskill/internal/store"
)

// hubResult delivers the outcome of the hub call numbered id.
type hubResult struct {
	id    int
	apply func(*Model) tea.Cmd
}

// installPlan is what the hub is about to install.
type installPlan struct {
	source, ref string
	// skills names the skills to pass to the installer. It is empty for a source
	// offering one skill, which installs the way the CLI installs it.
	skills []string
	names  []string
	local  bool
}

// installDialog opens the Install Hub.
func (m *Model) installDialog() {
	m.dialog = &dialog{
		title:  "Install Hub",
		detail: "Find skills and install them into the lazyskill Git store or a skills CLI lockfile.",
		options: []dialogOption{
			{"Search skills.sh", func() tea.Cmd { m.hubSearch(""); return nil }},
			{"Install from URL, owner/repo, or path", func() tea.Cmd { m.hubSource(""); return nil }},
		},
	}
}

// hubWait runs a hub call behind a dialog that Esc cancels. A call that only
// reads is abandoned at once; an install reports what it did when it stops.
func (m *Model) hubWait(title, detail string, mutates bool, back func(), run func(context.Context) func(*Model) tea.Cmd) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	m.hubCancel = cancel
	m.hubID++
	id := m.hubID
	waiting := &dialog{title: title, detail: detail, hint: "Esc cancel"}
	waiting.wait = func() {
		cancel()
		if mutates {
			waiting.detail = "Cancel requested. Waiting for the installer to stop…"
			return
		}
		m.hubID++
		m.dialog = nil
		m.setStatus("Canceled", nil)
		if back != nil {
			back()
		}
	}
	m.dialog = waiting
	return func() tea.Msg {
		defer cancel()
		return hubResult{id, run(ctx)}
	}
}

// hubError shows why a hub step failed, with a way back to the previous one.
func (m *Model) hubError(title string, err error, back func()) {
	m.setStatus(title, err)
	m.dialog = &dialog{title: title, detail: err.Error(), back: back, options: []dialogOption{
		{"Back", func() tea.Cmd { back(); return nil }},
		{"Close", func() tea.Cmd { return nil }},
	}}
}

func (m *Model) hubSearch(input string) {
	m.dialog = &dialog{
		title:  "Search skills.sh",
		detail: "Type a query. Add owner:NAME to search one GitHub owner.",
		text:   input,
		back:   m.installDialog,
		submit: m.runSearch,
	}
}

func (m *Model) runSearch(input string) tea.Cmd {
	back := func() { m.hubSearch(input) }
	var terms []string
	owner := ""
	for _, field := range strings.Fields(input) {
		name, value, found := strings.Cut(field, ":")
		switch {
		case !found || !strings.EqualFold(name, "owner"):
			terms = append(terms, field)
		case value == "":
			m.hubError("Search failed", errors.New("owner: needs a GitHub owner, such as owner:acme"), back)
			return nil
		default:
			owner = value
		}
	}
	query := strings.Join(terms, " ")
	return m.hubWait("Searching skills.sh…", "Query: "+query, false, back, func(ctx context.Context) func(*Model) tea.Cmd {
		result, err := store.SearchSkills(ctx, query, owner)
		return func(m *Model) tea.Cmd {
			if err != nil {
				m.hubError("Search failed", err, back)
				return nil
			}
			m.showSearch(input, result, 0)
			return nil
		}
	})
}

func (m *Model) showSearch(input string, result store.SearchResult, selected int) {
	back := func() { m.hubSearch(input) }
	query := result.Query
	if result.Owner != "" {
		query += " (owner " + result.Owner + ")"
	}
	if len(result.Skills) == 0 {
		m.dialog = &dialog{title: "No skills found", detail: fmt.Sprintf("No skills found for %q.", query), back: back,
			options: []dialogOption{{"Edit search", func() tea.Cmd { back(); return nil }}}}
		return
	}
	d := &dialog{
		title:    fmt.Sprintf("skills.sh results (%d)", len(result.Skills)),
		detail:   "Query: " + query + "\nSelect a skill to see what its source offers.",
		selected: selected,
		back:     back,
	}
	for i, hit := range result.Skills {
		d.options = append(d.options, dialogOption{inline(hit.Name) + " · " + inline(hit.Source), func() tea.Cmd {
			return m.discover(hit.Source, "", hit.Name, true, func() { m.showSearch(input, result, i) })
		}})
		noun := "installs"
		if hit.Installs == 1 {
			noun = "install"
		}
		d.notes = append(d.notes, fmt.Sprintf(" · %d %s", hit.Installs, noun))
	}
	m.dialog = d
}

func (m *Model) hubSource(input string) {
	m.dialog = &dialog{
		title:  "Install from source",
		detail: "owner/repo[@skill], a GitHub, GitLab, Git, or well-known URL, or a local directory. Add a ref after a space.",
		text:   input,
		back:   m.installDialog,
		submit: func(input string) tea.Cmd {
			back := func() { m.hubSource(input) }
			source, ref, err := splitSource(input)
			if err != nil {
				m.hubError("Install failed", err, back)
				return nil
			}
			return m.discover(source, ref, "", false, back)
		},
	}
}

// splitSource reads "SOURCE [REF]". A directory is taken whole, because its path
// may contain spaces.
func splitSource(input string) (source, ref string, err error) {
	input = strings.TrimSpace(input)
	if info, err := os.Stat(input); err == nil && info.IsDir() {
		return input, "", nil
	}
	switch fields := strings.Fields(input); len(fields) {
	case 1:
		return fields[0], "", nil
	case 2:
		return fields[0], fields[1], nil
	default:
		return "", "", errors.New("expected SOURCE [REF]")
	}
}

// discover lists the skills of a source. A source named by a search server must
// not reach into local directories.
func (m *Model) discover(source, ref, preferred string, remote bool, back func()) tea.Cmd {
	return m.hubWait("Reading source…", inline(source), false, back, func(ctx context.Context) func(*Model) tea.Cmd {
		var listing store.SourceListing
		var err error
		if remote {
			var parsed store.ParsedSource
			if parsed, err = store.ParseSource(source); err == nil && parsed.Type == store.SourceLocal {
				err = fmt.Errorf("search result %q names a local directory; not installed", source)
			}
		}
		if err == nil {
			listing, err = store.DiscoverSourceSkills(ctx, source, store.DiscoverOptions{Ref: ref})
		}
		if err == nil && len(listing.Skills) == 0 {
			err = errors.New("the source offers no skills")
		}
		return func(m *Model) tea.Cmd {
			if err != nil {
				m.hubError("Read source failed", err, back)
				return nil
			}
			plan := installPlan{source: source, ref: ref, local: listing.Type == store.SourceLocal}
			if len(listing.Skills) == 1 {
				plan.names = []string{listing.Skills[0].Name}
				m.showTargets(plan, back)
				return nil
			}
			marks := make([]bool, len(listing.Skills))
			cursor := 0
			for i, skill := range listing.Skills {
				if preferred != "" && skillslock.SanitizeName(skill.Name) == skillslock.SanitizeName(preferred) {
					marks[i], cursor = true, i
					break
				}
			}
			m.showPicker(plan, listing, marks, cursor, back)
			return nil
		}
	})
}

func (m *Model) showPicker(plan installPlan, listing store.SourceListing, marks []bool, cursor int, back func()) {
	from := inline(listing.Source)
	if listing.Ref != "" {
		from += " (" + inline(listing.Ref) + ")"
	}
	d := &dialog{
		title:    "Select skills",
		detail:   fmt.Sprintf("%d skills in %s\nEnter installs the checked skills, or the highlighted one.", len(listing.Skills), from),
		marks:    marks,
		selected: cursor,
		back:     back,
		hint:     "j/k move · Space toggle · a all · Enter next · Esc back",
	}
	for _, skill := range listing.Skills {
		label := inline(skill.Name)
		if skill.Description != "" {
			label += " — " + inline(skill.Description)
		}
		note := ""
		if skill.Version != "" {
			note = " [v" + strings.TrimPrefix(inline(skill.Version), "v") + "]"
		}
		d.options = append(d.options, dialogOption{label: label})
		d.notes = append(d.notes, note)
	}
	d.choose = func(chosen []int) tea.Cmd {
		next := plan
		next.skills, next.names = nil, nil
		for _, i := range chosen {
			next.skills = append(next.skills, listing.Skills[i].Name)
		}
		next.names = next.skills
		highlighted := d.selected
		m.showTargets(next, func() { m.showPicker(plan, listing, marks, highlighted, back) })
		return nil
	}
	m.dialog = d
}

func (m *Model) showTargets(plan installPlan, back func()) {
	again := func() { m.showTargets(plan, back) }
	detail := "Skills: " + inline(strings.Join(plan.names, ", ")) + "\nSource: " + inline(plan.source)
	if plan.ref != "" {
		detail += " (" + inline(plan.ref) + ")"
	}
	detail += "\n\nStore: versioned with Git; share it to agents with S.\n" +
		"Lockfile: .agents/skills plus .skill-lock.json (global) or skills-lock.json (project), as the skills CLI installs."
	if plan.local {
		detail += "\nA local repository installs its last commit into the store; a lockfile copies the files as they are."
	}
	options := []dialogOption{{"lazyskill Git store", func() tea.Cmd { return m.installStore(plan, "", again) }}}
	if len(plan.names) == 1 {
		options = append(options, dialogOption{"lazyskill Git store with a custom key", func() tea.Cmd {
			m.hubStoreKey(plan, again)
			return nil
		}})
	}
	for _, scope := range []string{agents.Global, agents.Project} {
		options = append(options, dialogOption{"skills lockfile · " + scope, func() tea.Cmd {
			m.showInstallAgents(plan, scope, again)
			return nil
		}})
	}
	m.dialog = &dialog{title: "Install destination", detail: detail, options: options, back: back}
}

func (m *Model) hubStoreKey(plan installPlan, back func()) {
	m.dialog = &dialog{
		title:  "Store key",
		detail: "Enter the store key for " + inline(plan.names[0]) + ".",
		text:   skillslock.SanitizeName(plan.names[0]),
		back:   back,
		submit: func(key string) tea.Cmd { return m.installStore(plan, strings.TrimSpace(key), back) },
	}
}

func (m *Model) showInstallAgents(plan installPlan, scope string, back func()) {
	again := func() { m.showInstallAgents(plan, scope, back) }
	run := func(ids []string, undetected bool) tea.Cmd {
		return m.installSkillsLock(plan, store.SkillsInstallOptions{
			Home: m.home, Project: m.project, Scope: scope, Ref: plan.ref, Skills: plan.skills,
			Agents: ids, IncludeUndetected: undetected, Detected: m.detected,
		}, again)
	}
	options := []dialogOption{
		{fmt.Sprintf("Detected agents (%d)", m.detectedCount()), func() tea.Cmd { return run(nil, false) }},
		{fmt.Sprintf("All supported agents (%d)", len(agents.Supported)), func() tea.Cmd { return run([]string{"all"}, true) }},
	}
	for _, agent := range agents.Supported {
		badge := " (off)"
		for _, detected := range m.detected {
			if detected.ID != agent.ID {
				continue
			}
			if detected.Status == agents.StatusInstalled {
				badge = " (CLI)"
			} else if detected.Status == agents.StatusConfigFound {
				badge = " (cfg)"
			}
		}
		options = append(options, dialogOption{"Only " + agent.Name + badge, func() tea.Cmd { return run([]string{agent.ID}, false) }})
	}
	m.dialog = &dialog{
		title:   "Target agents · skills:" + scope,
		detail:  "Files go to .agents/skills; each chosen agent gets a link to them.",
		options: options,
		back:    back,
	}
}

func (m *Model) installStore(plan installPlan, key string, back func()) tea.Cmd {
	storage := m.store
	options := store.InstallOptions{Ref: plan.ref, Name: key, Skills: plan.skills}
	m.busy = "Installing into the lazyskill store"
	return m.hubWait("Installing…", inline(strings.Join(plan.names, ", ")), true, back, func(ctx context.Context) func(*Model) tea.Cmd {
		installed, err := storage.InstallSkillsFromSource(ctx, plan.source, options)
		canceled := ctx.Err() != nil
		return func(m *Model) tea.Cmd {
			m.busy, m.dialog = "", nil
			if len(installed) == 0 {
				switch {
				case canceled:
					m.setStatus("Install canceled", nil)
					back()
				case err != nil:
					m.hubError("Install failed", err, back)
				}
				return nil
			}
			keys := make([]string, len(installed))
			for i, result := range installed {
				keys[i] = result.Key
			}
			m.query = ""
			m.selectNext = filepath.Join(storage.Path, keys[0])
			m.setStatus("Installed "+strings.Join(keys, ", ")+" into the lazyskill store", err)
			if err != nil {
				m.dialog = &dialog{title: "Install results", detail: "Installed: " + strings.Join(keys, ", ") + "\n\n" + err.Error()}
			}
			return m.refresh()
		}
	})
}

func (m *Model) installSkillsLock(plan installPlan, options store.SkillsInstallOptions, back func()) tea.Cmd {
	m.busy = "Installing into the " + options.Scope + " skills lockfile"
	return m.hubWait("Installing…", inline(strings.Join(plan.names, ", ")), true, back, func(ctx context.Context) func(*Model) tea.Cmd {
		results, err := store.InstallToSkillsLock(ctx, plan.source, options)
		canceled := ctx.Err() != nil
		return func(m *Model) tea.Cmd {
			m.busy, m.dialog = "", nil
			if len(results) == 0 {
				switch {
				case errors.Is(err, store.ErrSkillExists):
					m.replaceDialog(plan, options, err, back)
				case canceled:
					m.setStatus("Install canceled", nil)
					back()
				case err != nil:
					m.hubError("Install failed", err, back)
				}
				return nil
			}
			m.showInstalled(results, err)
			return m.refresh()
		}
	})
}

// replaceDialog asks before an existing skill is overwritten. The first option
// keeps it.
func (m *Model) replaceDialog(plan installPlan, options store.SkillsInstallOptions, cause error, back func()) {
	m.setStatus("Install not applied", cause)
	m.dialog = &dialog{
		title: "Skill already exists",
		detail: cause.Error() + "\n\nNothing was written. Replacing overwrites the existing skill " +
			"and any agent entry that holds other content.",
		back: back,
		options: []dialogOption{
			{"Cancel (keep the existing skill)", func() tea.Cmd { return nil }},
			{"Force / Replace the existing skill", func() tea.Cmd {
				forced := options
				forced.Force = true
				return m.installSkillsLock(plan, forced, back)
			}},
		},
	}
}

// showInstalled reports a lockfile installation and selects its first skill
// after the next scan.
func (m *Model) showInstalled(results []store.SkillsInstallResult, err error) {
	var names, lines []string
	review := err != nil
	for _, result := range results {
		names = append(names, inline(result.Name))
		lines = append(lines, inline(result.Name)+" → "+result.Path)
		for _, link := range result.Agents {
			line := "  " + link.Agent + ": " + link.Status
			switch {
			case link.Error != "":
				line = "  " + link.Agent + ": error — " + inline(link.Error)
				review = true
			case link.Status == "kept":
				line += " (existing entry left as it is)"
				review = true
			case link.Status == "copied":
				line += " (links are unavailable; install again to refresh this copy)"
				review = true
			}
			lines = append(lines, line)
		}
	}
	m.query = ""
	m.selectPath = results[0].Path
	m.setStatus(fmt.Sprintf("Installed %s [skills:%s]", strings.Join(names, ", "), results[0].Scope), err)
	if review {
		m.dialog = &dialog{title: "Install results", detail: strings.Join(lines, "\n")}
	}
}

// installedAt returns the scanned skill installed in the directory path.
func installedAt(skills []agents.Skill, path string) *agents.Skill {
	for i := range skills {
		if slices.ContainsFunc(skills[i].Installations, func(installation agents.Installation) bool {
			return filepath.Clean(installation.Path) == filepath.Clean(path)
		}) {
			return &skills[i]
		}
	}
	return nil
}
