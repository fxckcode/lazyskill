package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/fxckcode/lazyskill/internal/skillslock"
)

type Store struct {
	Path     string
	isolated bool
}

type Version struct {
	Hash, ShortHash string
	Date            time.Time
	Message         string
}

func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "lazyskill", "store"), nil
}

func New(path string) *Store {
	return &Store{Path: path}
}

func (s *Store) git(args ...string) (string, error) {
	return s.gitContext(context.Background(), args...)
}

func (s *Store) gitContext(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--literal-pathspecs", "-c", "core.autocrlf=false", "-c", "core.safecrlf=false", "-C", s.Path}, args...)...)
	if s.isolated {
		isolateGit(cmd)
	}
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out), nil
}

func (s *Store) EnsureInit() error {
	return s.lock(s.ensureInit)
}

func (s *Store) ensureInit() error {
	if err := os.MkdirAll(s.Path, 0700); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(s.Path, ".git")); errors.Is(err, os.ErrNotExist) {
		if _, err := s.git("init"); err != nil {
			return err
		}
		if _, err := s.git("config", "--local", "core.autocrlf", "false"); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := s.snapshotAttributes(); err != nil {
		return err
	}
	if err := s.excludeMetadata(); err != nil {
		return err
	}
	for _, setting := range [][2]string{{"user.name", "lazyskill"}, {"user.email", "lazyskill@local"}} {
		values, err := s.git("config", "--local", "--get", setting[0])
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return err
			}
		}
		if strings.TrimSpace(values) == "" {
			if _, err := s.git("config", "--local", setting[0], setting[1]); err != nil {
				return err
			}
		}
	}
	if _, err := s.git("rev-parse", "--verify", "HEAD"); err != nil {
		if _, err := s.git("commit", "--allow-empty", "--only", "-m", "Initialize lazyskill store"); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) snapshotAttributes() error {
	info := filepath.Join(s.Path, ".git", "info")
	if err := os.MkdirAll(info, 0700); err != nil {
		return err
	}
	path := filepath.Join(info, "attributes")
	const rule = "* -text -crlf -filter -eol -ident -working-tree-encoding"
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if strings.HasSuffix(strings.TrimSpace(string(data)), rule) {
		return nil
	}
	return os.WriteFile(path, append(data, []byte("\n"+rule+"\n")...), 0600)
}

var ErrInvalidSkillName = errors.New("invalid skill name")

func validateName(name string) error {
	if !filepath.IsLocal(name) || filepath.Base(name) != name ||
		name == "." || strings.TrimSpace(name) == "" || strings.EqualFold(name, ".git") || strings.HasPrefix(strings.ToLower(name), ".lazyskill-") ||
		strings.ContainsAny(name, "\\\x00") {
		return fmt.Errorf("%w %q", ErrInvalidSkillName, name)
	}
	return nil
}

func (s *Store) ImportSkill(name, sourcePath string, replaceWithSymlink bool, boundary ...string) error {
	return s.lock(func() error {
		return s.importSkill(name, sourcePath, replaceWithSymlink, false, boundary...)
	})
}

// ImportSkillWithProvenance imports like ImportSkill and, when a skills CLI
// lockfile tracks the folder from a Git or well-known source, records that
// source so the skill can be updated. The lockfiles are only read.
func (s *Store) ImportSkillWithProvenance(name, sourcePath string, replaceWithSymlink bool, home, project string, boundary ...string) error {
	return s.lock(func() error {
		// Looked up before the import may replace the source with a link.
		source, found := lockedUpstream(home, project, sourcePath)
		var prepare func(string) error
		if found {
			prepare = func(staged string) error { return recordSource(staged, source) }
		}
		return s.importPrepared(name, sourcePath, replaceWithSymlink, false, prepare, boundary...)
	})
}

// recordSource adds the upstream of a staged skill that does not carry one.
func recordSource(staged string, source Upstream) error {
	if _, err := os.Lstat(filepath.Join(staged, sourceManifest)); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if source.ComputedHash == "" {
		hash, err := skillslock.ComputeSkillFolderHash(staged, "")
		if err != nil {
			return err
		}
		source.ComputedHash = hash
	}
	return writeSource(staged, source)
}

