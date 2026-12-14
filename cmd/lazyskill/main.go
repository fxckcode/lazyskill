package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/store"
	"github.com/fxckcode/lazyskill/internal/tui"
)

var version = "dev"

type usageError struct{ error }

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "lazyskill:", err)
		var usage usageError
		if errors.As(err, &usage) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("lazyskill", flag.ContinueOnError)
	flags.SetOutput(stderr)
	projectDir := flags.String("dir", ".", "project directory to scan")
	storeDir := flags.String("store", "", "Git store directory (default ~/.local/share/lazyskill/store)")
	opts := commandOptions{}
	flags.BoolVar(&opts.includeUndetected, "include-undetected", false, "include undetected supported agents when using --agent all")
	flags.BoolVar(&opts.json, "json", false, "emit structured JSON")
	flags.StringVar(&opts.name, "name", "", "store key for import/install")
	flags.StringVar(&opts.ref, "ref", "", "Git branch, tag or commit to install")
	flags.Func("skill", "skill to install from a source with several skills (repeat or separate with commas)", func(value string) error {
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name == "" {
				return errors.New("missing skill name")
			}
			opts.skills = append(opts.skills, name)
		}
		return nil
	})
	flags.StringVar(&opts.target, "target", "", "install: store (default) or skills; update --upstream and --check: which owner of a shared name")
	flags.StringVar(&opts.owner, "owner", "", "limit search to the skills of a GitHub owner")
	flags.StringVar(&opts.description, "description", "", "description for create")
	flags.StringVar(&opts.message, "message", "", "commit message when saving a local version")
	flags.StringVar(&opts.agent, "agent", "", "target agent ID or all")
	flags.StringVar(&opts.scope, "scope", agents.Global, "sharing or skills install scope (global or project)")
	flags.BoolVar(&opts.keepCopy, "keep-copy", false, "do not replace the imported source with a link")
	flags.BoolVar(&opts.fix, "fix", false, "remove broken links into the store")
	flags.BoolVar(&opts.force, "force", false, "rename or delete despite warnings about potentially dangling links; with update --upstream, overwrite locally modified lockfile skills; with install --target skills, replace existing skills")
	flags.BoolVar(&opts.upstream, "upstream", false, "update from the installed Git source instead of saving a local version")
	flags.BoolVar(&opts.check, "check", false, "check Git sources for available updates without modifying the store")
	flags.BoolVar(&opts.all, "all", false, "apply update or --check to all stored and lockfile skills")
	ordered := interspersed(flags, args)
	flags.Usage = func() {
		if end := len(ordered) - 1; end >= 0 {
			for i := end - 1; i >= 0; i-- {
				if ordered[i] == "--" {
					if usage, ok := commandUsage[ordered[i+1]]; ok {
						fmt.Fprintln(flags.Output(), "Usage: lazyskill [--dir DIR] [--store PATH] [--json]", ordered[i+1], usage)
						return
					}
					break
				}
			}
		}
		fmt.Fprintln(flags.Output(), "Usage: lazyskill [flags] [command [arguments]]")
		fmt.Fprintln(flags.Output(), "Commands: agents, list, show, search, find, import, install, create, edit, rename, delete, duplicate, share, unshare, update, history, diff, checkout, restore, doctor, version")
		flags.PrintDefaults()
	}
	if err := flags.Parse(ordered); err != nil {
		return flagResult(err)
	}
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "message":
			opts.messageSet = true
		case "scope":
			opts.scopeSet = true
		case "owner":
			opts.ownerSet = true
		}
	})
	command := ""
	var parameters []string
	if flags.NArg() > 0 {
		command = flags.Arg(0)
		parameters = flags.Args()[1:]
	}
	if opts.includeUndetected && command != "share" && command != "unshare" && command != "install" {
		return usageError{errors.New("--include-undetected is only supported by share, unshare, and install --target skills")}
	}
	if len(opts.skills) != 0 && command != "install" {
		return usageError{errors.New("--skill is only supported by install")}
	}
	if (opts.check || opts.all) && command != "update" {
		return usageError{errors.New("--check and --all are only supported by update")}
	}
	if command == "version" {
		if len(parameters) != 0 {
			return usageError{errors.New("version takes no arguments")}
		}
		if opts.json {
			return json.NewEncoder(stdout).Encode(map[string]string{"version": version})
		}
		_, err := fmt.Fprintln(stdout, "lazyskill", version)
		return err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	project, err := filepath.Abs(*projectDir)
	if err != nil {
		return err
	}
	info, err := os.Stat(project)
	if err != nil {
		return fmt.Errorf("project directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("project path is not a directory: %s", project)
	}
	if *storeDir == "" {
		*storeDir, err = store.DefaultPath()
		if err != nil {
			return err
		}
	}
	path, err := filepath.Abs(*storeDir)
	if err != nil {
		return err
	}
	storage := store.New(path)
	if command != "" {
		err := opts.run(command, parameters, home, project, storage, stdout, stderr)
		if errors.Is(err, store.ErrInvalidSkillName) {
			return usageError{err}
		}
		return err
	}
	model := tui.New(home, project, storage)
	_, err = tea.NewProgram(model, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithOutput(stdout)).Run()
	return err
}

func interspersed(flags *flag.FlagSet, args []string) []string {
	var switches, parameters []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			parameters = append(parameters, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			parameters = append(parameters, arg)
			continue
		}
		switches = append(switches, arg)
		name, _, assigned := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if found := flags.Lookup(name); found != nil && !assigned {
			if b, ok := found.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
				if i+1 == len(args) || args[i+1] == "--" {
					return switches
				}
				i++
				switches = append(switches, args[i])
			}
		}
	}
	return append(append(switches, "--"), parameters...)
}

func flagResult(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return usageError{err}
}

// printSkills writes the list table. provenance is parallel to skills.
func printSkills(out io.Writer, skills []agents.Skill, provenance []*store.SkillProvenance) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "Name\tStore\tScopes\tAgents")
	for i, skill := range skills {
		inStore := "no"
		if skill.InStore {
			inStore = "yes"
		}
		scopes, installed := make(map[string]bool), make(map[string]bool)
		for _, installation := range skill.Installations {
			scopes[installation.Scope] = true
			installed[installation.AgentID] = true
		}
		var scopeNames, agentNames []string
		for _, scope := range []string{agents.Global, agents.Project} {
			if scopes[scope] {
				scopeNames = append(scopeNames, scope)
			}
		}
		for _, agent := range agents.Supported {
			if installed[agent.ID] {
				agentNames = append(agentNames, agent.Name)
			}
		}
		row := []string{singleLine(skill.Name), inStore, joinOrDash(scopeNames), joinOrDash(agentNames)}
		// Optional notes follow the last column, so the table keeps its shape.
		var notes []string
		if version := provenance[i].Version; version != "" {
			notes = append(notes, "[v"+strings.TrimPrefix(singleLine(version), "v")+"]")
		}
		if scope := provenance[i].LockScope; scope != "" {
			notes = append(notes, "[skills:"+scope+"]")
		}
		if len(notes) != 0 {
			row = append(row, strings.Join(notes, " "))
		}
		fmt.Fprintln(table, strings.Join(row, "\t"))
	}
	return table.Flush()
}

// singleLine removes terminal sequences and control characters from file text.
func singleLine(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.Strip(text))
}

func joinOrDash(names []string) string {
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ", ")
}
