package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type Store struct {
	Path string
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
	cmd := exec.Command("git", append([]string{"--literal-pathspecs", "-C", s.Path}, args...)...)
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
	if err := os.MkdirAll(s.Path, 0700); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(s.Path, ".git")); errors.Is(err, os.ErrNotExist) {
		if _, err := s.git("init"); err != nil {
			return err
		}
	} else if err != nil {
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

func validateName(name string) error {
	if !filepath.IsLocal(name) || filepath.Base(name) != name ||
		name == "." || strings.TrimSpace(name) == "" || strings.EqualFold(name, ".git") ||
		strings.ContainsAny(name, "\\\x00") {
		return fmt.Errorf("invalid skill name %q", name)
	}
	return nil
}

func (s *Store) ImportSkill(name, sourcePath string, replaceWithSymlink bool) error {
	if err := validateName(name); err != nil {
		return err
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
	if err := s.EnsureInit(); err != nil {
		return err
	}
	root, err := resolvedAbs(s.Path)
	if err != nil {
		return err
	}
	destination := filepath.Join(root, name)
	if source == destination {
		return s.UpdateSkill(name, "Update skill "+name)
	}
	if containsPath(source, root) || containsPath(root, source) {
		return fmt.Errorf("source overlaps the skill store: %s", source)
	}

	msg := "Import skill " + name
	hasDestination := false
	if existing, err := os.Lstat(destination); err == nil {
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
		err = copyTree(source, staged)
	} else {
		err = copyFile(source, filepath.Join(staged, "SKILL.md"), info.Mode())
		if err == nil {
			err = os.Chmod(staged, 0755)
		}
	}
	if err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if hasDestination {
		if err := os.Rename(destination, backup); err != nil {
			os.RemoveAll(tmp)
			return err
		}
	}
	if err := os.Rename(staged, destination); err != nil {
		if hasDestination {
			if restoreErr := os.Rename(backup, destination); restoreErr != nil {
				return errors.Join(err, fmt.Errorf("restore previous skill from %s: %w", backup, restoreErr))
			}
		}
		os.RemoveAll(tmp)
		return err
	}
	if err := s.commitSkill(name, msg); err != nil {
		return fmt.Errorf("commit imported skill (working copy at %s): %w", destination, err)
	}
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if replaceWithSymlink {
		target := destination
		if !info.IsDir() {
			target = filepath.Join(destination, "SKILL.md")
		}
		return replaceSource(sourcePath, target)
	}
	return nil
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolvedAbs(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func copyTree(source, target string) error {
	type directory struct {
		path string
		mode fs.FileMode
	}
	var dirs []directory
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path != source && strings.EqualFold(entry.Name(), ".git") {
			return fmt.Errorf("source skill contains Git metadata: %s", path)
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(target, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != source {
				if err := os.Mkdir(dest, 0700); err != nil {
					return err
				}
			}
			dirs = append(dirs, directory{dest, info.Mode().Perm()})
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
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
		return copyFile(path, dest, info.Mode())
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

func copyFile(source, target string, mode fs.FileMode) error {
	from, err := os.Open(source)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(to, from)
	return errors.Join(err, to.Close())
}

func replaceSource(source, destination string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(source), ".lazyskill-")
	if err != nil {
		return err
	}
	link, backup := filepath.Join(tmp, "link"), filepath.Join(tmp, "backup")
	if err := os.Symlink(destination, link); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(source, backup); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(link, source); err != nil {
		if restoreErr := os.Rename(backup, source); restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore source from %s: %w", backup, restoreErr))
		}
		os.RemoveAll(tmp)
		return err
	}
	return os.RemoveAll(tmp)
}

func (s *Store) ShareToAgent(skillName, targetDir string) error {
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
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		return err
	}
	target := filepath.Join(targetDir, skillName)
	if err := os.Symlink(source, target); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
			resolvedTarget, targetErr := resolvedAbs(target)
			resolvedSource, sourceErr := resolvedAbs(source)
			if targetErr == nil && sourceErr == nil && resolvedTarget == resolvedSource {
				return nil
			}
		}
		return fmt.Errorf("cannot share skill: %s already exists and is not linked to %s", target, source)
	}
	return nil
}

func (s *Store) UnshareFromAgent(skillName, targetDir string) error {
	if err := validateName(skillName); err != nil {
		return err
	}
	if targetDir == "" {
		return errors.New("missing agent skills directory")
	}
	target := filepath.Join(targetDir, skillName)
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("cannot unshare skill: %s is not a symlink", target)
	}
	return os.Remove(target)
}

func (s *Store) UpdateSkill(skillName, message string) error {
	if err := validateName(skillName); err != nil {
		return err
	}
	if err := s.EnsureInit(); err != nil {
		return err
	}
	if strings.TrimSpace(message) == "" {
		message = "Update skill " + skillName
	}
	return s.commitSkill(skillName, message)
}

func (s *Store) commitSkill(skillName, message string) error {
	if _, err := s.git("add", "-f", "-A", "--", skillName); err != nil {
		return err
	}
	status, err := s.git("status", "--porcelain", "--", skillName)
	if err != nil || status == "" {
		return err
	}
	_, err = s.git("commit", "--only", "-m", message, "--", skillName)
	return err
}

func (s *Store) History(skillName string) ([]Version, error) {
	if err := validateName(skillName); err != nil {
		return nil, err
	}
	if err := s.EnsureInit(); err != nil {
		return nil, err
	}
	history, err := s.git("log", "-z", "--format=%H%x00%h%x00%aI%x00%B", "--", skillName)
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
		versions = append(versions, Version{
			Hash: fields[i], ShortHash: fields[i+1], Date: date, Message: strings.TrimSpace(fields[i+3]),
		})
	}
	return versions, nil
}

func (s *Store) revision(hash string) (string, error) {
	if strings.TrimSpace(hash) == "" {
		return "", errors.New("missing skill version")
	}
	revision, err := s.git("rev-parse", "--verify", "--end-of-options", hash+"^{commit}")
	return strings.TrimSpace(revision), err
}

func (s *Store) Diff(skillName, hash string) (string, error) {
	if err := validateName(skillName); err != nil {
		return "", err
	}
	revision, err := s.revision(hash)
	if err != nil {
		return "", err
	}
	return s.git("show", "--no-ext-diff", "--stat", "-p", revision, "--", skillName)
}

func (s *Store) CheckoutVersion(skillName, hash string) error {
	if err := validateName(skillName); err != nil {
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
	status, err := s.git("status", "--porcelain", "--untracked-files=all", "--ignored=matching", "--", skillName)
	if err != nil {
		return err
	}
	if status != "" {
		return fmt.Errorf("skill %s has unsaved changes; save a snapshot with u before restoring", skillName)
	}
	if _, err := s.git("restore", "--source="+revision, "--staged", "--worktree", "--", skillName); err != nil {
		return err
	}
	return s.commitSkill(skillName, "Restore skill "+skillName+" to "+strings.TrimSpace(short))
}