func (s *Store) importSkill(name, sourcePath string, replaceWithSymlink, overwrite bool, boundary ...string) error {
	return s.importPrepared(name, sourcePath, replaceWithSymlink, overwrite, nil, boundary...)
}

// importPrepared imports a skill, letting prepare complete a staged folder
// before it is committed.
func (s *Store) importPrepared(name, sourcePath string, replaceWithSymlink, overwrite bool, prepare func(string) error, boundary ...string) error {
	if err := validateName(name); err != nil {
		return err
	}
	var scope *os.Root
	var sourceRel string
	if len(boundary) > 0 {
		var err error
		scope, sourceRel, err = scopedPath(boundary[0], sourcePath)
		if err != nil {
			return err
		}
		defer scope.Close()
		entry, err := scope.Lstat(sourceRel)
		if err != nil {
			return err
		}
		_, isLink, err := skillslock.ReadLinkIfLink(entry, filepath.Join(scope.Name(), sourceRel))
		if err != nil {
			return err
		}
		if isLink {
			return fmt.Errorf("cannot adopt a symlink: %s", sourcePath)
		}
		sourcePath = filepath.Join(scope.Name(), sourceRel)
	}
	source, err := resolvedAbs(sourcePath)
	if err != nil {
		return err
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		info, err := os.Lstat(filepath.Join(source, "SKILL.md"))
		if err != nil {
			return fmt.Errorf("read source skill: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("source skill must contain a regular SKILL.md: %s", source)
		}
	} else if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(source), ".md") {
		return fmt.Errorf("source must be a skill directory or Markdown file: %s", source)
	}
	if err := s.ensureInit(); err != nil {
		return err
	}
	root, err := resolvedAbs(s.Path)
	if err != nil {
		return err
	}
	destination := filepath.Join(root, name)
	if source == destination {
		return fmt.Errorf("store path %s already exists", destination)
	}
	if containsPath(source, root) || containsPath(root, source) {
		return fmt.Errorf("source overlaps the skill store: %s", source)
	}

	msg := "Import skill " + name
	hasDestination := false
	if existing, err := os.Lstat(destination); err == nil {
		if !overwrite {
			return fmt.Errorf("store path %s already exists; choose a different skill name", destination)
		}
		if !existing.IsDir() {
			return fmt.Errorf("store destination is not a directory: %s", destination)
		}
		hasDestination = true
		msg = "Update skill " + name
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	tmp, err := os.MkdirTemp(root, ".import-")
	if err != nil {
		return err
	}
	staged, backup := filepath.Join(tmp, "skill"), filepath.Join(tmp, "backup")
	if err := os.Mkdir(staged, 0700); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if info.IsDir() {
		if scope == nil {
			err = copyTree(source, staged)
		} else {
			var sourceRoot *os.Root
			sourceRoot, err = scope.OpenRoot(sourceRel)
			if err == nil {
				err = copyTreeFromRoot(sourceRoot, source, staged)
				sourceRoot.Close()
			}
		}
	} else {
		if scope != nil {
			err = copyFromRoot(scope, sourceRel, filepath.Join(staged, "SKILL.md"))
		} else {
			err = copyFile(source, filepath.Join(staged, "SKILL.md"))
		}
		if err == nil {
			err = os.Chmod(staged, 0755)
		}
	}
	if err == nil && prepare != nil && info.IsDir() {
		err = prepare(staged)
	}
	if err != nil {
		os.RemoveAll(tmp)
		return err
	}
	head, err := s.git("rev-parse", "HEAD")
	if err != nil {
		return errors.Join(err, os.RemoveAll(tmp))
	}
	journal := mutationJournal{Head: head, Key: name, Stage: filepath.Base(tmp), WasExisting: hasDestination}
	if err := s.beginMutation(&journal); err != nil {
		return errors.Join(err, os.RemoveAll(tmp))
	}
	rollback := func(cause error) error { return errors.Join(cause, s.recoverMutation()) }
	if hasDestination {
		if err := os.Rename(destination, backup); err != nil {
			return rollback(err)
		}
	}
	if err := os.Rename(staged, destination); err != nil {
		return rollback(err)
	}
	if replaceWithSymlink {
		target := destination
		if !info.IsDir() {
			target = filepath.Join(destination, "SKILL.md")
		}
		if scope == nil {
			parent, resolveErr := resolvedAbs(filepath.Dir(sourcePath))
			if resolveErr != nil {
				return rollback(resolveErr)
			}
			scope, err = os.OpenRoot(parent)
			if err != nil {
				return rollback(err)
			}
			defer scope.Close()
			sourceRel = filepath.Base(sourcePath)
		}
		err = stageSourceLink(scope, sourceRel, target, func(stage string) error {
			journal.SourceRoot, journal.Source, journal.SourceStage = scope.Name(), sourceRel, stage
			return s.writeMetadata(journalFile, journal)
		})
		if err != nil {
			return rollback(err)
		}
	}
	if err := s.commitMutation(journal, msg); err != nil {
		return rollback(err)
	}
	return s.recoverMutation()
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolvedAbs resolves symlinks and Windows junctions of an existing path.
func resolvedAbs(path string) (string, error) {
	return skillslock.ResolveReal(path)
}

// removeLink deletes a symlink or Windows junction, never what it points to.
func removeLink(root *os.Root, path string) error {
	info, err := root.Lstat(path)
	if err != nil {
		return err
	}
	_, isLink, err := skillslock.ReadLinkIfLink(info, filepath.Join(root.Name(), path))
	if err != nil {
		return err
	}
	if isLink && info.Mode()&os.ModeSymlink == 0 {
		// Root.Remove deletes the junction itself and cannot leave the root.
		return root.Remove(path)
	}
	return scopedRemoveLink(root, path)
}

func copyTree(source, target string) error {
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	return copyTreeFromRoot(root, source, target)
}

func copyTreeFromRoot(root *os.Root, source, target string) error {
	type directory struct {
		path string
		mode fs.FileMode
	}
	var dirs []directory
	err := fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		path := filepath.Join(source, filepath.FromSlash(rel))
		if rel != "." && strings.EqualFold(entry.Name(), ".git") {
			return fmt.Errorf("source skill contains Git metadata: %s", path)
		}
		dest := filepath.Join(target, filepath.FromSlash(rel))
		info, err := root.Lstat(filepath.FromSlash(rel))
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if rel != "." {
				if err := os.Mkdir(dest, 0700); err != nil {
					return err
				}
			}
			dirs = append(dirs, directory{dest, info.Mode().Perm() | 0700})
			return nil
		}
		link, isLink, err := skillslock.ReadLinkIfLink(info, path)
		if err != nil {
			return err
		}
		if isLink {
			if !filepath.IsAbs(link) {
				resolved, err := filepath.EvalSymlinks(filepath.Dir(path) + string(filepath.Separator) + link)
				if err == nil && !containsPath(source, resolved) {
					link = resolved
				}
			}
			return os.Symlink(link, dest)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file type: %s", path)
		}
		return copyFromRoot(root, filepath.FromSlash(rel), dest)
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i].path, dirs[i].mode); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(source, target string) error {
	root, err := os.OpenRoot(filepath.Dir(source))
	if err != nil {
		return err
	}
	defer root.Close()
	return copyFromRoot(root, filepath.Base(source), target)
}

