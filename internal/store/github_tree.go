package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	defaultGitHubAPI  = "https://api.github.com"
	githubAccept      = "application/vnd.github.v3+json"
	githubHTTPTimeout = 10 * time.Second
	githubTreeLimit   = 32 << 20
)

// GitHubTreeEntry is one object of a repository tree.
type GitHubTreeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Mode string `json:"mode"`
}

// GitHubRepoTree is the recursive tree of a repository at a ref.
type GitHubRepoTree struct {
	SHA    string            `json:"sha"`
	Branch string            `json:"branch"`
	Tree   []GitHubTreeEntry `json:"tree"`
}

var ghAPIRunner = runGitHubCLI

// SetGitHubCLIRunner replaces how "gh api" is run and returns a function that
// restores it. It exists so that tests stay offline.
func SetGitHubCLIRunner(run func(ctx context.Context, endpoint string) ([]byte, error)) func() {
	previous := ghAPIRunner
	ghAPIRunner = run
	return func() { ghAPIRunner = previous }
}

func githubAPIBase() string {
	return strings.TrimRight(cmp.Or(os.Getenv("SKILLS_GITHUB_API_URL"), defaultGitHubAPI), "/")
}

func runGitHubCLI(ctx context.Context, endpoint string) ([]byte, error) {
	// gh talks to github.com, which would not be the configured API.
	if githubAPIBase() != defaultGitHubAPI {
		return nil, errors.New("the gh CLI is only used with " + defaultGitHubAPI)
	}
	ctx, cancel := context.WithTimeout(ctx, githubHTTPTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "api", "--hostname", "github.com", "-H", "Accept: "+githubAccept, endpoint)
	output, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil, fmt.Errorf("gh api: %w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return output, err
}

// githubClient fetches repository trees for one batch. It keeps one answer per
// repository and ref, and remembers which access ran out of rate limit.
type githubClient struct {
	anonymousLimited, tokenLimited, cliLimited bool
	trees                                      map[string]githubAnswer
}

type githubAnswer struct {
	tree GitHubRepoTree
	err  error
}

func newGitHubClient() *githubClient {
	return &githubClient{trees: make(map[string]githubAnswer)}
}

// FetchGitHubRepoTree returns the recursive tree of "owner/repo" at ref, or at
// the default branch when ref is empty.
func FetchGitHubRepoTree(ctx context.Context, ownerRepo, ref string) (GitHubRepoTree, error) {
	return newGitHubClient().tree(ctx, ownerRepo, ref)
}

func validOwnerRepo(ownerRepo string) bool {
	parts := strings.Split(ownerRepo, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if !repoSegment.MatchString(part) || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (c *githubClient) tree(ctx context.Context, ownerRepo, ref string) (GitHubRepoTree, error) {
	if !validOwnerRepo(ownerRepo) {
		return GitHubRepoTree{}, fmt.Errorf("invalid GitHub repository %q", ownerRepo)
	}
	ref = strings.TrimPrefix(ref, "refs/heads/")
	key := strings.ToLower(ownerRepo) + "\x00" + ref
	if answer, ok := c.trees[key]; ok {
		return answer.tree, answer.err
	}
	tree, err := c.fetch(ctx, ownerRepo, ref)
	if ctx.Err() == nil {
		c.trees[key] = githubAnswer{tree, err}
	}
	return tree, err
}

type githubAccess int

const (
	githubDone githubAccess = iota
	// githubDenied means other credentials may see the repository.
	githubDenied
	githubLimited
)

// fetch tries anonymous access, then an environment token, then the gh CLI.
// Credentials are only used when GitHub refuses or limits the request.
func (c *githubClient) fetch(ctx context.Context, ownerRepo, ref string) (GitHubRepoTree, error) {
	refs := []string{ref}
	if ref == "" {
		refs = []string{"HEAD", "main", "master"}
	}
	unavailable := func(cause error) (GitHubRepoTree, error) {
		return GitHubRepoTree{}, fmt.Errorf("GitHub tree of %s is unavailable: %w", ownerRepo, cause)
	}
	cause := errors.New("GitHub API rate limit reached")

	if !c.anonymousLimited {
		tree, access, err := c.request(ctx, ownerRepo, refs, "")
		if err == nil {
			return tree, nil
		}
		cause = err
		if access == githubDone {
			return unavailable(cause)
		}
		c.anonymousLimited = c.anonymousLimited || access == githubLimited
	}

	if token := cmp.Or(os.Getenv("GITHUB_TOKEN"), os.Getenv("GH_TOKEN")); token != "" && !c.tokenLimited && trustedForToken(githubAPIBase()) {
		tree, access, err := c.request(ctx, ownerRepo, refs, token)
		if err == nil {
			return tree, nil
		}
		cause = err
		if access == githubDone {
			return unavailable(cause)
		}
		c.tokenLimited = access == githubLimited
	}

	if !c.cliLimited {
		for _, ref := range refs {
			data, err := ghAPIRunner(ctx, treeEndpoint(ownerRepo, ref))
			if err != nil {
				if strings.Contains(strings.ToLower(err.Error()), "rate limit") {
					c.cliLimited = true
				}
				if c.cliLimited || errors.Is(err, exec.ErrNotFound) || ctx.Err() != nil {
					break
				}
				continue
			}
			if tree, err := parseTree(data, ref); err == nil {
				return tree, nil
			}
		}
	}
	return unavailable(cause)
}

func treeEndpoint(ownerRepo, ref string) string {
	return "repos/" + ownerRepo + "/git/trees/" + url.PathEscape(ref) + "?recursive=1"
}

// trustedForToken keeps tokens off plain HTTP, except for a local server.
func trustedForToken(base string) bool {
	location, err := url.Parse(base)
	if err != nil {
		return false
	}
	ip := net.ParseIP(location.Hostname())
	return location.Scheme == "https" || location.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
}

// request asks for the refs in order with one kind of access.
func (c *githubClient) request(ctx context.Context, ownerRepo string, refs []string, token string) (GitHubRepoTree, githubAccess, error) {
	client := &http.Client{Timeout: githubHTTPTimeout}
	var last error
	for _, ref := range refs {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPIBase()+"/"+treeEndpoint(ownerRepo, ref), nil)
		if err != nil {
			return GitHubRepoTree{}, githubDone, err
		}
		if request.URL.User != nil {
			return GitHubRepoTree{}, githubDone, errors.New("the GitHub API URL cannot embed credentials")
		}
		request.Header.Set("Accept", githubAccept)
		request.Header.Set("User-Agent", "lazyskill")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := client.Do(request)
		if err != nil {
			return GitHubRepoTree{}, githubDone, err
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, githubTreeLimit))
		response.Body.Close()
		if err != nil {
			return GitHubRepoTree{}, githubDone, err
		}
		status := response.StatusCode
		last = fmt.Errorf("GitHub API returned %s for ref %q", response.Status, ref)
		switch {
		case status == http.StatusOK:
			tree, err := parseTree(data, ref)
			if err == nil {
				return tree, githubDone, nil
			}
			last = err
		case status == http.StatusTooManyRequests || (status == http.StatusForbidden &&
			(response.Header.Get("X-RateLimit-Remaining") == "0" || response.Header.Get("Retry-After") != "")):
			return GitHubRepoTree{}, githubLimited, last
		case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound:
			return GitHubRepoTree{}, githubDenied, last
		}
	}
	return GitHubRepoTree{}, githubDone, last
}

func parseTree(data []byte, ref string) (GitHubRepoTree, error) {
	var tree GitHubRepoTree
	if err := json.Unmarshal(data, &tree); err != nil {
		return GitHubRepoTree{}, fmt.Errorf("read GitHub tree: %w", err)
	}
	if tree.SHA == "" || tree.Tree == nil {
		return GitHubRepoTree{}, errors.New("read GitHub tree: unexpected response")
	}
	tree.Branch = ref
	return tree, nil
}

// treeFolder returns the "/"-separated folder of a skill path, which may name
// the folder or its SKILL.md.
func treeFolder(skillPath string) string {
	folder := strings.ReplaceAll(skillPath, `\`, "/")
	name := folder[strings.LastIndex(folder, "/")+1:]
	if strings.EqualFold(name, "SKILL.md") {
		folder = folder[:len(folder)-len(name)]
	}
	return strings.Trim(folder, "/")
}

// SkillFolderHashFromTree returns the tree SHA of the folder of a skill. A
// folder that differs only in letter case is used when it is the only one.
func SkillFolderHashFromTree(tree GitHubRepoTree, skillPath string) (string, bool) {
	folder := treeFolder(skillPath)
	if folder == "" {
		return tree.SHA, tree.SHA != ""
	}
	var folded []string
	for _, entry := range tree.Tree {
		if entry.Type != "tree" {
			continue
		}
		if entry.Path == folder {
			return entry.SHA, true
		}
		if strings.EqualFold(entry.Path, folder) {
			folded = append(folded, entry.SHA)
		}
	}
	if len(folded) == 1 {
		return folded[0], true
	}
	return "", false
}

// linksIn reports whether the folder holds a symlink. Its tree SHA then does not
// cover the content the link points to.
func (tree GitHubRepoTree) hasLink(skillPath string) bool {
	prefix := treeFolder(skillPath)
	if prefix != "" {
		prefix += "/"
	}
	for _, entry := range tree.Tree {
		if entry.Mode == "120000" && len(entry.Path) > len(prefix) && strings.EqualFold(entry.Path[:len(prefix)], prefix) {
			return true
		}
	}
	return false
}

// BuildGitHubCompareURL returns the github.com comparison of two full commit
// SHAs, or "" for another host or when the commits are unknown or equal.
func BuildGitHubCompareURL(source, sourceURL, oldCommit, newCommit string) string {
	if !commitSuffix.MatchString(oldCommit) || !commitSuffix.MatchString(newCommit) || strings.EqualFold(oldCommit, newCommit) {
		return ""
	}
	location := cmp.Or(sourceURL, source)
	repository := ""
	if rest, ok := strings.CutPrefix(location, "git@github.com:"); ok {
		repository = rest
	} else if parsed, err := url.Parse(location); err == nil && strings.Contains(location, "://") {
		host := strings.ToLower(parsed.Hostname())
		if (host != "github.com" && host != "www.github.com") || (parsed.Scheme != "https" && parsed.Scheme != "ssh") {
			return ""
		}
		repository = parsed.Path
	} else if sourceURL == "" {
		repository = source
	}
	repository = strings.TrimSuffix(strings.Trim(repository, "/"), ".git")
	if !validOwnerRepo(repository) {
		return ""
	}
	return "https://github.com/" + repository + "/compare/" + oldCommit + "..." + newCommit
}
