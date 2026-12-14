package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
)

// Install targets.
const (
	// TargetStore is the lazyskill Git store.
	TargetStore = "store"
	// TargetSkills is the .agents/skills directory and lockfiles of the skills CLI.
	TargetSkills = "skills"
)

// Values of LinkResult.Status of a skills CLI installation.
const (
	linkStatusLinked = "linked"
	linkStatusCopied = "copied"
	// linkStatusShared marks an agent that reads .agents/skills itself.
	linkStatusShared = "shared"
	// linkStatusKept marks an existing entry that was left as it is.
	linkStatusKept  = "kept"
	linkStatusError = "error"
)

// ErrSkillExists marks an installed skill that only --force replaces.
var ErrSkillExists = errors.New("skill already exists")

// SourceSkill is one skill a source offers. Its text is safe to print.
type SourceSkill struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Version     string `json:"version,omitempty"`
	// SkillPath is the path of SKILL.md inside a repository or directory, and
	// empty for well-known skills.
	SkillPath string `json:"skill_path,omitempty"`
}

// SourceListing describes a source and the skills it offers.
type SourceListing struct {
	Type   string        `json:"type"`
	Source string        `json:"source"`
	URL    string        `json:"url"`
	Ref    string        `json:"ref,omitempty"`
	Skills []SourceSkill `json:"skills"`
}

// DiscoverOptions narrows DiscoverSourceSkills.
type DiscoverOptions struct {
	Ref, Subpath string
	// Target is TargetStore or TargetSkills. A local directory is read as it is
	// for the skills target, and from its last commit for the store.
	Target string
	// Skills keeps only the named skills.
	Skills []string
}

// DiscoverSourceSkills lists the skills of any source ParseSource accepts:
// hosted and Git repositories, local directories, and well-known indexes. It
// only reads the source.
func DiscoverSourceSkills(ctx context.Context, rawSource string, opts DiscoverOptions) (SourceListing, error) {
	src, err := openSource(ctx, rawSource, opts.Ref, opts.Subpath, opts.Target != TargetStore)
	if err != nil {
		return SourceListing{}, err
	}
	defer src.close()
	skills := src.skills
	filters := opts.Skills
	if len(filters) == 0 && src.parsed.SkillFilter != "" {
		filters = []string{src.parsed.SkillFilter}
	}
	if len(filters) != 0 {
		if skills, err = src.choose(filters); err != nil {
			return SourceListing{}, err
		}
	}
	listing := SourceListing{Type: src.parsed.Type, Source: src.parsed.Source, URL: src.parsed.URL, Ref: src.ref}
	for _, skill := range skills {
		listing.Skills = append(listing.Skills, SourceSkill{
			Name: sanitizeRemoteText(skill.Name), Description: sanitizeRemoteText(skill.Description),
			Version: sanitizeRemoteText(skill.Version), SkillPath: skill.SkillPath,
		})
	}
	return listing, nil
}

// skillSource is an opened source: a checked out repository, a local directory,
// or a well-known index. Its temporary files live in tmp.
type skillSource struct {
	parsed                      ParsedSource
	ref, subpath                string
	tmp, remote, root, revision string
	repo                        *Store
	index                       *wellKnownIndex
	skills                      []DiscoveredSkill
}

func openSource(ctx context.Context, rawSource, ref, subpath string, workingTree bool) (*skillSource, error) {
	parsed, err := ParseSource(rawSource)
	if err != nil {
		return nil, err
	}
	src := &skillSource{parsed: parsed, ref: cmp.Or(ref, parsed.Ref), subpath: cmp.Or(subpath, parsed.Subpath)}
	if src.tmp, err = os.MkdirTemp("", "lazyskill-git-"); err != nil {
		return nil, err
	}
	switch {
	case parsed.Type == SourceWellKnown:
		err = src.openWellKnown(ctx)
	case parsed.Type == SourceLocal && workingTree && src.ref == "":
		src.root = parsed.URL
		src.skills, err = DiscoverRepoSkills(src.root, src.subpath)
	default:
		err = src.openRepository(ctx)
	}
	if err != nil {
		src.close()
		return nil, err
	}
	return src, nil
}

func (src *skillSource) close() {
	_ = os.RemoveAll(src.tmp)
}