func copyFromRoot(root *os.Root, source, target string) error {
	from, err := root.Open(source)
	if err != nil {
		return err
	}
	defer from.Close()
	info, err := from.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file: %s", source)
	}
	to, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(to, from)
	return errors.Join(err, to.Close())
}

func (s *Store) ShareToAgent(skillName, targetDir string, boundary ...string) error {
	return s.lock(func() error { return s.share(skillName, targetDir, boundary...) })
}

func (s *Store) share(skillName, targetDir string, boundary ...string) error {
	if err := validateName(skillName); err != nil {
		return err
	}
	if targetDir == "" {
		return errors.New("missing agent skills directory")
	}
	source, err := filepath.Abs(filepath.Join(s.Path, skillName))
	if err != nil {
		return err
	}
	info, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("find stored skill %s: %w", skillName, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("stored skill is not a directory: %s", source)
	}
	root, target, err := agentPath(targetDir, skillName, true, boundary)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := scopedSymlink(root, source, target); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		full := filepath.Join(root.Name(), target)
		if info, err := root.Lstat(target); err == nil {
			if _, isLink, err := skillslock.ReadLinkIfLink(info, full); err == nil && isLink {
				resolvedTarget, targetErr := resolvedAbs(full)
				resolvedSource, sourceErr := resolvedAbs(source)
				if targetErr == nil && sourceErr == nil && resolvedTarget == resolvedSource {
					return nil
				}
			}
		}
		return fmt.Errorf("cannot share skill: %s already exists and is not linked to %s", filepath.Join(targetDir, skillName), source)
	}
	if err := s.setLink(filepath.Join(root.Name(), target), skillName); err != nil {
		return errors.Join(err, scopedRemoveLink(root, target))
	}
	return nil
}

