package store

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fxckcode/lazyskill/internal/agents"
	"github.com/fxckcode/lazyskill/internal/skillslock"
)

// searchStub serves /api/search, answering each query with its hits.
type searchStub struct {
	mu      sync.Mutex
	queries []string
}

func newSearchStub(t *testing.T, replies map[string][]SearchHit) *searchStub {
	t.Helper()
	stub := &searchStub{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/search" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		query := r.URL.Query().Get("q")
		if owner := r.URL.Query().Get("owner"); owner != "" {
			query = owner + ": " + query
		}
		stub.mu.Lock()
		stub.queries = append(stub.queries, query)
		stub.mu.Unlock()
		hits, ok := replies[query]
		if !ok {
			hits = []SearchHit{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"skills": hits})
	}))
	t.Cleanup(server.Close)
	t.Setenv("SKILLS_API_URL", server.URL+"/")
	return stub
}

func (s *searchStub) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(slices.Values(s.queries))
}

func hits(installs int, ids ...string) []SearchHit {
	var result []SearchHit
	for _, id := range ids {
		result = append(result, SearchHit{ID: id, Name: id, Source: "own/repo", Installs: installs})
	}
	return result
}

func hitIDs(result SearchResult) []string {
	var ids []string
	for _, hit := range result.Skills {
		ids = append(ids, hit.ID)
	}
	return ids
}

func TestSearchSkillsExactAndFallback(t *testing.T) {
	t.Run("enough exact hits", func(t *testing.T) {
		var ids []string
		for i := range 10 {
			ids = append(ids, fmt.Sprintf("s%d", i))
		}
		stub := newSearchStub(t, map[string][]SearchHit{"react testing": hits(1, ids...)})
		result, err := SearchSkills(context.Background(), "  react testing ", "")
		if err != nil || result.ExactCount != 10 || !slices.Equal(hitIDs(result), ids) {
			t.Fatalf("result = %+v, %v", result, err)
		}
		if got := stub.seen(); !slices.Equal(got, []string{"react testing"}) {
			t.Fatalf("queries = %q", got)
		}
	})
	t.Run("dropped terms rank by hits, position, installs", func(t *testing.T) {
		replies := map[string][]SearchHit{
			"a b c": hits(1, "exact", "exact"),
			// Queries with one term dropped.
			"b c": append(hits(1, "exact", "late"), hits(1, "twice")...),
			"a c": append(hits(5, "first-small"), hits(1, "twice")...),
			"a b": hits(9, "first-big"),
		}
		stub := newSearchStub(t, replies)
		result, err := SearchSkills(context.Background(), "a b c", "")
		if err != nil || result.ExactCount != 1 || !slices.Equal(hitIDs(result), []string{"exact", "twice", "first-big", "first-small", "late"}) {
			t.Fatalf("result = %q, %v", hitIDs(result), err)
		}
		if got := stub.seen(); !slices.Equal(got, []string{"a b", "a b c", "a c", "b c"}) {
			t.Fatalf("queries = %q", got)
		}
	})
	t.Run("capped at 25", func(t *testing.T) {
		var many []string
		for i := range 40 {
			many = append(many, fmt.Sprintf("p%02d", i))
		}
		newSearchStub(t, map[string][]SearchHit{"x y": hits(1, "exact"), "x": hits(1, many...)})
		result, err := SearchSkills(context.Background(), "x y", "")
		if err != nil || len(result.Skills) != 25 || result.Skills[0].ID != "exact" {
			t.Fatalf("len = %d, %v", len(result.Skills), err)
		}
	})
	for name, query := range map[string]string{"one term": "react", "repeated term": "go go", "seven terms": "a b c d e f g"} {
		t.Run("no fallback for "+name, func(t *testing.T) {
			stub := newSearchStub(t, nil)
			result, err := SearchSkills(context.Background(), query, "")
			if err != nil || len(result.Skills) != 0 || len(stub.seen()) != 1 {
				t.Fatalf("result = %+v, %v, queries %q", result, err, stub.seen())
			}
		})
	}
	t.Run("owner", func(t *testing.T) {
		stub := newSearchStub(t, map[string][]SearchHit{"own: react": hits(1, "a")})
		result, err := SearchSkills(context.Background(), "react", " Own ")
		if err != nil || result.Owner != "own" || len(result.Skills) != 1 || !slices.Equal(stub.seen(), []string{"own: react"}) {
			t.Fatalf("result = %+v, %v, queries %q", result, err, stub.seen())
		}
	})
}

func TestSearchSkillsSanitizesRemoteText(t *testing.T) {
	newSearchStub(t, map[string][]SearchHit{"x": {{
		ID: "a\x1b]0;title\x07b", Name: "\x1b[31mred\x1b[0m\r\nline\u202e", Source: "own\x00/\trepo", Installs: -3,
	}}})
	result, err := SearchSkills(context.Background(), "x", "")
	want := SearchHit{ID: "ab", Name: "red line", Source: "own/ repo"}
	if err != nil || len(result.Skills) != 1 || result.Skills[0] != want {
		t.Fatalf("hit = %+q, %v", result.Skills, err)
	}
}

