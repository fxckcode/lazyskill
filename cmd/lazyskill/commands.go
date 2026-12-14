package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/store"
	"github.com/fxckcode/lazyskill/internal/tui"
)

type commandOptions struct {
	json, keepCopy, fix, upstream, force, includeUndetected, check, all, messageSet bool
	scopeSet, ownerSet                                                              bool
	name, ref, description, message, agent, scope, target, owner                    string
	skills                                                                          []string
}

var commandUsage = map[string]string{
	"agents": "", "list": "", "show": "<key|path>", "edit": "<key|path>", "version": "",
	"import": "<path> [--name KEY] [--keep-copy]", "search": searchUsage, "find": searchUsage,
	"install": "<url|owner/repo[@skill]|path> [--skill NAME]... [--ref REF] [--target store|skills] [--name KEY] | --target skills [--scope global|project] [--agent ID|all] [--include-undetected] [--force]",
	"create":  "<key> [--description TEXT]", "rename": "<old-key> <new-key> [--force]", "delete": "<key> [--force]", "duplicate": "<key> <new-key>",
	"share": "<key> --agent ID|all [--scope global|project] [--include-undetected]", "unshare": "<key> --agent ID|all [--scope global|project] [--include-undetected]",
	"update": "[<key> | --all] [--message TEXT | --upstream [--force] | --check] [--target store|skills] [--scope global|project]", "history": "<key>", "diff": "<key> [<from> [<to>]]",
	"checkout": "<key> <commit>", "restore": "<key> <commit>", "doctor": "[--fix]",
}

const searchUsage = "<query> [--owner OWNER]"