func (s *Store) UnshareFromAgent(skillName, targetDir string, boundary ...string) error {
	return s.lock(func() error { return s.unshare(skillName, targetDir, boundary...) })
}

func (s *Store) unshare(skillName, targetDir string, boundary ...string) error {
	if err := validateName(skillName); err != nil {
		return err
	}
	if targetDir == "" {
		return errors.New("missing agent skills directory")
	}
	return s.unshareLink(skillName, skillName, targetDir, boundary...)
}

func (s *Store) UnshareInstallation(skillName, path, boundary string) error {
	return s.lock(func() error { return s.unshareLink(skillName, filepath.Base(path), filepath.Dir(path), boundary) })
}

func (s *Store) unshareLink(skillName, leaf, targetDir string, boundary ...string) error {
	root, target, err := agentPath(targetDir, leaf, false, boundary)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, isLink, err := skillslock.ReadLinkIfLink(info, filepath.Join(root.Name(), target))
	if err != nil {
		return err
	}
	if !isLink {
		return fmt.Errorf("cannot unshare skill: %s is not a symlink", target)
	}
	key, raw, err := s.linkKey(root, target)
	if err != nil {
		return err
	}
	if key != skillName {
		return fmt.Errorf("cannot unshare %s: link does not point to the managed skill %s", target, skillName)
	}
	if err := removeLink(root, target); err != nil {
		return err
	}
	if err := s.setLink(filepath.Join(root.Name(), target), ""); err != nil {
		return errors.Join(err, scopedSymlink(root, raw, target))
	}
	return nil
}

func (s *Store) UpdateSkill(skillName, message string) error {
	return s.lock(func() error { return s.updateSkill(skillName, message) })
}

func (s *Store) updateSkill(skillName, message string) error {
	if err := validateName(skillName); err != nil {
		return err
	}
	if err := s.ensureInit(); err != nil {
		return err
	}
	if strings.TrimSpace(message) == "" {
		message = "Update skill " + skillName
	}
	return s.commitSkill(skillName, message)
}

func (s *Store) commitSkill(skillName, message string) error {
	return s.commitPaths(message, "", []string{skillName})
}

func (s *Store) commitMutation(j mutationJournal, message string) error {
	paths := []string{j.Key}
	if j.Next != "" {
		paths = append(paths, j.Next)
	}
	return s.commitPaths(message, j.OpID, paths)
}

func (s *Store) commitPaths(message, opID string, paths []string) error {
	if _, err := s.git(append([]string{"add", "-f", "-A", "--"}, paths...)...); err != nil {
		return err
	}
	status, err := s.git(append([]string{"status", "--porcelain", "--"}, paths...)...)
	if err != nil {
		return err
	}
	if status == "" {
		if opID != "" {
			return errors.New("journaled operation produced no changes to snapshot")
		}
		return nil
	}
	entries, err := s.git(append([]string{"ls-files", "--stage", "-z", "--"}, paths...)...)
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(entries, "\x00") {
		metadata, path, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(metadata)
		if !ok || len(fields) != 3 || !strings.HasPrefix(fields[0], "100") {
			continue
		}
		hash, err := s.git("hash-object", "--no-filters", "--", path)
		if err != nil {
			return err
		}
		if strings.TrimSpace(hash) != fields[1] {
			return fmt.Errorf("snapshot does not preserve the bytes of %s", path)
		}
	}
	args := []string{"commit", "--only", "-m", message}
	if opID != "" {
		args = append(args, "--trailer", operationTrailer+opID)
	}
	_, err = s.git(append(append(args, "--"), paths...)...)
	return err
}

