# lazyskill

A lazygit-style terminal UI for managing AI agent skills. See where a skill is
installed, adopt it into a central Git store, and share it between agents
without maintaining separate copies. It also reads and writes the lockfiles of
the [`skills` CLI](https://github.com/vercel-labs/skills), so skills installed
with `npx skills` stay visible and updatable.

- Discover global and project-level skills from `SKILL.md` directories and standalone Markdown files.
- Import a skill and replace its original installation with a symlink. Share or unshare it from other agents without overwriting local copies.
- Commit snapshots, inspect Git diffs, and restore an older version. Restoring adds a commit and updates every installation linked to that skill.
- Search [skills.sh](https://skills.sh), install from Git, well-known, or local sources, and check for updates.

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
| `search <query> [--owner <owner>]` / `find …` | Search skills.sh; prints name, source, and install count |
| `import <path> [--name <key>] [--keep-copy]` | Adopt a local Markdown file or skill directory; never overwrite an existing store key |
| `install <source> [--skill <name>]… [--ref <ref>] [--target store] [--name <key>]` | Install into the lazyskill store (the default); see [Installing skills](#installing-skills) |
| `install <source> [--skill <name>]… [--ref <ref>] --target skills [--scope global\|project] [--agent <id\|all>] [--include-undetected] [--force]` | Install as the `skills` CLI does, into `.agents/skills` and its lockfile |
| `create <key> [--description <text>]`, `edit <skill-or-path>` | Create a starter skill or open the file in `$VISUAL` / `$EDITOR` |
| `rename <key> <new-key> [--force]`, `delete <key> [--force]` | Move or remove a skill and update or remove its managed agent links. Both refuse an incomplete registry unless forced; rename also refuses stale registered links. |
| `duplicate <key> <new-key>` | Copy a stored skill under a new manifest name and save its initial snapshot |
| `share <key> --agent <id\|all> [--scope global\|project] [--include-undetected]` | Link a skill to one agent; `all` targets detected agents by default, or all supported agents with `--include-undetected` |
| `unshare <key> --agent <id\|all> [--scope global\|project] [--include-undetected]` | Remove managed links without removing local copies; `all` targets detected agents and existing managed links by default |
| `update <key> [--message <text>]` | Save a local version without fetching from a remote |
| `update <key> --upstream [--force] [--target store\|skills] [--scope global\|project]` | Update from the recorded source; see [Updating skills](#updating-skills) |
| `update --check <key\|--all> [--target store\|skills] [--scope global\|project]` | Check sources for updates without changing anything (`--target` and `--scope` need a key) |
| `update --upstream --all [--force]` | Update all eligible skills and report individual results |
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

## Two ways to own a skill

| Owner | Files | Record | Managed with |
| --- | --- | --- | --- |
| lazyskill store | `~/.local/share/lazyskill/store/<key>` | Git history and `.lazyskill-source.json` | `share`, `update`, `history`, `restore` |
| `skills` CLI, global | `~/.agents/skills/<name>` | `$XDG_STATE_HOME/skills/.skill-lock.json`, or `~/.agents/.skill-lock.json` (v3) | `install --target skills`, `update --upstream` |
| `skills` CLI, project | `<project>/.agents/skills/<name>` | `<project>/skills-lock.json` (v2) | `install --target skills`, `update --upstream` |

`.agents/skills` is the canonical directory of the `skills` CLI. Agents that do
not read it get a link to it: a symlink, or a directory junction on Windows,
which lazyskill recognizes like a symlink. Read-only commands never write a
lockfile, and `doctor` treats links into `.agents/skills` as managed by
`skills`.

`import` (or `i` in the TUI) moves a lockfile skill into the store. It records
the lockfile source, so the stored skill can still be updated, and leaves the
lockfile unchanged.

### Versions and provenance

A skill declares its version in `SKILL.md` front matter, as `version` or
`metadata.version`. `list` adds `[v1.2.0]` and `[skills:global]` or
`[skills:project]` notes, `show --json` and `list --json` report the owner,
source, ref, commit, skill path, and version, and the TUI Info tab shows the
same. For a project lockfile skill they also report whether the installed files
are `tracked`, `modified`, or `missing`.

## Installing skills

A `<source>` is one of:

- `owner/repo`, `owner/repo/sub/path`, `owner/repo@skill`, `owner/repo@v1.2.3`, or `owner/repo#branch`
- a GitHub or GitLab repository or tree URL, an HTTPS or SSH Git URL
- a local directory (the store installs its last commit; `--target skills` copies the files as they are)
- a web address publishing a well-known index at `/.well-known/agent-skills/index.json` or `/.well-known/skills/index.json` (formats `0.1.0` and `0.2.0`; `0.2.0` digests are verified)

A source with several skills needs `--skill <name>`; repeat it or separate names
with commas. A branch follows updates; a tag or commit pins the install.

- **Store** (default): `--name` chooses the key of a single skill. An existing key is never overwritten.
- **Skills** (`--target skills`): `--scope` defaults to `global`. Without `--agent`, or with `all`, detected agents are linked; `--include-undetected` links every supported agent. An existing skill holding other content is refused unless `--force` is given, which also replaces agent entries holding other content. Where links are unavailable, agents get a copy.

`search` queries `https://skills.sh`. `SKILLS_API_URL` overrides the server; it
must use HTTPS, or HTTP on localhost.

## Updating skills

`update --check` and `update --upstream` cover stored and lockfile skills. They
compare the skill's own folder, so unrelated commits in a repository with many
skills are not reported. `update --check` and the TUI Info tab give a GitHub
compare URL when one applies. When a name belongs to both the store and an independent lockfile skill, select one
with `--target` and `--scope` (when a name is in both lockfiles only, project takes
precedence over global unless `--scope global` is passed).

GitHub folders are compared through the GitHub API, trying anonymous access,
then `GITHUB_TOKEN` or `GH_TOKEN`, then `gh api`, and falling back to Git.

A project lockfile skill with local edits is not overwritten without `--force`.
The global lockfile records no content hash, so edits to a global skill cannot
be detected and an update replaces them. In the TUI, updating a modified skill
offers **Adopt into lazyskill store** (keep the edits) or **Overwrite from
source** (discard them).

## TUI Install Hub

Press `I`, or choose it from the `m` actions menu:

1. Search skills.sh (add `owner:NAME` to limit the search), or enter a source, optionally followed by a ref.
2. If the source has several skills, check them with Space (`a` toggles all) and press Enter.
3. Choose the lazyskill store (with a custom key for a single skill) or the global or project skills lockfile, then the agents to link: detected, all, or one.
4. An existing lockfile skill is replaced only after choosing **Force / Replace**.

Esc goes back one step and cancels a search or source read. During an install it
requests cancellation, and the result reports what happened.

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
| `C` | Check store and lockfile sources for updates on demand |
| Mouse click | Focus pane, select row, or select Preview tabs |
| `1` / `2` / `3` / `4`, Tab / Shift+Tab | Focus Skills, Agents, Versions, or Preview |
| `j` / `k`, ↑ / ↓ | Move within the focused pane |
| `[` / `]` | Switch between Content, Diff, and Info tabs |
| `/`, then Enter or Esc | Filter by skill name or description; Esc again clears the filter |
| `i` | Import (adopt) the selected skill and link its source installation |
| `I` / `U` | Open the Install Hub / update the selected store or lockfile skill from its source |
| `n` / `e` / `R` / `x` | Create, edit, rename, or delete a skill |
| `y` / `z` | Duplicate the selected skill or restore a deleted skill |
| `g` | Switch between global and project sharing scope |
| `a` | Toggle visibility of undetected agents |
| Space / `s` | Toggle sharing or open guided sharing |
| `S` | Open guided share or unshare in the active scope |
| `u` | Save local version (Git snapshot) |
| Enter / `c` | Confirm restore of the selected version in the Versions pane |
| `v` | Pin or clear the first version for comparison |
| `J` / `K`, Page Up / Page Down | Scroll preview, diff, or dialog details (mouse wheel scrolls preview) |
| `r` / Esc | Rescan the filesystem immediately or cancel a scan; idle scans run every five seconds |
| `D` / `!` | Open doctor and repair / inspect full error details |
| `?` | Toggle help |
| `q` / Ctrl+C | Quit |

Skill badges: `G` global, `P` project, `S` in the store, `Kg` / `Kp` managed by
the global or project skills lockfile, `L` number of linked agents, `*` unsaved
changes, and `↑` an update available. Compatible agents that read the same
`.agents/skills` directory will see the same links.