func (src *skillSource) openRepository(ctx context.Context) error {
	remote, err := gitRemote(src.parsed.URL)
	if err != nil {
		return err
	}
	src.remote, src.root = remote, checkoutDir(src.tmp, remote)
	if src.repo, err = cloneUpstreamContext(ctx, remote, src.root); err != nil {
		return err
	}
	if src.revision, err = src.repo.resolveRef(src.ref); err != nil {
		return err
	}
	if err := src.repo.checkoutRevision(src.revision); err != nil {
		return err
	}
	src.skills, err = DiscoverRepoSkills(src.root, src.subpath)
	return err
}

// openWellKnown reads the index of a web address. An HTTPS address without one
// may still be a Git repository.
func (src *skillSource) openWellKnown(ctx context.Context) error {
	base, filter, err := normalizeWellKnownURL(src.parsed.URL)
	if err != nil {
		return err
	}
	index, err := fetchWellKnownIndex(ctx, base)
	if err != nil {
		location, parseErr := url.Parse(src.parsed.URL)
		if !errors.Is(err, ErrNoWellKnownIndex) || ctx.Err() != nil || parseErr != nil || location.Scheme != "https" || filter != "" {
			return err
		}
		src.parsed.Type, src.parsed.Source = SourceGit, repositoryPath(location.Path)
		if gitErr := src.openRepository(ctx); gitErr != nil {
			return errors.Join(err, gitErr)
		}
		return nil
	}
	if src.ref != "" || src.subpath != "" {
		return fmt.Errorf("a well-known source has no Git ref or subpath: %s", base)
	}
	src.parsed.URL, src.parsed.SkillFilter = base, cmp.Or(src.parsed.SkillFilter, filter)
	src.index = &index
	for _, entry := range index.entries {
		src.skills = append(src.skills, DiscoveredSkill{Name: entry.name, Description: entry.description, FolderPath: entry.name})
	}
	return nil
}

// choose returns the skills named by filters, or the only skill of the source
// when there are none.
func (src *skillSource) choose(filters []string) ([]DiscoveredSkill, error) {
	if len(filters) == 0 {
		filters = []string{src.parsed.SkillFilter}
	}
	var chosen []DiscoveredSkill
	for _, filter := range filters {
		skill, err := selectSkill(src.skills, filter)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(chosen, skill) {
			chosen = append(chosen, skill)
		}
	}
	return chosen, nil
}

// export writes a skill folder into dest as the store keeps it, and returns the
// well-known digest of a well-known skill.
func (src *skillSource) export(ctx context.Context, skill DiscoveredSkill, dest string) (string, error) {
	if src.index == nil {
		return "", exportSkillFolder(src.root, skill.FolderPath, dest)
	}
	entry, err := src.index.entry(skill.Name)
	if err != nil {
		return "", err
	}
	return entry.materialize(ctx, dest)
}

// materialize writes a skill folder into dest as the skills CLI installs it.
func (src *skillSource) materialize(ctx context.Context, skill DiscoveredSkill, dest string) (string, error) {
	if src.index != nil {
		return src.export(ctx, skill, dest)
	}
	// The export refuses links that leave the repository; the install then takes
	// only what the skills CLI would.
	if err := exportSkillFolder(src.root, skill.FolderPath, dest+".checked"); err != nil {
		return "", err
	}
	if err := materializeSkill(skill.AbsDir, dest); err != nil {
		return "", err
	}
	// The store and the hash require the canonical spelling.
	entries, err := os.ReadDir(dest)
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return entry.Name() == "SKILL.md" }) {
		for _, entry := range entries {
			if strings.EqualFold(entry.Name(), "SKILL.md") {
				return "", os.Rename(filepath.Join(dest, entry.Name()), filepath.Join(dest, "SKILL.md"))
			}
		}
	}
	return "", nil
}

// SkillsInstallOptions configures InstallToSkillsLock.
type SkillsInstallOptions struct {
	Home, Project string
	// Scope is agents.Global or agents.Project.
	Scope        string
	Ref, Subpath string
	// Skills names the skills to install; empty means the only one.
	Skills []string
	// Agents names the agents to link. Empty or "all" means the detected ones,
	// or every supported agent with IncludeUndetected.
	Agents            []string
	IncludeUndetected bool
	// Force replaces existing skills and agent entries that hold other content.
	Force bool
	// Detected overrides agent detection.
	Detected []agents.DetectedAgent
}

// SkillsInstallResult describes one skill installed for the skills CLI.
type SkillsInstallResult struct {
	Name       string       `json:"name"`
	Scope      string       `json:"scope"`
	Path       string       `json:"path"`
	Source     string       `json:"source"`
	SourceType string       `json:"source_type"`
	Commit     string       `json:"commit,omitempty"`
	Agents     []LinkResult `json:"agents"`
}

