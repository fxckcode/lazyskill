package store

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Values of ParsedSource.Type and Upstream.SourceType.
const (
	SourceGitHub = "github"
	SourceGitLab = "gitlab"
	SourceGit    = "git"
	SourceLocal  = "local"
	// SourceWellKnown is a web address publishing a well-known skills index.
	SourceWellKnown = "well-known"
)

// ParsedSource is a skill source in any of the formats the skills CLI accepts.
type ParsedSource struct {
	Type string
	// Source is "owner/repo" for hosted repositories and the absolute path of a
	// local directory.
	Source string
	// URL is what Git can clone.
	URL string
	// Ref is a branch, tag, or commit named by the source.
	Ref string
	// Subpath is a "/"-separated folder inside the repository.
	Subpath string
	// SkillFilter is the skill named by "owner/repo@skill".
	SkillFilter string
}

var (
	refSuffix       = regexp.MustCompile(`^v?\d+(\.\d+)*(-[0-9A-Za-z.-]+)?$`)
	commitSuffix    = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	repoSegment     = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	transportHelper = regexp.MustCompile(`^[A-Za-z0-9+.-]+::`)
)

const unsupportedSource = "use owner/repo, a Git repository path, HTTPS URL without embedded credentials, or SSH URL"

// ParseSource reads a skill source. It does not contact the network.
func ParseSource(raw string) (ParsedSource, error) {
	switch {
	case strings.TrimSpace(raw) == "" || strings.ContainsAny(raw, "\r\n\x00"):
		return ParsedSource{}, errors.New("missing or invalid skill source")
	case strings.HasPrefix(raw, "-"):
		return ParsedSource{}, fmt.Errorf("skill source %q cannot start with -", raw)
	case transportHelper.MatchString(raw):
		return ParsedSource{}, fmt.Errorf("Git transport helpers are not supported: %q", raw)
	}
	if info, err := os.Stat(raw); err == nil && info.IsDir() {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return ParsedSource{}, err
		}
		return ParsedSource{Type: SourceLocal, Source: abs, URL: abs}, nil
	}
	var parsed ParsedSource
	var err error
	switch {
	case strings.Contains(raw, "://"):
		parsed, err = parseURLSource(raw)
	case strings.HasPrefix(raw, "git@"):
		host, repo, ok := strings.Cut(strings.TrimPrefix(raw, "git@"), ":")
		if !ok || host == "" || strings.HasPrefix(host, "-") {
			return ParsedSource{}, fmt.Errorf("invalid SSH source %q: %s", raw, unsupportedSource)
		}
		parsed, err = sshSource(raw, host, repo)
	case strings.Contains(raw, ":") || strings.ContainsAny(raw[:1], `./\`):
		return ParsedSource{}, fmt.Errorf("local source %q is not a directory: %s", raw, unsupportedSource)
	default:
		parsed, err = parseShorthand(raw)
	}
	if err != nil {
		return ParsedSource{}, err
	}
	if strings.HasPrefix(parsed.Ref, "-") {
		return ParsedSource{}, fmt.Errorf("invalid ref %q", parsed.Ref)
	}
	if parsed.Subpath, err = cleanSubpath(parsed.Subpath); err != nil {
		return ParsedSource{}, err
	}
	return parsed, nil
}

// webSource describes an address that may publish a well-known skills index.
func webSource(raw string, location *url.URL) (ParsedSource, error) {
	_, skill, err := normalizeWellKnownURL(raw)
	if err != nil {
		return ParsedSource{}, err
	}
	host := strings.TrimPrefix(strings.ToLower(location.Hostname()), "www.")
	return ParsedSource{Type: SourceWellKnown, Source: host, URL: raw, SkillFilter: skill}, nil
}

func parseURLSource(raw string) (ParsedSource, error) {
	// Git never clones plain HTTP, which only serves an index of this machine.
	if location, err := url.Parse(raw); err == nil && location.Scheme == "http" && loopbackHost(location.Hostname()) {
		return webSource(raw, location)
	}
	if _, err := gitRemote(raw); err != nil {
		return ParsedSource{}, err
	}
	location, err := url.Parse(raw)
	if err != nil {
		return ParsedSource{}, fmt.Errorf("invalid skill source %q: %w", raw, err)
	}
	if location.Scheme == "ssh" {
		if strings.HasPrefix(location.Hostname(), "-") {
			return ParsedSource{}, fmt.Errorf("invalid SSH host in %q", raw)
		}
		return sshSource(raw, location.Hostname(), location.Path)
	}
	if strings.ContainsAny(location.Path, "\r\n\x00") {
		return ParsedSource{}, errors.New("missing or invalid skill source")
	}
	segments := strings.Split(strings.Trim(location.Path, "/"), "/")
	switch strings.ToLower(location.Host) {
	case "github.com", "www.github.com":
		return githubURL(raw, segments)
	case "gitlab.com":
		return gitlabURL(raw, segments)
	case "raw.githubusercontent.com":
	default:
		// A .git suffix names a repository; any other address is tried as a
		// well-known index first.
		if !strings.HasSuffix(strings.ToLower(strings.TrimRight(location.Path, "/")), ".git") {
			return webSource(raw, location)
		}
	}
	return ParsedSource{Type: SourceGit, Source: repositoryPath(location.Path), URL: raw}, nil
}

func githubURL(raw string, segments []string) (ParsedSource, error) {
	unsupported := fmt.Errorf("unsupported GitHub URL %q: use a repository, /tree/<ref>/<path>, or /blob/<ref>/<path> URL", raw)
	if len(segments) < 2 {
		return ParsedSource{}, unsupported
	}
	parsed, err := githubRepository(segments[0], segments[1])
	if err != nil {
		return ParsedSource{}, err
	}
	rest := segments[2:]
	if len(rest) == 0 {
		return parsed, nil
	}
	if len(rest) < 2 || (rest[0] != "tree" && rest[0] != "blob") {
		return ParsedSource{}, unsupported
	}
	parsed.Ref = rest[1]
	folder := rest[2:]
	if n := len(folder); rest[0] == "blob" && n > 0 && strings.EqualFold(folder[n-1], "SKILL.md") {
		folder = folder[:n-1]
	}
	parsed.Subpath = strings.Join(folder, "/")
	return parsed, nil
}

func githubRepository(owner, repo string) (ParsedSource, error) {
	repo = strings.TrimSuffix(repo, ".git")
	for _, segment := range []string{owner, repo} {
		if !repoSegment.MatchString(segment) || segment == "." || segment == ".." {
			return ParsedSource{}, fmt.Errorf("invalid GitHub repository %q", owner+"/"+repo)
		}
	}
	return ParsedSource{Type: SourceGitHub, Source: owner + "/" + repo, URL: "https://github.com/" + owner + "/" + repo + ".git"}, nil
}

func gitlabURL(raw string, segments []string) (ParsedSource, error) {
	full := strings.Join(segments, "/")
	repo, rest, nested := strings.Cut(full, "/-/")
	repo = strings.TrimSuffix(repo, ".git")
	parts := strings.Split(repo, "/")
	if len(parts) < 2 {
		return ParsedSource{}, fmt.Errorf("unsupported GitLab URL %q", raw)
	}
	for _, segment := range parts {
		if !repoSegment.MatchString(segment) || segment == "." || segment == ".." {
			return ParsedSource{}, fmt.Errorf("invalid GitLab repository %q", repo)
		}
	}
	parsed := ParsedSource{Type: SourceGitLab, Source: repo, URL: "https://gitlab.com/" + repo + ".git"}
	if !nested {
		return parsed, nil
	}
	tree := strings.Split(rest, "/")
	if len(tree) < 2 || tree[0] != "tree" {
		return ParsedSource{}, fmt.Errorf("unsupported GitLab URL %q: use a repository or /-/tree/<ref>/<path> URL", raw)
	}
	parsed.Ref, parsed.Subpath = tree[1], strings.Join(tree[2:], "/")
	return parsed, nil
}

func sshSource(raw, host, repo string) (ParsedSource, error) {
	source := repositoryPath(repo)
	if source == "" {
		return ParsedSource{}, fmt.Errorf("invalid SSH source %q: missing repository path", raw)
	}
	kind := SourceGit
	switch strings.ToLower(host) {
	case "github.com":
		kind = SourceGitHub
	case "gitlab.com":
		kind = SourceGitLab
	}
	return ParsedSource{Type: kind, Source: source, URL: raw}, nil
}

func repositoryPath(value string) string {
	return strings.TrimSuffix(strings.Trim(value, "/"), ".git")
}

// parseShorthand reads owner/repo[/subpath][@ref|@skill][#ref].
func parseShorthand(raw string) (ParsedSource, error) {
	if strings.Contains(raw, `\`) {
		return ParsedSource{}, fmt.Errorf("invalid skill source %q: %s", raw, unsupportedSource)
	}
	rest, ref, _ := strings.Cut(raw, "#")
	rest, suffix, hasSuffix := strings.Cut(rest, "@")
	segments := strings.Split(strings.TrimSuffix(rest, "/"), "/")
	if len(segments) < 2 || (hasSuffix && suffix == "") {
		return ParsedSource{}, fmt.Errorf("invalid skill source %q: %s", raw, unsupportedSource)
	}
	parsed, err := githubRepository(segments[0], segments[1])
	if err != nil {
		return ParsedSource{}, err
	}
	parsed.Ref, parsed.Subpath = ref, strings.Join(segments[2:], "/")
	switch {
	case !hasSuffix:
	case refSuffix.MatchString(suffix) || commitSuffix.MatchString(suffix):
		if ref != "" {
			return ParsedSource{}, fmt.Errorf("skill source %q names two refs", raw)
		}
		parsed.Ref = suffix
	default:
		parsed.SkillFilter = suffix
	}
	return parsed, nil
}

// cleanSubpath normalizes a "/"-separated folder of a repository and rejects
// anything that could leave it or enter Git metadata.
func cleanSubpath(subpath string) (string, error) {
	invalid := fmt.Errorf("invalid repository subpath %q", subpath)
	if subpath == "" {
		return "", nil
	}
	if strings.HasPrefix(subpath, "/") || strings.ContainsAny(subpath, "\\\r\n\x00") {
		return "", invalid
	}
	var kept []string
	for _, segment := range strings.Split(strings.TrimSuffix(subpath, "/"), "/") {
		switch {
		case segment == ".":
		case segment == "" || segment == ".." || strings.EqualFold(segment, ".git"):
			return "", invalid
		default:
			kept = append(kept, segment)
		}
	}
	cleaned := path.Join(kept...)
	if cleaned != "" && !filepath.IsLocal(filepath.FromSlash(cleaned)) {
		return "", invalid
	}
	return cleaned, nil
}