func TestSearchSkillsErrors(t *testing.T) {
	stub := newSearchStub(t, nil)
	for name, call := range map[string][2]string{"empty query": {"  ", ""}, "bad owner": {"x", "not/an owner"}} {
		if _, err := SearchSkills(context.Background(), call[0], call[1]); !errors.Is(err, ErrInvalidSearch) {
			t.Errorf("%s = %v", name, err)
		}
	}
	if len(stub.seen()) != 0 {
		t.Fatalf("queries = %q", stub.seen())
	}
	for _, base := range []string{"http://example.com", "ftp://localhost", "https://user:pass@example.com", "https://example.com?x=1", "https://example.com#f", "nonsense", "://"} {
		t.Setenv("SKILLS_API_URL", base)
		if _, err := SearchSkills(context.Background(), "x", ""); err == nil || !strings.Contains(err.Error(), "SKILLS_API_URL") {
			t.Errorf("%q = %v", base, err)
		}
	}
	for name, handler := range map[string]http.HandlerFunc{
		"server error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) },
		"not json":     func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"no skills":    func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) },
		"insecure redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://example.com/api/search", http.StatusFound)
		},
	} {
		server := httptest.NewServer(handler)
		t.Setenv("SKILLS_API_URL", server.URL)
		if _, err := SearchSkills(context.Background(), "x", ""); err == nil {
			t.Errorf("%s: no error", name)
		}
		server.Close()
	}
}

// webStub serves fixed files and records the requested paths.
type webStub struct {
	mu    sync.Mutex
	files map[string][]byte
	calls []string
	URL   string
}