type skillInstall struct {
	key, leaf, staged, target, computed string
	write                               bool
	local                               skillslock.LocalLockEntry
	global                              skillslock.GlobalLockEntry
	result                              SkillsInstallResult
}

// InstallToSkillsLock installs skills the way the skills CLI does: their files in
// .agents/skills of the scope, links from the agent directories, and lockfile
// entries. It never touches the lazyskill store. A link that cannot be created is
// reported per agent after the skills were recorded.
func InstallToSkillsLock(ctx context.Context, rawSource string, opts SkillsInstallOptions) ([]SkillsInstallResult, error) {
	boundary := opts.Home
	if opts.Scope == agents.Project {
		boundary = opts.Project
	} else if opts.Scope != agents.Global {
		return nil, fmt.Errorf("invalid scope %q; choose global or project", opts.Scope)
	}
	root := agents.CanonicalSkillsDir(opts.Home, opts.Project, opts.Scope)
	if root == "" || boundary == "" {
		return nil, fmt.Errorf("missing directory of the %s scope", opts.Scope)
	}
	if opts.Scope == agents.Project && sameDirectory(root, agents.CanonicalSkillsDir(opts.Home, opts.Project, agents.Global)) {
		return nil, errors.New("project and global directories match; switch to global scope")
	}
	targets, err := installAgents(opts)
	if err != nil {
		return nil, err
	}
	// An unreadable lockfile is reported before anything is downloaded or written.
	var snap LockSnapshot
	if opts.Scope == agents.Project {
		snap.Local, err = skillslock.ReadLocalLock(opts.Project)
	} else {
		snap.Global, err = skillslock.ReadGlobalLock(opts.Home)
	}
	if err != nil {
		return nil, err
	}

	src, err := openSource(ctx, rawSource, opts.Ref, opts.Subpath, true)
	if err != nil {
		return nil, err
	}
	defer src.close()
	selected, err := src.choose(opts.Skills)
	if err != nil {
		return nil, err
	}
	plans := make([]*skillInstall, 0, len(selected))
	for i, skill := range selected {
		plan, err := src.plan(ctx, skill, filepath.Join(src.tmp, fmt.Sprintf("install-%d", i)), snap, opts)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(plans, func(other *skillInstall) bool { return other.leaf == plan.leaf }) {
			return nil, fmt.Errorf("two selected skills install into %s", plan.leaf)
		}
		plan.result.Path = filepath.Join(root, plan.leaf)
		if err := plan.inspect(boundary, snap, opts); err != nil {
			return nil, err
		}
		plans = append(plans, plan)
	}

	var replaced []replacedDir
	rollback := func(cause error) error {
		for _, dir := range slices.Backward(replaced) {
			cause = errors.Join(cause, dir.restore())
		}
		return cause
	}
	for _, plan := range plans {
		if !plan.write {
			continue
		}
		dir, err := replaceDir(plan.staged, plan.target)
		if err != nil {
			return nil, rollback(err)
		}
		replaced = append(replaced, dir)
	}
	if opts.Scope == agents.Project {
		entries := map[string]skillslock.LocalLockEntry{}
		for _, plan := range plans {
			entries[plan.key] = plan.local
		}
		err = skillslock.UpsertLocalLockEntries(opts.Project, entries)
	} else {
		entries := map[string]skillslock.GlobalLockEntry{}
		for _, plan := range plans {
			entries[plan.key] = plan.global
		}
		err = skillslock.UpsertGlobalLockEntries(opts.Home, entries)
	}
	if err != nil {
		return nil, rollback(err)
	}
	for _, dir := range replaced {
		// A leftover temporary directory does not undo a recorded installation.
		_ = os.RemoveAll(dir.work)
	}

	results := make([]SkillsInstallResult, 0, len(plans))
	var joined error
	for _, plan := range plans {
		plan.result.Agents = []LinkResult{}
		for _, agent := range targets {
			link, err := plan.link(agent, root, opts)
			if err != nil {
				link.Status, link.Error = linkStatusError, err.Error()
				joined = errors.Join(joined, fmt.Errorf("%s: %s: %w", plan.key, agent.ID, err))
			}
			plan.result.Agents = append(plan.result.Agents, link)
		}
		results = append(results, plan.result)
	}
	return results, joined
}

