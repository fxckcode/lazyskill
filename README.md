# lazyskill

A lazygit-style terminal UI for managing AI agent skills. See where a skill is
installed, adopt it into a central Git store, and share it between agents
without maintaining separate copies.

- Discover global and project-level skills from `SKILL.md` directories and standalone Markdown files.
- Import a skill and replace its original installation with a symlink. Share or unshare it from other agents without overwriting local copies.
- Commit snapshots, inspect Git diffs, and restore an older version. Restoring adds a commit and updates every installation linked to that skill.

## Install

Requires Go 1.23 or later, Git, and a filesystem that supports symlinks.

```sh
go build ./cmd/lazyskill
./lazyskill
# Or install the binary into your Go bin directory:
go install ./cmd/lazyskill
```

## Usage

```sh
lazyskill                                 # Open the TUI in the current project
lazyskill --dir /path/to/project            # Scan a different project
lazyskill list --dir /path/to/project       # Print an inventory without opening the TUI
lazyskill --store /path/to/skills           # Override the central Git store
lazyskill version
```

The default store is `~/.local/share/lazyskill/store`. To start, select a skill
and press `i` to import it. Then open Agents, select an agent, pick global or
project scope with `g`, and press Space to share. Edit the stored skill or any
linked copy and press `u` to save a version. Restore is blocked while the skill
has unsaved changes.

## Supported agents

Global paths are relative to your home directory; project paths are relative
to the directory you launch from or set with `--dir`.

| Agent | Global path | Project path |
| --- | --- | --- |
| Claude Code | `.claude/skills` | `.claude/skills` |
| Codex | `.codex/skills` | `.codex/skills` |
| Cursor | `.cursor/skills` | `.cursor/skills` |
| Windsurf | `.codeium/windsurf/skills` | `.windsurf/skills` |
| OpenCode | `.config/opencode/skills` | `.opencode/skills` |
| Devin | `.devin/skills` | `.devin/skills` |
| .agents | `.agents/skills` | `.agents/skills` |
| Antigravity | `.gemini/antigravity/skills` | `.agent/skills` |
| Pi | `.pi/agent/skills` | `.pi/skills` |

## TUI keybindings

| Key | Action |
| --- | --- |
| `1` / `2` / `3`, Tab / Shift+Tab | Focus Skills, Agents, or Versions |
| `j` / `k`, ↑ / ↓ | Move within the focused pane |
| `/`, then Enter or Esc | Filter by skill name or description; Esc again clears the filter |
| `i` | Import the selected skill and link its source installation |
| `g` | Switch between global and project sharing scope |
| Space / `s` | Share or unshare the selected agent in the Agents pane |
| `u` | Save the selected stored skill as a new Git snapshot |
| Enter / `c` | Restore the selected version in the Versions pane |
| `J` / `K`, Page Up / Page Down | Scroll the preview or diff |
| `r` | Rescan the filesystem |
| `?` | Toggle help |
| `q` / Ctrl+C | Quit |

Skill badges: `G` global, `P` project, `S` in the store, and `L` number of
linked agents.
