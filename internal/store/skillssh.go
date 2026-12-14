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
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

const (
	defaultSkillsAPI    = "https://skills.sh"
	searchTimeout       = 10 * time.Second
	searchResponseLimit = 4 << 20
	// The search API requires every term to match, so a query with few results
	// is retried with each term dropped, as the skills CLI does.
	minExactResults  = 10
	maxFallbackTerms = 6
	maxMergedResults = 25
	maxRemoteText    = 512
)

// ErrInvalidSearch marks a search that cannot be sent as written.
var ErrInvalidSearch = errors.New("invalid skill search")

var searchOwnerPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}$`)

// SearchHit is one skill listed by skills.sh. Its text is safe to print.
type SearchHit struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Source   string `json:"source"`
	Installs int    `json:"installs"`
}

// SearchResult holds the matches of a search. The first ExactCount skills match
// every term of the query.
type SearchResult struct {
	Query      string      `json:"query"`
	Owner      string      `json:"owner,omitempty"`
	ExactCount int         `json:"exact_count"`
	Skills     []SearchHit `json:"skills"`
}

// SearchSkills searches skills.sh, or the server named by SKILLS_API_URL, for
// query, optionally limited to the skills of a GitHub owner. It only reads.
func SearchSkills(ctx context.Context, query, owner string) (SearchResult, error) {
	query = strings.TrimSpace(query)
	result := SearchResult{Query: query, Skills: []SearchHit{}}
	if query == "" {
		return result, fmt.Errorf("%w: missing query", ErrInvalidSearch)
	}
	if owner = strings.ToLower(strings.TrimSpace(owner)); owner != "" && !searchOwnerPattern.MatchString(owner) {
		return result, fmt.Errorf("%w: %q is not a GitHub owner", ErrInvalidSearch, sanitizeRemoteText(owner))
	}
	result.Owner = owner
	base, err := searchAPIBase()
	if err != nil {
		return result, err
	}

	exact, err := fetchSearch(ctx, base, query, owner)
	if err != nil {
		return result, err
	}
	exact = uniqueHits(exact)
	result.ExactCount = len(exact)
	result.Skills = append(result.Skills, exact...)

	var terms []string
	for _, term := range strings.Fields(query) {
		if !slices.Contains(terms, term) {
			terms = append(terms, term)
		}
	}
	if len(exact) >= minExactResults || len(terms) < 2 || len(terms) > maxFallbackTerms {
		return result, nil
	}
	partial := make([][]SearchHit, len(terms))
	var wait sync.WaitGroup
	for dropped := range terms {
		subquery := strings.Join(slices.Delete(slices.Clone(terms), dropped, dropped+1), " ")
		wait.Add(1)
		go func() {
			defer wait.Done()
			// A failed partial search only means fewer suggestions.
			partial[dropped], _ = fetchSearch(ctx, base, subquery, owner)
		}()
	}
	wait.Wait()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.Skills = append(result.Skills, rankPartialHits(exact, partial)...)
	return result, nil
}

// rankPartialHits orders the matches of the partial searches that are not exact
// matches by how many searches found them, their best position, and installs.
func rankPartialHits(exact []SearchHit, lists [][]SearchHit) []SearchHit {
	type candidate struct {
		hit        SearchHit
		hits, rank int
	}
	seen := map[string]bool{}
	for _, hit := range exact {
		seen[hit.key()] = true
	}
	var candidates []*candidate
	byKey := map[string]*candidate{}
	for _, list := range lists {
		for rank, hit := range uniqueHits(list) {
			key := hit.key()
			switch known := byKey[key]; {
			case seen[key]:
			case known != nil:
				known.hits++
				known.rank = min(known.rank, rank)
			default:
				byKey[key] = &candidate{hit: hit, hits: 1, rank: rank}
				candidates = append(candidates, byKey[key])
			}
		}
	}
	slices.SortStableFunc(candidates, func(a, b *candidate) int {
		return cmp.Or(cmp.Compare(b.hits, a.hits), cmp.Compare(a.rank, b.rank), cmp.Compare(b.hit.Installs, a.hit.Installs))
	})
	limit := max(0, maxMergedResults-len(exact))
	merged := make([]SearchHit, 0, min(limit, len(candidates)))
	for _, candidate := range candidates[:min(limit, len(candidates))] {
		merged = append(merged, candidate.hit)
	}
	return merged
}

func (h SearchHit) key() string {
	return cmp.Or(h.ID, h.Source+"/"+h.Name)
}

func uniqueHits(hits []SearchHit) []SearchHit {
	seen := map[string]bool{}
	var unique []SearchHit
	for _, hit := range hits {
		if key := hit.key(); !seen[key] {
			seen[key] = true
			unique = append(unique, hit)
		}
	}
	return unique
}

// searchAPIBase returns the search server, refusing an override that would send
// queries over an unprotected or ambiguous connection.
func searchAPIBase() (string, error) {
	raw := os.Getenv("SKILLS_API_URL")
	if raw == "" {
		return defaultSkillsAPI, nil
	}
	location, err := url.Parse(raw)
	if err != nil || strings.ContainsFunc(raw, unicode.IsControl) || location.Host == "" || location.User != nil ||
		location.RawQuery != "" || location.ForceQuery || location.Fragment != "" || !secureURL(location) {
		return "", errors.New("invalid SKILLS_API_URL: use an HTTPS URL, or HTTP on localhost, without credentials, query, or fragment")
	}
	return strings.TrimRight(raw, "/"), nil
}

// secureURL reports an HTTPS URL, or a plain HTTP URL of this machine.
func secureURL(location *url.URL) bool {
	switch location.Scheme {
	case "https":
		return true
	case "http":
		return loopbackHost(location.Hostname())
	}
	return false
}

func loopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
}

func fetchSearch(ctx context.Context, base, query, owner string) ([]SearchHit, error) {
	parameters := url.Values{"q": {query}}
	if owner != "" {
		parameters.Set("owner", owner)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/search?"+parameters.Encode(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "lazyskill")
	client := &http.Client{Timeout: searchTimeout, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !secureURL(next.URL) {
			return errors.New("refused redirect")
		}
		return nil
	}}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("search skills: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search skills: server returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, searchResponseLimit+1))
	if err != nil {
		return nil, fmt.Errorf("search skills: %w", err)
	}
	if len(data) > searchResponseLimit {
		return nil, errors.New("search skills: response is too large")
	}
	var payload struct {
		Skills []SearchHit `json:"skills"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.Skills == nil {
		return nil, errors.New("search skills: unexpected response")
	}
	for i := range payload.Skills {
		hit := &payload.Skills[i]
		hit.ID, hit.Name, hit.Source = sanitizeRemoteText(hit.ID), sanitizeRemoteText(hit.Name), sanitizeRemoteText(hit.Source)
		hit.Installs = max(0, hit.Installs)
	}
	return payload.Skills, nil
}

// sanitizeRemoteText turns text from a remote server into one printable line,
// without terminal sequences, control characters, or invisible format characters.
func sanitizeRemoteText(text string) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, ansi.Strip(text))
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > maxRemoteText {
		text = string(runes[:maxRemoteText])
	}
	return text
}