func (o commandOptions) run(command string, args []string, home, project string, storage *store.Store, out, stderr io.Writer) error {
	arity := map[string][2]int{
		"agents": {0, 0}, "list": {0, 0}, "show": {1, 1}, "import": {1, 1}, "install": {1, 1}, "search": {1, 100}, "find": {1, 100}, "create": {1, 1},
		"edit": {1, 1}, "rename": {2, 2}, "delete": {1, 1}, "duplicate": {2, 2}, "share": {1, 1}, "unshare": {1, 1},
		"update": {0, 1}, "history": {1, 1}, "diff": {1, 3}, "checkout": {2, 2}, "restore": {2, 2}, "doctor": {0, 0},
	}
	limit, known := arity[command]
	if !known {
		return usageError{fmt.Errorf("unknown command %q (try --help)", command)}
	}
	if len(args) < limit[0] || len(args) > limit[1] {
		return usageError{fmt.Errorf("wrong number of arguments for %s (try --help)", command)}
	}
	switch o.target {
	case "", store.TargetStore, store.TargetSkills:
	default:
		return usageError{fmt.Errorf("invalid target %q; choose store or skills", o.target)}
	}
	skillsInstall := command == "install" && o.target == store.TargetSkills
	if o.force && command != "rename" && command != "delete" && (command != "update" || !o.upstream) && !skillsInstall {
		return usageError{errors.New("--force is only supported by rename, delete, update --upstream, and install --target skills")}
	}
	if o.includeUndetected && command != "share" && command != "unshare" && !skillsInstall {
		return usageError{errors.New("--include-undetected is only supported by share, unshare, and install --target skills")}
	}
	if (o.ownerSet || o.owner != "") && command != "search" && command != "find" {
		return usageError{errors.New("--owner is only supported by search and find")}
	}
	if command == "install" {
		switch {
		case skillsInstall && o.name != "":
			return usageError{errors.New("--name is only supported by install --target store")}
		case skillsInstall && o.scope != agents.Global && o.scope != agents.Project:
			return usageError{fmt.Errorf("invalid scope %q; choose global or project", o.scope)}
		case skillsInstall && o.agent != "" && o.agent != "all":
			if _, ok := agents.AgentByID(o.agent); !ok {
				return usageError{fmt.Errorf("unknown agent %q", o.agent)}
			}
		case !skillsInstall && (o.scopeSet || o.agent != ""):
			return usageError{errors.New("--scope and --agent need install --target skills; use share for stored skills")}
		}
	}
	if command == "update" && (o.target != "" || o.scopeSet) {
		switch {
		case o.target != "" && (o.all || (!o.upstream && !o.check)):
			return usageError{errors.New("--target needs update <key> with --upstream or --check")}
		case o.scopeSet && (o.all || (!o.upstream && !o.check)):
			return usageError{errors.New("--scope needs update <key> with --upstream or --check")}
		case o.scopeSet && o.scope != agents.Global && o.scope != agents.Project:
			return usageError{fmt.Errorf("invalid scope %q; choose global or project", o.scope)}
		case o.scopeSet && o.target == store.TargetStore:
			return usageError{errors.New("--scope selects a skills lockfile and cannot be used with --target store")}
		}
	}
	if o.target != "" && command != "install" && command != "update" {
		return usageError{errors.New("--target is only supported by install and update")}
	}
	if len(o.skills) != 0 && command != "install" {
		return usageError{errors.New("--skill is only supported by install")}
	}
	if (o.check || o.all) && command != "update" {
		return usageError{errors.New("--check and --all are only supported by update")}
	}
	if command == "update" && ((o.all && len(args) != 0) || (!o.all && len(args) != 1) || (o.all && !o.upstream && !o.check) || ((o.upstream || o.check) && (o.message != "" || o.messageSet)) || (o.check && o.upstream)) {
		return usageError{errors.New("invalid update arguments or flag combination")}
	}
	encode := json.NewEncoder(out)
	writeText := func(key, text string) error {
		if o.json {
			return encode.Encode(map[string]string{key: text})
		}
		_, err := fmt.Fprintln(out, text)
		return err
	}
	var name string
	if len(args) > 0 {
		name = args[0]
	}
	var err error
	switch command {
	case "search", "find":
		return o.search(strings.Join(args, " "), out)
	case "agents":
		detected := agents.Detect(home, project)
		if o.json {
			return encode.Encode(detected)
		}
		tab := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tab, "ID\tName\tStatus\tEvidence\tGlobal Path\tProject Path")
		for _, d := range detected {
			evidence := "-"
			if d.BinaryPath != "" {
				evidence = "binary: " + d.BinaryPath
			}
			if d.ConfigPath != "" {
				if evidence != "-" {
					evidence += ", "
				} else {
					evidence = ""
				}
				evidence += "config: " + d.ConfigPath
			}
			fmt.Fprintf(tab, "%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, d.Name, d.Status, evidence, d.GlobalDir, d.ProjectDir)
		}
		return tab.Flush()
	case "list":
		for _, issue := range storage.MetadataIssues() {
			if _, err := fmt.Fprintf(stderr, "%s: %s (%s)\n", issue.Kind, issue.Path, issue.Detail); err != nil {
				return err
			}
		}
		skills, err := agents.Scan(home, project, storage.Path)
		if err != nil {
			return err
		}
		locks := store.LoadLockSnapshot(home, project)
		if err := printLockWarnings(stderr, locks); err != nil {
			return err
		}
		provenance := make([]*store.SkillProvenance, len(skills))
		for i, skill := range skills {
			provenance[i] = locks.ProvenanceFor(home, project, skill)
		}
		if o.json {
			reports := make([]skillReport, len(skills))
			for i, skill := range skills {
				reports[i] = skillReport{skill, provenance[i]}
			}
			return encode.Encode(reports)
		}
		return printSkills(out, skills, provenance)
	case "show", "edit":
		var skill agents.Skill
		if filepath.IsAbs(name) || filepath.Base(name) != name {
			skill, err = agents.ReadSkillPath(name)
		} else {
			var skills []agents.Skill
			skills, err = agents.Scan(home, project, storage.Path)
			if err == nil {
				skill, err = findSkill(skills, name)
			}
		}
		if err != nil {
			return err
		}
		if command == "show" {
			if o.json {
				locks := store.LoadLockSnapshot(home, project)
				if err := printLockWarnings(stderr, locks); err != nil {
					return err
				}
				return encode.Encode(skillReport{skill, locks.ProvenanceFor(home, project, skill)})
			}
			return writeText("content", skill.Content)
		}
		path := skill.Identity()
		editor, err := tui.EditorCommand(path)
		if err != nil {
			return err
		}
		editor.Stdin, editor.Stdout, editor.Stderr = os.Stdin, stderr, stderr
		if err := editor.Run(); err != nil {
			return err
		}
	case "import":
		name = o.name
		if name == "" {
			info, err := os.Stat(args[0])
			if err != nil {
				return err
			}
			name = filepath.Base(args[0])
			if !info.IsDir() {
				name = strings.TrimSuffix(name, filepath.Ext(name))
			}
		}
		boundary := []string(nil)
		if !o.keepCopy {
			switch {
			case under(project, args[0]):
				boundary = []string{project}
			case under(home, args[0]):
				boundary = []string{home}
			default:
				return errors.New("source is outside the project and home; use --keep-copy to import without changing it")
			}
		}
		err = storage.ImportSkillWithProvenance(name, args[0], !o.keepCopy, home, project, boundary...)
	case "install":
		if strings.TrimSpace(args[0]) == "" {
			return usageError{errors.New("missing skill source")}
		}
		if skillsInstall {
			return o.installSkills(args[0], home, project, out)
		}
		installed, installErr := storage.InstallSkillsFromSource(context.Background(), args[0], store.InstallOptions{Ref: o.ref, Name: o.name, Skills: o.skills})
		keys := make([]string, len(installed))
		for i, result := range installed {
			keys[i] = result.Key
		}
		name, err = strings.Join(keys, ", "), installErr
	case "create":
		path, err := storage.CreateSkill(name, o.description)
		if err != nil {
			return err
		}
		return writeText("path", path)
	case "rename":
		err = storage.RenameSkillWithOptions(name, args[1], home, project, o.force)
	case "duplicate":
		path, err := storage.DuplicateSkill(name, args[1])
		if err != nil {
			return err
		}
		return writeText("path", path)
	case "delete":
		err = storage.DeleteSkillWithOptions(name, home, project, o.force)
	case "share", "unshare":
		if o.agent == "" {
			return usageError{errors.New("specify --agent ID or --agent all")}
		}
		if o.scope != agents.Global && o.scope != agents.Project {
			return usageError{fmt.Errorf("invalid scope %q; choose global or project", o.scope)}
		}
		validAgent := o.agent == "all"
		for _, agent := range agents.Supported {
			validAgent = validAgent || agent.ID == o.agent
		}
		if !validAgent {
			return usageError{fmt.Errorf("unknown agent %q", o.agent)}
		}
		results, linkErr := storage.SetAgentLinksWithOptions(name, o.agent, o.scope, home, project, command == "unshare", store.LinkOptions{IncludeUndetected: o.includeUndetected})
		if o.json && o.agent == "all" && results != nil {
			return errors.Join(linkErr, encode.Encode(results))
		}
		if o.agent == "all" {
			if len(results) == 0 && linkErr == nil && command == "unshare" {
				_, e := fmt.Fprintf(out, "unshare %s: no managed links in %s\n", name, o.scope)
				return e
			}
			for _, result := range results {
				if result.Error != "" {
					_, err = fmt.Fprintf(out, "%s: error (%s) (%s)\n", result.Agent, result.Error, result.Path)
				} else {
					_, err = fmt.Fprintf(out, "%s: %s (%s)\n", result.Agent, result.Status, result.Path)
				}
				if err != nil {
					return errors.Join(linkErr, err)
				}
			}
			return linkErr
		}
		err = linkErr
	case "update":
		switch {
		case o.check && o.all:
			results, checkErr := storage.CheckAllUpstreamsWithLocksContext(context.Background(), home, project)
			if o.json {
				return errors.Join(checkErr, encode.Encode(results))
			}
			if len(results) == 0 {
				_, err = fmt.Fprintln(out, "No stored skills to check.")
			}
			for _, result := range results {
				err = errors.Join(err, printCheck(out, result))
			}
			return errors.Join(checkErr, err)
		case o.check:
			result, checkErr := checkUpdate(storage, home, project, name, o.selector())
			if errors.Is(checkErr, store.ErrAmbiguousTarget) {
				return usageError{checkErr}
			}
			if o.json {
				return errors.Join(checkErr, encode.Encode(result))
			}
			return errors.Join(checkErr, printCheck(out, result))
		case o.all:
			targets, targetErr := storage.AllUpdateTargets(home, project)
			results, updateErr := storage.UpdateSelectedSources(home, project, targets, o.force)
			updateErr = errors.Join(targetErr, updateErr)
			if o.json {
				return errors.Join(updateErr, encode.Encode(results))
			}
			if len(results) == 0 {
				_, err = fmt.Fprintln(out, "No stored skills to update.")
			}
			for _, result := range results {
				_, writeErr := fmt.Fprintf(out, "%s: %s%s\n", singleLine(result.Key), result.Outcome, lockTag(result.LockScope))
				err = errors.Join(err, writeErr)
			}
			return errors.Join(updateErr, err)
		case o.upstream:
			result, updateErr := updateFromSource(storage, home, project, name, o.force, o.selector())
			if errors.Is(updateErr, store.ErrAmbiguousTarget) {
				return usageError{updateErr}
			}
			if updateErr != nil {
				return updateErr
			}
			if o.json {
				return encode.Encode(result)
			}
			switch result.Outcome {
			case store.UpstreamUpdated:
				// An installation may not record the commit it came from.
				change := shortHash(result.Commit)
				if result.PreviousCommit != "" {
					change = shortHash(result.PreviousCommit) + " -> " + change
				}
				_, err = fmt.Fprintf(out, "Updated %s from source%s\n", name, commitNote(change))
			case store.UpstreamUpToDate:
				_, err = fmt.Fprintf(out, "%s is already up to date%s\n", name, commitNote(shortHash(result.Commit)))
			case store.UpstreamPinned:
				_, err = fmt.Fprintf(out, "%s is pinned to %s (%s); not updated\n", name, result.Ref, shortHash(result.Commit))
			}
			return err
		default:
			err = storage.UpdateSkill(name, o.message)
		}
	case "history":
		history, err := storage.History(name)
		if err != nil {
			return err
		}
		if o.json {
			return encode.Encode(history)
		}
		tab := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		for _, version := range history {
			subject, _, _ := strings.Cut(version.Message, "\n")
			fmt.Fprintf(tab, "%s\t%s\t%s\n", version.ShortHash, version.Date.Format("2006-01-02"), subject)
		}
		return tab.Flush()
	case "diff":
		var diff string
		switch len(args) {
		case 1:
			diff, err = storage.WorkingDiff(name)
		case 2:
			diff, err = storage.Diff(name, args[1])
		case 3:
			diff, err = storage.DiffRange(name, args[1], args[2])
		}
		if err != nil {
			return err
		}
		return writeText("diff", diff)
	case "restore", "checkout":
		err = storage.CheckoutVersion(name, args[1])
	case "doctor":
		check := storage.Doctor
		empty := "No issues found"
		if o.fix {
			check, empty = storage.Repair, "No managed broken links to repair"
		}
		issues, err := check(home, project)
		if err != nil {
			return err
		}
		if o.json {
			return encode.Encode(issues)
		}
		if !o.fix {
			if report, err := storage.InspectRegistry(); err == nil && report.Incomplete {
				if _, err := fmt.Fprintln(out, "Registry verification guide (incomplete registry):"); err != nil {
					return err
				}
				for _, entry := range report.Entries {
					if _, err := fmt.Fprintf(out, "[%s] %s (%s)\n", entry.Status, entry.Path, entry.Key); err != nil {
						return err
					}
				}
				for _, step := range report.Guidance {
					if _, err := fmt.Fprintln(out, step); err != nil {
						return err
					}
				}
			}
		}
		if len(issues) == 0 {
			return writeText("message", empty)
		}
		for _, issue := range issues {
			if _, err := fmt.Fprintf(out, "%s: %s (%s)\n", issue.Kind, issue.Path, issue.Detail); err != nil {
				return err
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	return writeText("result", command+" "+name+": ok")
}

// commitNote is empty for sources without commits, such as well-known indexes.
func commitNote(change string) string {
	if change == "" {
		return ""
	}
	return " (" + change + ")"
}

func (o commandOptions) selector() store.UpdateSelector {
	selector := store.UpdateSelector{Owner: o.target}
	if o.scopeSet {
		selector.Scope = o.scope
	}
	return selector
}

// search only reads: it creates neither the store nor any lockfile.
func (o commandOptions) search(query string, out io.Writer) error {
	if o.ownerSet && strings.TrimSpace(o.owner) == "" {
		return usageError{errors.New("--owner needs a GitHub owner")}
	}
	result, err := store.SearchSkills(context.Background(), query, o.owner)
	if errors.Is(err, store.ErrInvalidSearch) {
		return usageError{err}
	}
	if err != nil {
		return err
	}
	if o.json {
		return json.NewEncoder(out).Encode(result)
	}
	if len(result.Skills) == 0 {
		_, err = fmt.Fprintf(out, "No skills found for %q\n", result.Query)
		return err
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "Name\tSource\tInstalls")
	for _, skill := range result.Skills {
		fmt.Fprintf(table, "%s\t%s\t%d\n", singleLine(skill.Name), singleLine(skill.Source), skill.Installs)
	}
	if err := table.Flush(); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "\nInstall with: lazyskill install <source> --skill <name>")
	return err
}

// installSkills installs for the skills CLI, without touching the store.
func (o commandOptions) installSkills(source, home, project string, out io.Writer) error {
	opts := store.SkillsInstallOptions{
		Home: home, Project: project, Scope: o.scope, Ref: o.ref, Skills: o.skills,
		IncludeUndetected: o.includeUndetected, Force: o.force,
	}
	if o.agent != "" {
		opts.Agents = []string{o.agent}
	}
	results, installErr := store.InstallToSkillsLock(context.Background(), source, opts)
	if len(results) == 0 {
		return installErr
	}
	if o.json {
		return errors.Join(installErr, json.NewEncoder(out).Encode(results))
	}
	var err error
	for _, result := range results {
		_, writeErr := fmt.Fprintf(out, "Installed %s [skills:%s] (%s)\n", singleLine(result.Name), result.Scope, result.Path)
		err = errors.Join(err, writeErr)
		for _, link := range result.Agents {
			line := fmt.Sprintf("  %s: %s (%s)", link.Agent, link.Status, link.Path)
			switch {
			case link.Error != "":
				line = fmt.Sprintf("  %s: error (%s) (%s)", link.Agent, singleLine(link.Error), link.Path)
			case link.Status == "kept":
				line += "; use --force to replace it"
			case link.Status == "copied":
				line += "; links are unavailable, install again to refresh this copy"
			}
			_, writeErr := fmt.Fprintln(out, line)
			err = errors.Join(err, writeErr)
		}
	}
	return errors.Join(installErr, err)
}

// checkUpdate checks a stored skill, or the lockfile skill of that name when the
// store does not own it.
func checkUpdate(storage *store.Store, home, project, name string, selector store.UpdateSelector) (store.UpstreamCheckResult, error) {
	target, err := storage.ResolveUpdateTarget(home, project, name, selector)
	if err != nil && !errors.Is(err, store.ErrInvalidSkillName) {
		return store.UpstreamCheckResult{Key: name, State: store.CheckError, Error: err.Error()}, err
	}
	if target.LockScope != "" {
		return store.CheckLockedSkill(context.Background(), home, project, target.LockScope, target.Key)
	}
	return storage.CheckUpstream(target.Key)
}

// updateFromSource updates a stored skill, or the lockfile skill of that name
// when the store does not own it.
func updateFromSource(storage *store.Store, home, project, name string, force bool, selector store.UpdateSelector) (store.UpstreamUpdateResult, error) {
	target, err := storage.ResolveUpdateTarget(home, project, name, selector)
	if err != nil {
		return store.UpstreamUpdateResult{}, err
	}
	if target.LockScope == "" {
		return storage.UpdateFromUpstreamResult(target.Key)
	}
	result, err := store.UpdateLockedSkill(home, project, target.LockScope, target.Key, force)
	if errors.Is(err, store.ErrSkillDirty) {
		err = fmt.Errorf("%w; use --force to overwrite it, or import it to keep the edits", err)
	}
	return result, err
}

func lockTag(scope string) string {
	if scope == "" {
		return ""
	}
	return " [skills:" + scope + "]"
}

func printCheck(out io.Writer, result store.UpstreamCheckResult) error {
	line := fmt.Sprintf("%s: %s%s", singleLine(result.Key), result.State, lockTag(result.LockScope))
	if result.Dirty {
		line += " [dirty]"
	}
	if result.CompareURL != "" {
		line += "\n  Compare: " + result.CompareURL
	}
	_, err := fmt.Fprintln(out, line)
	return err
}

// skillReport is the JSON form of a skill in list and show.
type skillReport struct {
	agents.Skill
	Provenance *store.SkillProvenance `json:",omitempty"`
}

func printLockWarnings(stderr io.Writer, locks store.LockSnapshot) error {
	for _, lockErr := range []error{locks.GlobalErr, locks.LocalErr} {
		if lockErr != nil {
			if _, err := fmt.Fprintf(stderr, "lockfile: %v\n", lockErr); err != nil {
				return err
			}
		}
	}
	return nil
}

func under(root, path string) bool {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, abs)
	return err == nil && filepath.IsLocal(rel)
}

func findSkill(skills []agents.Skill, query string) (agents.Skill, error) {
	var matches []agents.Skill
	for _, skill := range skills {
		if skill.InStore && filepath.Base(skill.StorePath) == query || skill.Identity() == query {
			return skill, nil
		}
		for _, inst := range skill.Installations {
			if inst.Path == query {
				return skill, nil
			}
		}
		if skill.Name == query {
			matches = append(matches, skill)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) == 0 {
		return agents.Skill{}, fmt.Errorf("skill %q not found", query)
	}
	return agents.Skill{}, fmt.Errorf("skill %q is ambiguous; use its store key or full installation path", query)
}

func shortHash(hash string) string {
	if len(hash) > 7 {
		return hash[:7]
	}
	return hash
}