func newWebStub(t *testing.T) *webStub {
	t.Helper()
	stub := &webStub{files: map[string][]byte{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		stub.calls = append(stub.calls, r.URL.Path)
		data, ok := stub.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(server.Close)
	stub.URL = server.URL
	return stub
}

func (s *webStub) set(path string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path] = data
}

func (s *webStub) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// legacy publishes a 0.1.0 index of one skill per name beneath scope.
func (s *webStub) legacy(scope string, skills map[string]map[string]string) {
	var entries []map[string]any
	for name, files := range skills {
		var names []string
		for file, content := range files {
			names = append(names, file)
			s.set(scope+"/.well-known/agent-skills/"+name+"/"+file, []byte(content))
		}
		slices.Sort(names)
		entries = append(entries, map[string]any{"name": name, "description": name + " skill", "files": names})
	}
	data, _ := json.Marshal(map[string]any{"skills": entries})
	s.set(scope+"/.well-known/agent-skills/index.json", data)
}

type published struct {
	name, kind, url string
	data            []byte
	digest          string
}

// current publishes a 0.2.0 index of the artifacts.
func (s *webStub) current(scope string, artifacts ...published) {
	var entries []map[string]any
	for _, artifact := range artifacts {
		s.set(scope+"/.well-known/agent-skills/"+artifact.url, artifact.data)
		entries = append(entries, map[string]any{
			"name": artifact.name, "description": artifact.name + " skill", "type": artifact.kind,
			"url": artifact.url, "digest": cmpDigest(artifact.digest, artifact.data),
		})
	}
	data, _ := json.Marshal(map[string]any{"$schema": wellKnownSchema, "skills": entries})
	s.set(scope+"/.well-known/agent-skills/index.json", data)
}

func cmpDigest(digest string, data []byte) string {
	if digest != "" {
		return digest
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

type archiveEntry struct {
	name, body string
	link       bool
}

func tarGz(t *testing.T, entries ...archiveEntry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	compressed := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(compressed)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Mode: 0644, Size: int64(len(entry.body)), Typeflag: tar.TypeReg}
		if entry.link {
			header.Typeflag, header.Linkname, header.Size = tar.TypeSymlink, entry.body, 0
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if !entry.link {
			if _, err := writer.Write([]byte(entry.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(writer.Close(), compressed.Close()); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func zipped(t *testing.T, entries ...archiveEntry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		header.SetMode(0644)
		if entry.link {
			header.SetMode(os.ModeSymlink | 0777)
		}
		file, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func newStore(t *testing.T) *Store {
	t.Helper()
	return New(filepath.Join(t.TempDir(), "s"))
}

func TestInstallWellKnownFormats(t *testing.T) {
	doc := skillDoc("alpha", "web")
	for name, publish := range map[string]func(*webStub){
		"0.1.0 files": func(web *webStub) {
			web.legacy("", map[string]map[string]string{"alpha": {"SKILL.md": doc, "docs/a b.md": "extra\n"}})
		},
		"0.2.0 skill-md": func(web *webStub) {
			web.current("", published{name: "alpha", kind: "skill-md", url: "alpha/SKILL.md", data: []byte(doc)})
		},
		"0.2.0 tar.gz": func(web *webStub) {
			web.current("", published{name: "alpha", kind: "archive", url: "alpha.tar.gz",
				data: tarGz(t, archiveEntry{name: "./SKILL.md", body: doc}, archiveEntry{name: "docs/a b.md", body: "extra\n"})})
		},
		"0.2.0 zip": func(web *webStub) {
			web.current("", published{name: "alpha", kind: "archive", url: "alpha.zip",
				data: zipped(t, archiveEntry{name: "SKILL.md", body: doc}, archiveEntry{name: "docs/a b.md", body: "extra\n"})})
		},
	} {
		t.Run(name, func(t *testing.T) {
			web := newWebStub(t)
			publish(web)
			s := newStore(t)
			result, err := s.InstallFromSource(web.URL, InstallOptions{})
			if err != nil || result.Key != "alpha" {
				t.Fatalf("install = %+v, %v", result, err)
			}
			assertContent(t, filepath.Join(s.Path, "alpha", "SKILL.md"), doc)
			if name != "0.2.0 skill-md" {
				assertContent(t, filepath.Join(s.Path, "alpha", "docs", "a b.md"), "extra\n")
			}
			source := readSource(t, s, "alpha")
			if source.SourceType != SourceWellKnown || source.Source != "127.0.0.1" || source.URL != web.URL ||
				!strings.HasPrefix(source.WellKnownDigest, "sha256:") || source.ComputedHash == "" || source.Commit != "" {
				t.Fatalf("source = %+v", source)
			}
			check, err := s.CheckUpstream("alpha")
			if err != nil || check.State != CheckUpToDate {
				t.Fatalf("check = %+v, %v", check, err)
			}
		})
	}
}

func TestLegacyDigestMatchesSkillsCLI(t *testing.T) {
	web := newWebStub(t)
	web.legacy("", map[string]map[string]string{"alpha": {"SKILL.md": "# hi\n", "b.md": "b\n"}})
	s := newStore(t)
	if _, err := s.InstallFromSource(web.URL, InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("SKILL.md\x00# hi\n\x00b.md\x00b\n\x00"))
	if got := readSource(t, s, "alpha").WellKnownDigest; got != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("digest = %s", got)
	}
}

func TestWellKnownRejectsUnsafeContent(t *testing.T) {
	doc := archiveEntry{name: "SKILL.md", body: skillDoc("alpha", "x")}
	artifact := func(url string, data []byte) func(*webStub) {
		return func(web *webStub) {
			web.current("", published{name: "alpha", kind: "archive", url: url, data: data})
		}
	}
	for name, tt := range map[string]struct {
		publish func(*webStub)
		want    string
	}{
		"digest mismatch": {func(web *webStub) {
			web.current("", published{name: "alpha", kind: "skill-md", url: "a.md", data: []byte("x"), digest: "sha256:" + strings.Repeat("0", 64)})
		}, "digest mismatch"},
		"tar traversal":    {artifact("a.tar.gz", tarGz(t, doc, archiveEntry{name: "../evil", body: "x"})), "unsafe file path"},
		"tar absolute":     {artifact("a.tar.gz", tarGz(t, doc, archiveEntry{name: "/evil", body: "x"})), "unsafe file path"},
		"tar drive letter": {artifact("a.tar.gz", tarGz(t, doc, archiveEntry{name: "C:/evil", body: "x"})), "unsafe file path"},
		"tar backslash":    {artifact("a.tar.gz", tarGz(t, doc, archiveEntry{name: `..\evil`, body: "x"})), "unsafe file path"},
		"tar git metadata": {artifact("a.tar.gz", tarGz(t, doc, archiveEntry{name: ".git/config", body: "x"})), "unsafe file path"},
		"tar symlink":      {artifact("a.tar.gz", tarGz(t, doc, archiveEntry{name: "l", body: "/etc", link: true})), "link or special file"},
		"zip traversal":    {artifact("a.zip", zipped(t, doc, archiveEntry{name: "a/../../evil", body: "x"})), "unsafe file path"},
		"zip symlink":      {artifact("a.zip", zipped(t, doc, archiveEntry{name: "l", body: "/etc", link: true})), "link or special file"},
		"duplicate":        {artifact("a.zip", zipped(t, doc, archiveEntry{name: "skill.MD", body: "x"})), "duplicate file"},
		"no manifest":      {artifact("a.zip", zipped(t, archiveEntry{name: "nested/SKILL.md", body: "x"})), "no SKILL.md"},
		"not an archive":   {artifact("a.bin", []byte("plain")), "unsupported archive"},
		"file too large":   {artifact("a.zip", zipped(t, doc, archiveEntry{name: "big", body: strings.Repeat("a", 600)})), "larger than"},
		"total too large":  {artifact("a.tar.gz", tarGz(t, doc, archiveEntry{name: "a", body: strings.Repeat("a", 500)}, archiveEntry{name: "b", body: strings.Repeat("b", 500)})), "larger than"},
		"too many entries": {artifact("a.tar.gz", tarGz(t, doc, archiveEntry{name: "1"}, archiveEntry{name: "2"}, archiveEntry{name: "3"}, archiveEntry{name: "4"})), "more than 4"},
		"legacy traversal": {func(web *webStub) {
			web.set("/.well-known/agent-skills/index.json", []byte(`{"skills":[{"name":"alpha","description":"d","files":["SKILL.md","../x"]}]}`))
		}, "invalid skill entry"},
		"unknown schema": {func(web *webStub) {
			web.set("/.well-known/agent-skills/index.json", []byte(`{"$schema":"https://example.com/9","skills":[]}`))
		}, "unsupported index schema"},
		"no digest": {func(web *webStub) {
			web.set("/.well-known/agent-skills/index.json", []byte(`{"$schema":"`+wellKnownSchema+`","skills":[{"name":"alpha","description":"d","type":"skill-md","url":"a.md"}]}`))
		}, "no usable skills"},
		"remote http artifact": {func(web *webStub) {
			web.set("/.well-known/agent-skills/index.json", []byte(`{"$schema":"`+wellKnownSchema+`","skills":[{"name":"alpha","description":"d","type":"skill-md","url":"http://example.com/a.md","digest":"sha256:`+strings.Repeat("0", 64)+`"}]}`))
		}, "no usable skills"},
	} {
		t.Run(name, func(t *testing.T) {
			previous := wellKnownLimits
			t.Cleanup(func() { wellKnownLimits = previous })
			wellKnownLimits.file, wellKnownLimits.total, wellKnownLimits.files = 550, 900, 4
			web := newWebStub(t)
			tt.publish(web)
			s := newStore(t)
			if _, err := s.InstallFromSource(web.URL, InstallOptions{}); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("install = %v, want %q", err, tt.want)
			}
			if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("store written: %v", err)
			}
		})
	}
}

func TestWellKnownScopeNeverWidensToRoot(t *testing.T) {
	web := newWebStub(t)
	web.legacy("", map[string]map[string]string{"root-skill": {"SKILL.md": "root\n"}})
	_, err := DiscoverSourceSkills(context.Background(), web.URL+"/team/docs/", DiscoverOptions{})
	if !errors.Is(err, ErrNoWellKnownIndex) {
		t.Fatalf("scoped discovery = %v", err)
	}
	want := []string{"/team/docs/.well-known/agent-skills/index.json", "/team/docs/.well-known/skills/index.json"}
	if got := web.seen(); !slices.Equal(got, want) {
		t.Fatalf("calls = %q", got)
	}

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/team/") {
			http.Redirect(w, r, "/.well-known/agent-skills/index.json", http.StatusFound)
			return
		}
		t.Errorf("followed a redirect to %s", r.URL.Path)
	}))
	defer redirect.Close()
	if _, err := DiscoverSourceSkills(context.Background(), redirect.URL+"/team", DiscoverOptions{}); !errors.Is(err, ErrNoWellKnownIndex) {
		t.Fatalf("redirected discovery = %v", err)
	}

	web.legacy("/team", map[string]map[string]string{"alpha": {"SKILL.md": "a\n"}, "beta": {"SKILL.md": "b\n"}})
	listing, err := DiscoverSourceSkills(context.Background(), web.URL+"/team/.well-known/agent-skills/beta", DiscoverOptions{})
	if err != nil || listing.Type != SourceWellKnown || listing.URL != web.URL+"/team" ||
		len(listing.Skills) != 1 || listing.Skills[0].Name != "beta" || listing.Skills[0].Description != "beta skill" {
		t.Fatalf("listing = %+v, %v", listing, err)
	}
}

func TestWellKnownFallsBackToTheLegacyPath(t *testing.T) {
	web := newWebStub(t)
	web.set("/.well-known/skills/index.json", []byte(`{"skills":[{"name":"alpha","description":"d","files":["SKILL.md"]}]}`))
	listing, err := DiscoverSourceSkills(context.Background(), web.URL, DiscoverOptions{})
	if err != nil || len(listing.Skills) != 1 {
		t.Fatalf("listing = %+v, %v", listing, err)
	}
}

func TestParseWellKnownSource(t *testing.T) {
	for raw, want := range map[string]ParsedSource{
		"https://www.example.com/team": {Type: SourceWellKnown, Source: "example.com", URL: "https://www.example.com/team"},
		"http://localhost:8080":        {Type: SourceWellKnown, Source: "localhost", URL: "http://localhost:8080"},
		"http://127.0.0.1/a":           {Type: SourceWellKnown, Source: "127.0.0.1", URL: "http://127.0.0.1/a"},
		"https://example.com/a/b.git":  {Type: SourceGit, Source: "a/b", URL: "https://example.com/a/b.git"},
		"https://example.com/.well-known/agent-skills/x": {
			Type: SourceWellKnown, Source: "example.com", URL: "https://example.com/.well-known/agent-skills/x", SkillFilter: "x"},
	} {
		if got, err := ParseSource(raw); err != nil || got != want {
			t.Errorf("ParseSource(%q) = %+v, %v; want %+v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"http://example.com", "http://example.com/a.git", "https://example.com/a/%2e%2e/b", "http://localhost/?q=1"} {
		if got, err := ParseSource(raw); err == nil {
			t.Errorf("ParseSource(%q) accepted %+v", raw, got)
		}
	}
}

func TestUpdateStoredWellKnownSkill(t *testing.T) {
	web := newWebStub(t)
	publish := func(body string) {
		web.current("", published{name: "alpha", kind: "skill-md", url: "alpha.md", data: []byte(skillDoc("alpha", body))})
	}
	publish("one")
	s := newStore(t)
	if _, err := s.InstallFromSource(web.URL, InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	before := readSource(t, s, "alpha")
	result, err := s.UpdateFromUpstreamResult("alpha")
	if err != nil || result.Outcome != UpstreamUpToDate {
		t.Fatalf("unchanged = %+v, %v", result, err)
	}

	publish("two")
	check, err := s.CheckUpstream("alpha")
	if err != nil || check.State != CheckUpdateAvailable || check.CurrentFolderHash != before.WellKnownDigest || check.RemoteFolderHash == before.WellKnownDigest {
		t.Fatalf("check = %+v, %v", check, err)
	}
	result, err = s.UpdateFromUpstreamResult("alpha")
	if err != nil || result.Outcome != UpstreamUpdated {
		t.Fatalf("update = %+v, %v", result, err)
	}
	assertContent(t, filepath.Join(s.Path, "alpha", "SKILL.md"), skillDoc("alpha", "two"))
	if after := readSource(t, s, "alpha"); after.WellKnownDigest != check.RemoteFolderHash {
		t.Fatalf("source = %+v", after)
	}

	writeFile(t, filepath.Join(s.Path, "alpha", "SKILL.md"), skillDoc("alpha", "mine"))
	publish("three")
	if _, err := s.UpdateFromUpstreamResult("alpha"); !errors.Is(err, ErrSkillDirty) {
		t.Fatalf("unsaved edit = %v", err)
	}
	if err := s.UpdateSkill("alpha", "mine"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateFromUpstreamResult("alpha"); !errors.Is(err, ErrUpstreamConflict) {
		t.Fatalf("saved edit = %v", err)
	}
	assertContent(t, filepath.Join(s.Path, "alpha", "SKILL.md"), skillDoc("alpha", "mine"))
}

func TestCheckAndUpdateLockedWellKnownSkill(t *testing.T) {
	for _, version := range []string{"0.1.0", "0.2.0"} {
		for _, scope := range []string{agents.Project, agents.Global} {
			t.Run(version+" "+scope, func(t *testing.T) {
				t.Setenv("XDG_STATE_HOME", "")
				web := newWebStub(t)
				publish := func(body string) {
					doc := skillDoc("alpha", body)
					if version == "0.1.0" {
						web.legacy("/team", map[string]map[string]string{"alpha": {"SKILL.md": doc}})
					} else {
						web.current("/team", published{name: "alpha", kind: "skill-md", url: "alpha.md", data: []byte(doc)})
					}
				}
				publish("one")
				home, project := t.TempDir(), t.TempDir()
				results, err := InstallToSkillsLock(context.Background(), web.URL+"/team", SkillsInstallOptions{
					Home: home, Project: project, Scope: scope, Agents: []string{"agents"},
				})
				if err != nil || len(results) != 1 {
					t.Fatalf("install = %+v, %v", results, err)
				}
				recorded := func() (digest, base, hash string) {
					if scope == agents.Project {
						lock, err := skillslock.ReadLocalLock(project)
						if err != nil {
							t.Fatal(err)
						}
						entry := lock.Skills["alpha"]
						return entry.WellKnownDigest, entry.SourceURL, entry.ComputedHash
					}
					lock, err := skillslock.ReadGlobalLock(home)
					if err != nil {
						t.Fatal(err)
					}
					entry := lock.Skills["alpha"]
					return entry.WellKnownDigest, entry.SourceBaseURL, entry.SkillFolderHash
				}
				digest, base, hash := recorded()
				if base != web.URL+"/team" || digest == "" || (scope == agents.Project) != (hash != "") {
					t.Fatalf("entry = %q %q %q", digest, base, hash)
				}
				check := func(want UpstreamCheckState) {
					t.Helper()
					got, err := CheckLockedSkill(context.Background(), home, project, scope, "alpha")
					if err != nil || got.State != want {
						t.Fatalf("check = %+v, %v; want %s", got, err, want)
					}
				}
				check(CheckUpToDate)
				publish("two")
				check(CheckUpdateAvailable)
				update, err := UpdateLockedSkill(home, project, scope, "alpha", false)
				if err != nil || update.Outcome != UpstreamUpdated {
					t.Fatalf("update = %+v, %v", update, err)
				}
				assertContent(t, filepath.Join(results[0].Path, "SKILL.md"), skillDoc("alpha", "two"))
				if after, _, _ := recorded(); after == digest {
					t.Fatal("digest not recorded")
				}
				check(CheckUpToDate)
				update, err = UpdateLockedSkill(home, project, scope, "alpha", false)
				if err != nil || update.Outcome != UpstreamUpToDate {
					t.Fatalf("repeat = %+v, %v", update, err)
				}
				if scope == agents.Project {
					writeFile(t, filepath.Join(results[0].Path, "SKILL.md"), "mine\n")
					publish("three")
					if _, err := UpdateLockedSkill(home, project, scope, "alpha", false); !errors.Is(err, ErrSkillDirty) {
						t.Fatalf("dirty = %v", err)
					}
					assertContent(t, filepath.Join(results[0].Path, "SKILL.md"), "mine\n")
				}
			})
		}
	}
}

func TestSameNameStoreAndLockfileSkillsStayIndependent(t *testing.T) {
	l := newLockedRepo(t, agents.Project)
	other := newRepo(t, map[string]string{"skills/alpha/SKILL.md": skillDoc("alpha", "stored")})
	s := newStore(t)
	if _, err := s.InstallFromSource(other.Path, InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	changeSkill(t, other, "alpha", "stored two")
	changeSkill(t, l.upstream, "alpha", "locked two")

	results, err := s.CheckAllUpstreamsWithLocksContext(context.Background(), l.home, l.project)
	if err != nil || len(results) != 2 || results[0].ManagedBy != ManagedByLazyskill || results[1].ManagedBy != ManagedBySkillsProject ||
		results[0].State != CheckUpdateAvailable || results[1].State != CheckUpdateAvailable {
		t.Fatalf("check = %+v, %v", results, err)
	}
	targets, err := s.AllUpdateTargets(l.home, l.project)
	want := []UpdateTarget{{Key: "alpha", ManagedBy: ManagedByLazyskill}, {Key: "alpha", ManagedBy: ManagedBySkillsProject, LockScope: agents.Project}}
	if err != nil || !slices.Equal(targets, want) {
		t.Fatalf("targets = %+v, %v", targets, err)
	}
	if _, err := s.ResolveUpdateTarget(l.home, l.project, "alpha"); !errors.Is(err, ErrAmbiguousTarget) {
		t.Fatalf("plain name = %v", err)
	}
	for i, selector := range []UpdateSelector{{Owner: TargetStore}, {Owner: TargetSkills}} {
		if got, err := s.ResolveUpdateTarget(l.home, l.project, "alpha", selector); err != nil || got != want[i] {
			t.Fatalf("%+v = %+v, %v", selector, got, err)
		}
	}
	if got, err := s.ResolveUpdateTarget(l.home, l.project, "alpha", UpdateSelector{Scope: agents.Project}); err != nil || got != want[1] {
		t.Fatalf("scope = %+v, %v", got, err)
	}
	updated, err := s.UpdateSelectedSources(l.home, l.project, targets, false)
	if err != nil || len(updated) != 2 || updated[0].Outcome != BatchUpdated || updated[1].Outcome != BatchUpdated {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	assertContent(t, filepath.Join(s.Path, "alpha", "SKILL.md"), skillDoc("alpha", "stored two"))
	assertContent(t, filepath.Join(l.dir, "SKILL.md"), skillDoc("alpha", "locked two"))

	// Once the canonical directory links into the store there is only one skill.
	if err := os.RemoveAll(l.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(s.Path, "alpha"), l.dir); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	targets, err = s.AllUpdateTargets(l.home, l.project)
	if err != nil || !slices.Equal(targets, want[:1]) {
		t.Fatalf("covered targets = %+v, %v", targets, err)
	}
	if results, err = s.CheckAllUpstreamsWithLocksContext(context.Background(), l.home, l.project); err != nil || len(results) != 1 {
		t.Fatalf("covered check = %+v, %v", results, err)
	}
	for _, selector := range []UpdateSelector{{}, {Owner: TargetSkills}} {
		if got, err := s.ResolveUpdateTarget(l.home, l.project, "alpha", selector); err != nil || got != want[0] {
			t.Fatalf("covered %+v = %+v, %v", selector, got, err)
		}
	}
}

func TestDiscoverSourceSkills(t *testing.T) {
	upstream := monoRepo(t)
	listing, err := DiscoverSourceSkills(context.Background(), upstream.Path, DiscoverOptions{})
	if err != nil || listing.Type != SourceLocal || len(listing.Skills) != 2 || listing.Skills[0].Name != "alpha" ||
		listing.Skills[1].SkillPath != "skills/beta/SKILL.md" || listing.Skills[0].Description != "alpha skill" {
		t.Fatalf("listing = %+v, %v", listing, err)
	}
	// An uncommitted skill is only part of the working tree.
	writeTree(t, upstream.Path, map[string]string{"skills/draft/SKILL.md": skillDoc("draft", "x")})
	for target, want := range map[string]int{TargetSkills: 3, TargetStore: 2} {
		listing, err := DiscoverSourceSkills(context.Background(), upstream.Path, DiscoverOptions{Target: target})
		if err != nil || len(listing.Skills) != want {
			t.Fatalf("%s = %+v, %v", target, listing, err)
		}
	}
	listing, err = DiscoverSourceSkills(context.Background(), upstream.Path, DiscoverOptions{Skills: []string{"beta"}})
	if err != nil || len(listing.Skills) != 1 || listing.Skills[0].Name != "beta" {
		t.Fatalf("filtered = %+v, %v", listing, err)
	}
}

func TestInstallSeveralSkillsIntoTheStore(t *testing.T) {
	upstream := monoRepo(t)
	s := newStore(t)
	if _, err := s.InstallSkillsFromSource(context.Background(), upstream.Path, InstallOptions{}); !errors.Is(err, ErrMultipleSkills) {
		t.Fatalf("no filter = %v", err)
	}
	if _, err := s.InstallSkillsFromSource(context.Background(), upstream.Path, InstallOptions{Skills: []string{"alpha", "beta"}, Name: "x"}); !errors.Is(err, ErrInvalidSkillName) {
		t.Fatalf("one name = %v", err)
	}
	if _, err := s.InstallSkillsFromSource(context.Background(), upstream.Path, InstallOptions{Skills: []string{"alpha", "nope"}}); !errors.Is(err, ErrNoSkillsFound) {
		t.Fatalf("unknown = %v", err)
	}
	if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store written by a refused install: %v", err)
	}
	results, err := s.InstallSkillsFromSource(context.Background(), upstream.Path, InstallOptions{Skills: []string{"alpha", "beta", "alpha"}})
	if err != nil || len(results) != 2 || results[0].Key != "alpha" || results[1].Key != "beta" {
		t.Fatalf("install = %+v, %v", results, err)
	}
	if source := readSource(t, s, "beta"); source.SkillPath != "skills/beta/SKILL.md" || source.Commit == "" || source.FolderHash == "" {
		t.Fatalf("source = %+v", source)
	}
}

func skillsOptions(t *testing.T, scope string, agentIDs ...string) SkillsInstallOptions {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", "")
	return SkillsInstallOptions{Home: t.TempDir(), Project: t.TempDir(), Scope: scope, Agents: agentIDs}
}

func (o SkillsInstallOptions) base() string {
	if o.Scope == agents.Project {
		return o.Project
	}
	return o.Home
}

func (o SkillsInstallOptions) canonical(name string) string {
	return filepath.Join(o.base(), ".agents", "skills", name)
}

func statuses(result SkillsInstallResult) map[string]string {
	got := map[string]string{}
	for _, link := range result.Agents {
		got[link.Agent] = link.Status
	}
	return got
}

func linkedStatus(status string) bool { return status == "linked" || status == "copied" }

func TestInstallToSkillsLock(t *testing.T) {
	for _, scope := range []string{agents.Project, agents.Global} {
		t.Run(scope, func(t *testing.T) {
			upstream := monoRepo(t)
			writeTree(t, upstream.Path, map[string]string{"skills/alpha/metadata.json": "{}"})
			commitAll(t, upstream, "metadata")
			opts := skillsOptions(t, scope, "claude", "codex", "agents", "cursor")
			opts.Skills = []string{"beta", "alpha"}
			// An existing copy of an agent is preserved.
			cursor := filepath.Join(opts.base(), ".cursor", "skills", "alpha")
			writeTree(t, cursor, map[string]string{"SKILL.md": "mine\n"})

			// The git URL form keeps the source a repository on every platform.
			results, err := InstallToSkillsLock(context.Background(), upstream.Path, opts)
			if err != nil || len(results) != 2 {
				t.Fatalf("install = %+v, %v", results, err)
			}
			alpha := results[1]
			got := statuses(alpha)
			if alpha.Name != "alpha" || alpha.Path != opts.canonical("alpha") || !linkedStatus(got["claude"]) ||
				got["codex"] != "shared" || got["agents"] != "shared" || got["cursor"] != "kept" {
				t.Fatalf("alpha = %+v", alpha)
			}
			assertContent(t, filepath.Join(opts.canonical("alpha"), "SKILL.md"), skillDoc("alpha", "one\n\ntwo\n\nthree"))
			assertContent(t, filepath.Join(opts.base(), ".claude", "skills", "alpha", "notes.txt"), "alpha notes\n")
			assertContent(t, filepath.Join(cursor, "SKILL.md"), "mine\n")
			if _, err := os.Lstat(filepath.Join(opts.canonical("alpha"), "metadata.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("metadata.json installed: %v", err)
			}
			hash, err := skillslock.ComputeSkillFolderHash(opts.canonical("alpha"), "")
			if err != nil {
				t.Fatal(err)
			}
			var lockPath string
			if scope == agents.Project {
				lockPath = skillslock.LocalLockPath(opts.Project)
				lock, err := skillslock.ReadLocalLock(opts.Project)
				entry := lock.Skills["alpha"]
				if err != nil || entry.ComputedHash != hash || entry.SourceType != SourceLocal || entry.SkillPath != "skills/alpha/SKILL.md" {
					t.Fatalf("entry = %+v, %v", entry, err)
				}
				if state := skillslock.GetLockedSkillState(opts.Project, "alpha", entry, ""); state != skillslock.StateTracked {
					t.Fatalf("state = %s", state)
				}
			} else {
				lockPath = skillslock.GlobalLockPath(opts.Home)
				lock, err := skillslock.ReadGlobalLock(opts.Home)
				entry := lock.Skills["alpha"]
				if err != nil || lock.Version != 3 || entry.SkillFolderHash != hash || entry.InstalledAt == "" || entry.SourceURL != upstream.Path {
					t.Fatalf("entry = %+v, %v", entry, err)
				}
			}
			data, err := os.ReadFile(lockPath)
			if err != nil || strings.Index(string(data), `"alpha"`) > strings.Index(string(data), `"beta"`) {
				t.Fatalf("lockfile is not sorted: %s, %v", data, err)
			}

			// Installing the same content again changes no files.
			opts.Skills = []string{"alpha"}
			if results, err = InstallToSkillsLock(context.Background(), upstream.Path, opts); err != nil || !linkedStatus(statuses(results[0])["claude"]) && statuses(results[0])["claude"] != "kept" {
				t.Fatalf("reinstall = %+v, %v", results, err)
			}
			opts.Force = true
			if results, err = InstallToSkillsLock(context.Background(), upstream.Path, opts); err != nil || !linkedStatus(statuses(results[0])["cursor"]) {
				t.Fatalf("forced = %+v, %v", results, err)
			}
			assertContent(t, filepath.Join(cursor, "notes.txt"), "alpha notes\n")
			leftovers, err := filepath.Glob(filepath.Join(opts.base(), ".*", ".lazyskill-*"))
			if err != nil || len(leftovers) != 0 {
				t.Fatalf("leftovers = %v, %v", leftovers, err)
			}
		})
	}
}

func TestInstallToSkillsLockUpgradesAndRefuses(t *testing.T) {
	upstream := monoRepo(t)
	opts := skillsOptions(t, agents.Project, "agents")
	opts.Skills = []string{"alpha"}
	install := func() error {
		_, err := InstallToSkillsLock(context.Background(), upstream.Path, opts)
		return err
	}
	manifest := filepath.Join(opts.canonical("alpha"), "SKILL.md")
	// An independent local directory is preserved without --force.
	writeTree(t, opts.canonical("alpha"), map[string]string{"SKILL.md": "mine\n"})
	if err := install(); !errors.Is(err, ErrSkillExists) {
		t.Fatalf("independent = %v", err)
	}
	assertContent(t, manifest, "mine\n")
	if _, err := os.Stat(skillslock.LocalLockPath(opts.Project)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lockfile written by a refused install: %v", err)
	}
	opts.Force = true
	if err := install(); err != nil {
		t.Fatal(err)
	}
	opts.Force = false
	// An unmodified installation is upgraded from the same source.
	changeSkill(t, upstream, "alpha", "two")
	if err := install(); err != nil {
		t.Fatal(err)
	}
	assertContent(t, manifest, skillDoc("alpha", "two"))
	writeFile(t, manifest, "edited\n")
	changeSkill(t, upstream, "alpha", "three")
	if err := install(); !errors.Is(err, ErrSkillExists) {
		t.Fatalf("modified = %v", err)
	}
	assertContent(t, manifest, "edited\n")

	for name, change := range map[string]func(*SkillsInstallOptions){
		"scope": func(o *SkillsInstallOptions) { o.Scope = "bad" },
		"agent": func(o *SkillsInstallOptions) { o.Agents = []string{"bad"} },
		"same":  func(o *SkillsInstallOptions) { o.Project = o.Home },
	} {
		bad := opts
		change(&bad)
		if _, err := InstallToSkillsLock(context.Background(), upstream.Path, bad); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	writeFile(t, skillslock.LocalLockPath(opts.Project), "{broken")
	opts.Force = true
	if err := install(); !errors.Is(err, skillslock.ErrInvalidLock) {
		t.Fatalf("broken lock = %v", err)
	}
	assertContent(t, manifest, "edited\n")
}

func TestInstallToSkillsLockFromAPlainDirectory(t *testing.T) {
	source := filepath.Join(t.TempDir(), "plain")
	writeTree(t, source, map[string]string{"SKILL.md": skillDoc("plain", "body")})
	opts := skillsOptions(t, agents.Project)
	opts.Detected = []agents.DetectedAgent{{ID: "claude", Status: agents.StatusInstalled}, {ID: "cursor", Status: agents.StatusNotInstalled}}
	results, err := InstallToSkillsLock(context.Background(), source, opts)
	if err != nil || len(results) != 1 || len(results[0].Agents) != 1 || results[0].Agents[0].Agent != "claude" || results[0].Commit != "" {
		t.Fatalf("install = %+v, %v", results, err)
	}
	lock, err := skillslock.ReadLocalLock(opts.Project)
	if err != nil || lock.Skills["plain"].Source != source || lock.Skills["plain"].SourceType != SourceLocal {
		t.Fatalf("lock = %+v, %v", lock, err)
	}
	opts.IncludeUndetected = true
	if results, err = InstallToSkillsLock(context.Background(), source, opts); err != nil || len(results[0].Agents) != len(agents.Supported) {
		t.Fatalf("all = %+v, %v", results, err)
	}
}

func TestImportWellKnownLockProvenance(t *testing.T) {
	for _, scope := range []string{agents.Project, agents.Global} {
		t.Run(scope, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", "")
			web := newWebStub(t)
			publish := func(body string) {
				web.current("/team", published{name: "alpha", kind: "skill-md", url: "alpha.md", data: []byte(skillDoc("alpha", body))})
			}
			publish("one")
			home, project := t.TempDir(), t.TempDir()
			results, err := InstallToSkillsLock(context.Background(), web.URL+"/team", SkillsInstallOptions{
				Home: home, Project: project, Scope: scope, Agents: []string{"agents"},
			})
			if err != nil || len(results) != 1 {
				t.Fatalf("install = %+v, %v", results, err)
			}

			s := newStore(t)
			if err := s.ImportSkillWithProvenance("alpha", results[0].Path, false, home, project); err != nil {
				t.Fatalf("import = %v", err)
			}
			source, err := s.Upstream("alpha")
			if err != nil {
				t.Fatalf("Upstream = %v", err)
			}
			if source.SourceType != SourceWellKnown || source.URL != web.URL+"/team" ||
				!strings.HasPrefix(source.WellKnownDigest, "sha256:") || source.ComputedHash == "" || source.Commit != "" {
				t.Fatalf("source = %+v", source)
			}
			check, err := s.CheckUpstream("alpha")
			if err != nil || check.State != CheckUpToDate {
				t.Fatalf("check unchanged = %+v, %v", check, err)
			}

			publish("two")
			check, err = s.CheckUpstream("alpha")
			if err != nil || check.State != CheckUpdateAvailable || check.CurrentFolderHash != source.WellKnownDigest {
				t.Fatalf("check changed = %+v, %v", check, err)
			}
			update, err := s.UpdateFromUpstreamResult("alpha")
			if err != nil || update.Outcome != UpstreamUpdated {
				t.Fatalf("update = %+v, %v", update, err)
			}
			assertContent(t, filepath.Join(s.Path, "alpha", "SKILL.md"), skillDoc("alpha", "two"))
			if after := readSource(t, s, "alpha"); after.WellKnownDigest != check.RemoteFolderHash {
				t.Fatalf("updated source = %+v, want digest %s", after, check.RemoteFolderHash)
			}
		})
	}

	t.Run("incomplete lock entry stays local", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", "")
		home, project := t.TempDir(), t.TempDir()
		canonical := filepath.Join(project, ".agents", "skills", "alpha")
		writeTree(t, canonical, map[string]string{"SKILL.md": skillDoc("alpha", "local")})
		if err := skillslock.WriteLocalLock(skillslock.LocalLockPath(project), skillslock.LocalLockFile{
			Version: 2,
			Skills: map[string]skillslock.LocalLockEntry{
				"alpha": {
					Source:       "example.com",
					SourceType:   SourceWellKnown,
					SourceURL:    "https://example.com/team",
					ComputedHash: "unused",
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		s := newStore(t)
		if err := s.ImportSkillWithProvenance("alpha", canonical, false, home, project); err != nil {
			t.Fatalf("import = %v", err)
		}
		if _, err := s.Upstream("alpha"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no upstream manifest, got %v", err)
		}
	})
}