// installAgents returns the agents an installation links.
func installAgents(opts SkillsInstallOptions) ([]agents.Agent, error) {
	all := len(opts.Agents) == 0 || slices.Contains(opts.Agents, "all")
	for _, id := range opts.Agents {
		if _, ok := agents.AgentByID(id); !ok && id != "all" {
			return nil, fmt.Errorf("unknown agent %q", id)
		}
	}
	detected := map[string]bool{}
	if all && !opts.IncludeUndetected {
		found := opts.Detected
		if found == nil {
			found = agents.Detect(opts.Home, opts.Project)
		}
		for _, agent := range found {
			if agent.Detected() {
				detected[cmp.Or(agent.ID, agent.Agent.ID)] = true
			}
		}
	}
	var targets []agents.Agent
	for _, agent := range agents.Supported {
		if slices.Contains(opts.Agents, agent.ID) || (all && (opts.IncludeUndetected || detected[agent.ID])) {
			targets = append(targets, agent)
		}
	}
	return targets, nil
}

// plan stages one skill and builds its lockfile entry.
func (src *skillSource) plan(ctx context.Context, skill DiscoveredSkill, staged string, snap LockSnapshot, opts SkillsInstallOptions) (*skillInstall, error) {
	digest, err := src.materialize(ctx, skill, staged)
	if err != nil {
		return nil, err
	}
	key := skill.Name
	if validateLockName(key) != nil {
		key = skillslock.SanitizeName(skill.Name)
	}
	// Reuse the key that already owns the directory, so that no other entry names it.
	existing := make([]string, 0, len(snap.Local.Skills)+len(snap.Global.Skills))
	for name := range snap.Local.Skills {
		existing = append(existing, name)
	}
	for name := range snap.Global.Skills {
		existing = append(existing, name)
	}
	slices.Sort(existing)
	if !slices.Contains(existing, key) {
		if i := slices.IndexFunc(existing, func(name string) bool {
			return skillslock.SanitizeName(name) == skillslock.SanitizeName(key)
		}); i >= 0 {
			key = existing[i]
		}
	}
	if err := validateLockName(key); err != nil {
		return nil, err
	}
	// As the skills CLI does, a skill installed under another name records it.
	skillName := ""
	if key != skill.Name && src.index == nil {
		skillName = skill.Name
		if err := renameStagedSkill(staged, key); err != nil {
			return nil, err
		}
	}
	computed, err := skillslock.ComputeSkillFolderHash(staged, "")
	if err != nil {
		return nil, err
	}
	plan := &skillInstall{key: key, leaf: skillslock.SanitizeName(key), staged: staged, computed: computed}
	plan.result = SkillsInstallResult{
		Name: key, Scope: opts.Scope, Source: src.parsed.Source, SourceType: src.parsed.Type, Commit: src.revision,
	}

	sourceURL := src.remote
	var baseURL string
	switch {
	case src.index != nil:
		entry, err := src.index.entry(skill.Name)
		if err != nil {
			return nil, err
		}
		sourceURL, baseURL = entry.sourceURL(), src.index.base
	case src.parsed.Type == SourceLocal:
		sourceURL = src.parsed.URL
	}

	plan.local = skillslock.LocalLockEntry{
		Source: src.parsed.Source, SourceType: src.parsed.Type, Ref: src.ref, Commit: src.revision,
		SkillPath: skill.SkillPath, SkillName: skillName, ComputedHash: computed, WellKnownDigest: digest,
	}
	switch {
	case src.index != nil:
		plan.local.SourceURL = baseURL
	// The project lockfile is shared, so it only names a URL it cannot derive.
	case src.parsed.Type == SourceLocal:
	case src.parsed.Type != SourceGitHub || src.remote != "https://github.com/"+src.parsed.Source+".git":
		plan.local.SourceURL = src.remote
	}

	plan.global = skillslock.GlobalLockEntry{
		Source: src.parsed.Source, SourceType: src.parsed.Type, SourceURL: sourceURL, Ref: src.ref, Commit: src.revision,
		SkillPath: skill.SkillPath, SkillName: skillName, SourceBaseURL: baseURL, WellKnownDigest: digest,
	}
	// The skills CLI records a tree SHA for GitHub and a content hash otherwise.
	switch {
	case src.index != nil:
	case src.parsed.Type == SourceGitHub && src.repo != nil:
		if plan.global.SkillFolderHash, err = src.repo.treeHash(src.revision, skill.FolderPath); err != nil {
			return nil, err
		}
	default:
		plan.global.SkillFolderHash = computed
	}
	return plan, nil
}

