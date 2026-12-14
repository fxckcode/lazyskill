package main

import (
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

const version = "v0.1.0"

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "lazyskill:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("lazyskill", flag.ContinueOnError)
	flags.SetOutput(stderr)
	projectDir := flags.String("dir", ".", "project directory to scan")
	storeDir := flags.String("store", "", "Git store directory (default ~/.local/share/lazyskill/store)")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: lazyskill [flags] [list|version]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return flagResult(err)
	}
	command := ""
	if flags.NArg() > 0 {
		command = flags.Arg(0)
		if err := flags.Parse(flags.Args()[1:]); err != nil {
			return flagResult(err)
		}
		if flags.NArg() > 0 {
			return fmt.Errorf("unexpected argument %q", flags.Arg(0))
		}
	}
	switch command {
	case "version":
		_, err := fmt.Fprintln(stdout, "lazyskill", version)
		return err
	case "", "list":
	default:
		return fmt.Errorf("unknown command %q (try --help)", command)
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
	if command == "list" {
		skills, err := agents.Scan(home, project, path)
		if err != nil {
			return err
		}
		return printSkills(stdout, skills)
	}

	model := tui.New(home, project, store.New(path))
	_, err = tea.NewProgram(model, tea.WithAltScreen(), tea.WithOutput(stdout)).Run()
	return err
}

func flagResult(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func printSkills(out io.Writer, skills []agents.Skill) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "Name\tStore\tScopes\tAgents")
	for _, skill := range skills {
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
		name := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, ansi.Strip(skill.Name))
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", name, inStore, joinOrDash(scopeNames), joinOrDash(agentNames))
	}
	return table.Flush()
}

func joinOrDash(names []string) string {
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ", ")
}
