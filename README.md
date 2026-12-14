# lazyskill

A lazygit-style terminal UI for managing AI agent skills. See where a skill is
installed, adopt it into a central Git store, and share it between agents
without maintaining separate copies.

- Discover global and project-level skills from `SKILL.md` directories and standalone Markdown files.
- Import a skill and replace its original installation with a symlink. Share or unshare it from other agents without overwriting local copies.
- Commit snapshots, inspect Git diffs, and restore an older version. Restoring adds a commit and updates every installation linked to that skill.

## Install

Building from source requires Go 1.25 or later. Running requires Git and a
filesystem that supports symlinks. On Windows, enable Developer Mode if
sharing fails with a symlink privilege error. Tagged releases package macOS,
Linux, and Windows binaries for amd64 and arm64.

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

Use `--json` with any command for scriptable output. Exit status is `0` on
success, `1` for operation errors, and `2` for usage errors. Read-only commands
never initialize a Git store.

| Command | Action |
| --- | --- |
| `agents [--json]` | List supported agents and their detection status |
| `list`, `show <skill-or-path>` | List discovered skills or read the selected skill |
| `import <path> [--name <key>] [--keep-copy]` | Adopt a local Markdown file or skill directory; never overwrite an existing store key |
| `install <git-url> [--name <key>] [--ref <branch/tag/commit>]` | Install a Git repository with a root `SKILL.md`; a commit or tag pins the install |
| `create <key> [--description <text>]`, `edit <skill-or-path>` | Create a starter skill or open the file in `$VISUAL` / `$EDITOR` |
| `rename <key> <new-key> [--force]`, `delete <key> [--force]` | Move or remove a skill and update or remove its managed agent links. Both refuse an incomplete registry unless forced; rename also refuses stale registered links. |
| `duplicate <key> <new-key>` | Copy a stored skill under a new manifest name and save its initial snapshot |
| `share <key> --agent <id\|all> [--scope global\|project] [--include-undetected]` | Link a skill to one agent; `all` targets detected agents by default, or all supported agents with `--include-undetected` |
| `unshare <key> --agent <id\|all> [--scope global\|project] [--include-undetected]` | Remove managed links without removing local copies; `all` targets detected agents and existing managed links by default |
| `update <key> [--message <text>]` | Save a local version without fetching from a remote |
| `update <key> --upstream` | Update from the installed Git source; conflicts leave the stored skill unchanged |
| `update --check [<key> \| --all]` | Check Git sources for updates without changing the store |
| `update --upstream --all` | Update all eligible Git sources and report individual results |
| `history <key>`, `diff <key> [<from> [<to>]]` | Show versions, working changes, a commit patch, or a diff between two versions |
| `restore <key> <commit>` / `checkout <key> <commit>` | Restore a saved snapshot with a new commit; works after a delete |
| `doctor [--fix]` | Check store and installation health, Windows symlink privileges, and incomplete-registry verification guidance. With `--fix`, recover interrupted operations, repair a corrupt or missing registry using its last-known-good snapshot if available, and remove only owned broken links. |
| `version` | Print the build version |

The default store is `~/.local/share/lazyskill/store`. To start, select a skill
and press `i` to import it. Then open Agents, select an agent, pick global or
project scope with `g`, and press Space to share. Edit the stored skill or any
linked copy and press `u` to save a version. Restore is blocked while the skill
has unsaved changes.

When `doctor --fix` restores or rebuilds the registry, it marks it incomplete:
even a valid snapshot may be missing newer links.
Lazyskill cannot verify projects it does not know about. Before clearing
`"incomplete":true`, close Lazyskill, verify managed symlinks in **all**
projects and global agent directories, and rebuild both
`.lazyskill-links.json` and `.lazyskill-links.json.lkg` with the verified
absolute link paths as keys and their store keys as values. Use `--force`
only if you accept that unrecorded links may become dangling.

## Supported agents

Global paths are relative to your home directory; project paths are relative
to the directory you launch from or set with `--dir`.

| Agent | Global path | Project path |
| --- | --- | --- |
| Claude Code | `.claude/skills` | `.claude/skills` |
| Codex | `.agents/skills` | `.agents/skills` |
| Cursor | `.cursor/skills` | `.cursor/skills` |
| Windsurf | `.codeium/windsurf/skills` | `.windsurf/skills` |
| OpenCode | `.config/opencode/skills` | `.opencode/skills` |
| Devin | `.config/devin/skills` | `.devin/skills` |
| .agents | `.agents/skills` | `.agents/skills` |
| Antigravity | `.gemini/config/skills` | `.agents/skills` |
| Pi | `.pi/agent/skills` | `.pi/skills` |

## TUI keybindings

| Key | Action |
| --- | --- |
| `m` | Open contextual actions menu |
| `C` | Check all Git sources for updates on demand |
| Mouse click | Focus pane, select row, or select Preview tabs |
| `1` / `2` / `3` / `4`, Tab / Shift+Tab | Focus Skills, Agents, Versions, or Preview |
| `j` / `k`, ↑ / ↓ | Move within the focused pane |
| `[` / `]` | Switch between Content, Diff, and Info tabs |
| `/`, then Enter or Esc | Filter by skill name or description; Esc again clears the filter |
| `i` | Import the selected skill and link its source installation |
| `I` / `U` | Install from Git source / update from installed Git source |
| `n` / `e` / `R` / `x` | Create, edit, rename, or delete a skill |
| `y` / `z` | Duplicate the selected skill or restore a deleted skill |
| `g` | Switch between global and project sharing scope |
| `a` | Toggle visibility of undetected agents |
| Space / `s` | Toggle sharing or open guided sharing |
| `S` | Open guided share or unshare in the active scope |
| `u` | Save local version (Git snapshot) |
| Enter / `c` | Confirm restore of the selected version in the Versions pane |
| `v` | Pin or clear the first version for comparison |
| `J` / `K`, Page Up / Page Down, mouse wheel | Scroll the preview or diff |
| `r` / Esc | Rescan the filesystem immediately or cancel a scan; idle scans run every five seconds |
| `D` / `!` | Open doctor and repair / inspect full error details |
| `?` | Toggle help |
| `q` / Ctrl+C | Quit |

Skill badges: `G` global, `P` project, `S` in the store, `L` number of linked
agents, `*` unsaved changes, and `↑` an update available. Compatible agents that read the same
`.agents/skills` directory will see the same links.