func (s *Store) History(skillName string) ([]Version, error) {
	return s.HistoryContext(context.Background(), skillName)
}

func (s *Store) HistoryContext(ctx context.Context, skillName string) ([]Version, error) {
	if err := validateName(skillName); err != nil {
		return nil, err
	}
	if ready, err := s.initialized(); err != nil || !ready {
		return []Version{}, err
	}
	history, err := s.gitContext(ctx, "log", "-z", "--format=%H%x00%h%x00%aI%x00%B", "--", skillName)
	if err != nil {
		return nil, err
	}
	versions := []Version{}
	if history == "" {
		return versions, nil
	}
	fields := strings.Split(strings.TrimSuffix(history, "\x00"), "\x00")
	if len(fields)%4 != 0 {
		return nil, errors.New("unexpected git history format")
	}
	for i := 0; i < len(fields); i += 4 {
		date, err := time.Parse(time.RFC3339, fields[i+2])
		if err != nil {
			return nil, err
		}
		message := strings.TrimSpace(fields[i+3])
		if body, trailer, ok := strings.Cut(message, "\n\n"+operationTrailer); ok && len(trailer) == 32 {
			message = body
		}
		versions = append(versions, Version{
			Hash: fields[i], ShortHash: fields[i+1], Date: date, Message: message,
		})
	}
	return versions, nil
}

func (s *Store) revision(hash string) (string, error) {
	return s.revisionContext(context.Background(), hash)
}

func (s *Store) revisionContext(ctx context.Context, hash string) (string, error) {
	if strings.TrimSpace(hash) == "" {
		return "", errors.New("missing skill version")
	}
	revision, err := s.gitContext(ctx, "rev-parse", "--verify", "--end-of-options", hash+"^{commit}")
	return strings.TrimSpace(revision), err
}

func (s *Store) Diff(skillName, hash string) (string, error) {
	return s.DiffContext(context.Background(), skillName, hash)
}

func (s *Store) DiffContext(ctx context.Context, skillName, hash string) (string, error) {
	if err := validateName(skillName); err != nil {
		return "", err
	}
	if ready, err := s.initialized(); err != nil || !ready {
		return "", err
	}
	revision, err := s.revisionContext(ctx, hash)
	if err != nil {
		return "", err
	}
	return s.gitContext(ctx, "show", "--no-ext-diff", "--stat", "-p", revision, "--", skillName)
}

func (s *Store) CheckoutVersion(skillName, hash string) error {
	return s.lock(func() error { return s.checkoutVersion(skillName, hash) })
}

func (s *Store) checkoutVersion(skillName, hash string) error {
	if err := validateName(skillName); err != nil {
		return err
	}
	if ready, err := s.initialized(); err != nil || !ready {
		return errors.Join(err, errors.New("store has no Git history"))
	}
	if err := s.snapshotAttributes(); err != nil {
		return err
	}
	revision, err := s.revision(hash)
	if err != nil {
		return err
	}
	if _, err := s.git("cat-file", "-e", revision+":"+skillName+"/SKILL.md"); err != nil {
		return fmt.Errorf("skill %s not present in version %s: %w", skillName, hash, err)
	}
	short, err := s.git("rev-parse", "--short", revision)
	if err != nil {
		return err
	}
	dirty, err := s.IsDirty(skillName)
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("skill %s has unsaved changes; save a snapshot with u before restoring", skillName)
	}
	if _, err := s.git("restore", "--source="+revision, "--staged", "--worktree", "--", skillName); err != nil {
		_, rollback := s.git("restore", "--source=HEAD", "--staged", "--worktree", "--", skillName)
		return errors.Join(err, rollback)
	}
	if err := s.commitSkill(skillName, "Restore skill "+skillName+" to "+strings.TrimSpace(short)); err != nil {
		_, rollback := s.git("restore", "--source=HEAD", "--staged", "--worktree", "--", skillName)
		return errors.Join(err, rollback)
	}
	return nil
}