// inspect decides whether the canonical directory has to be written, refusing to
// replace content the lockfile does not vouch for unless forced.
func (plan *skillInstall) inspect(boundary string, snap LockSnapshot, opts SkillsInstallOptions) error {
	full, info, isLink, err := inspectInstallDir(boundary, plan.result.Path)
	if err != nil {
		return err
	}
	plan.target, plan.write = full, true
	refused := func(why string) error {
		return fmt.Errorf("%w: %s %s; use --force to replace it", ErrSkillExists, plan.result.Path, why)
	}
	switch {
	case info == nil:
		return nil
	case isLink:
		if !opts.Force {
			return refused("is a link")
		}
		return nil
	case !info.IsDir():
		if !opts.Force {
			return refused("is not a directory")
		}
		return nil
	}
	installed, err := skillslock.ComputeSkillFolderHash(full, "")
	if err == nil && installed == plan.computed && hasEntry(full, "SKILL.md") {
		plan.write = false
		return nil
	}
	if opts.Force {
		return nil
	}
	if hasUnlockedContent(full) {
		return refused("holds content the lockfile does not record")
	}
	// An unmodified installation of the same source can be upgraded.
	sameSource := func(source, sourceType string) bool {
		return source == plan.result.Source && sourceType == plan.result.SourceType
	}
	if opts.Scope == agents.Project {
		if entry, ok := snap.Local.Skills[plan.key]; ok && sameSource(entry.Source, entry.SourceType) &&
			skillslock.GetLockedSkillState(opts.Project, plan.key, entry, full) == skillslock.StateTracked {
			return nil
		}
	} else if entry, ok := snap.Global.Skills[plan.key]; ok && sameSource(entry.Source, entry.SourceType) &&
		err == nil && entry.SkillFolderHash == installed {
		return nil
	}
	return refused("holds other content")
}

// link makes the installed skill visible to an agent.
func (plan *skillInstall) link(agent agents.Agent, root string, opts SkillsInstallOptions) (LinkResult, error) {
	dir := agent.SkillDir(opts.Home, opts.Project, opts.Scope)
	result := LinkResult{Agent: agent.ID, Path: dir}
	if dir == "" {
		return result, errors.New("the agent has no skills directory in this scope")
	}
	canonical := plan.result.Path
	if sameDirectory(dir, root) {
		result.Status = linkStatusShared
		return result, nil
	}
	parent, rel, err := agentPath(dir, plan.leaf, true, []string{agent.SkillBoundary(opts.Home, opts.Project, opts.Scope)})
	if err != nil {
		return result, err
	}
	defer parent.Close()
	full := filepath.Join(parent.Name(), rel)

	backup := ""
	info, err := os.Lstat(full)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return result, err
	default:
		_, isLink, err := skillslock.ReadLinkIfLink(info, full)
		if err != nil {
			return result, err
		}
		if sameDirectory(full, canonical) {
			result.Status = linkStatusLinked
			if !isLink {
				result.Status = linkStatusShared
			}
			return result, nil
		}
		if !opts.Force {
			result.Status = linkStatusKept
			return result, nil
		}
		// Outside the skills directory, so that scans never see the old entry.
		resolved, err := resolvedAbs(filepath.Dir(full))
		if err != nil {
			return result, err
		}
		work, err := os.MkdirTemp(filepath.Dir(resolved), ".lazyskill-update-")
		if err != nil {
			return result, err
		}
		backup = filepath.Join(work, "old")
		if err := renameWithRetry(full, backup); err != nil {
			return result, errors.Join(err, os.Remove(work))
		}
	}

	target, err := filepath.Abs(canonical)
	if err == nil {
		err = scopedSymlink(parent, target, rel)
	}
	result.Status = linkStatusLinked
	// Without the privilege to create links, Windows gets a copy.
	if err != nil && IsSymlinkPrivilegeError(err) {
		var copied replacedDir
		if copied, err = replaceDir(canonical, full); err == nil {
			result.Status = linkStatusCopied
			err = os.RemoveAll(copied.work)
		}
	}
	if backup == "" {
		return result, err
	}
	if err != nil {
		if restore := renameWithRetry(backup, full); restore != nil {
			return result, errors.Join(err, fmt.Errorf("the previous entry is kept in %s: %w", backup, restore))
		}
	}
	// RemoveAll deletes a link itself, never what it points to.
	return result, errors.Join(err, os.RemoveAll(filepath.Dir(backup)))
}

// sameDirectory reports whether two paths name the same directory.
func sameDirectory(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	first, err := resolvedInfo(a)
	if err != nil {
		return false
	}
	second, err := resolvedInfo(b)
	return err == nil && os.SameFile(first, second)
}
