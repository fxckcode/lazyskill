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
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	wellKnownSchema  = "https://schemas.agentskills.io/discovery/0.2.0/schema.json"
	wellKnownTimeout = 30 * time.Second

	wellKnownLegacy   = "0.1.0"
	wellKnownCurrent  = "0.2.0"
	wellKnownSkillMD  = "skill-md"
	wellKnownArchived = "archive"
)

// The index paths of a well-known endpoint, preferred first.
var wellKnownPaths = []string{".well-known/agent-skills", ".well-known/skills"}

// wellKnownLimits bounds what a remote server can make lazyskill read and write.
var wellKnownLimits = struct {
	index, download, file, total int64
	files                        int
}{index: 4 << 20, download: 50 << 20, file: 10 << 20, total: 50 << 20, files: 1000}

var (
	// ErrNoWellKnownIndex marks a URL that publishes no well-known skills index.
	ErrNoWellKnownIndex = errors.New("no well-known skills index found")
	// ErrDigestMismatch marks a download that is not what its index announced.
	ErrDigestMismatch = errors.New("skill digest mismatch")

	wellKnownName   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
	wellKnownDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

type wellKnownEntry struct {
	name, description, version string
	// kind, url, and digest describe the single artifact of a 0.2.0 entry.
	kind, url, digest string
	// files and directory describe a 0.1.0 entry.
	files     []string
	directory string
}

// sourceURL is what a lockfile records as the origin of the installed skill.
func (e wellKnownEntry) sourceURL() string {
	if e.version == wellKnownCurrent {
		return e.url
	}
	return e.directory + "/SKILL.md"
}

type wellKnownIndex struct {
	base    string
	entries []wellKnownEntry
}

func (index wellKnownIndex) entry(name string) (wellKnownEntry, error) {
	for _, entry := range index.entries {
		if entry.name == name {
			return entry, nil
		}
	}
	return wellKnownEntry{}, fmt.Errorf("%w: %q is not listed by %s", ErrSkillDeletedUpstream, sanitizeRemoteText(name), index.base)
}

// normalizeWellKnownURL returns the scope a well-known URL names, without any
// .well-known suffix, and the skill such a suffix selects.
func normalizeWellKnownURL(raw string) (base, skill string, err error) {
	invalid := errors.New("invalid well-known URL: use an HTTPS URL, or HTTP on localhost, without credentials, query, or fragment")
	location, err := url.Parse(raw)
	if err != nil || location.Host == "" || location.User != nil || location.RawQuery != "" || location.ForceQuery ||
		location.Fragment != "" || !secureURL(location) || strings.ContainsAny(location.Path, "\\\r\n\x00") {
		return "", "", invalid
	}
	for _, segment := range strings.Split(location.Path, "/") {
		if segment == ".." || segment == "." {
			return "", "", invalid
		}
	}
	scope := strings.TrimRight(location.EscapedPath(), "/")
	for _, marker := range wellKnownPaths {
		before, after, found := strings.Cut(scope, "/"+marker)
		if !found || (after != "" && !strings.HasPrefix(after, "/")) {
			continue
		}
		if name, _, _ := strings.Cut(strings.Trim(after, "/"), "/"); name != "index.json" {
			skill = name
		}
		scope = before
		break
	}
	return location.Scheme + "://" + location.Host + scope, skill, nil
}

// wellKnownGet downloads at most limit bytes. allowed vets every redirect.
func wellKnownGet(ctx context.Context, target string, limit int64, allowed func(*url.URL) bool) ([]byte, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The digest covers the published bytes, so no transparent compression.
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: wellKnownTimeout, Transport: transport, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !secureURL(next.URL) || (next.URL.Scheme == "http" && via[0].URL.Scheme != "http") || !allowed(next.URL) {
			return errors.New("refused redirect")
		}
		return nil
	}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "lazyskill")
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", target, response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", target, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("GET %s: larger than %d bytes", target, limit)
	}
	return data, nil
}

// fetchWellKnownIndex reads the index published beneath base. A base with a path
// is a scope: the index of the host root is never used in its place.
func fetchWellKnownIndex(ctx context.Context, base string) (wellKnownIndex, error) {
	location, err := url.Parse(base)
	if err != nil {
		return wellKnownIndex{}, err
	}
	scope := location.EscapedPath()
	var invalid, unreachable error
	for _, wellKnownPath := range wellKnownPaths {
		indexURL := base + "/" + wellKnownPath + "/index.json"
		data, err := wellKnownGet(ctx, indexURL, wellKnownLimits.index, func(next *url.URL) bool {
			return scope == "" || (next.Host == location.Host && strings.HasPrefix(next.EscapedPath(), scope+"/.well-known/"))
		})
		if err != nil {
			if ctx.Err() != nil {
				return wellKnownIndex{}, ctx.Err()
			}
			unreachable = errors.Join(unreachable, err)
			continue
		}
		entries, isIndex, err := parseWellKnownIndex(data, indexURL, base+"/"+wellKnownPath)
		switch {
		case !isIndex:
		case err != nil:
			invalid = errors.Join(invalid, fmt.Errorf("%s: %w", indexURL, err))
		default:
			return wellKnownIndex{base: base, entries: entries}, nil
		}
	}
	if invalid != nil {
		return wellKnownIndex{}, invalid
	}
	return wellKnownIndex{}, errors.Join(fmt.Errorf("%w under %s", ErrNoWellKnownIndex, base), unreachable)
}

// parseWellKnownIndex reads a 0.1.0 or 0.2.0 index. isIndex is false for a
// response that is not an index at all, such as an HTML page.
func parseWellKnownIndex(data []byte, indexURL, root string) (entries []wellKnownEntry, isIndex bool, err error) {
	var document struct {
		Schema *string           `json:"$schema"`
		Skills []json.RawMessage `json:"skills"`
	}
	if json.Unmarshal(data, &document) != nil || document.Skills == nil {
		return nil, false, nil
	}
	version := wellKnownLegacy
	if document.Schema != nil {
		if *document.Schema != wellKnownSchema {
			return nil, true, fmt.Errorf("unsupported index schema %q", sanitizeRemoteText(*document.Schema))
		}
		version = wellKnownCurrent
	}
	base, err := url.Parse(indexURL)
	if err != nil {
		return nil, true, err
	}
	seen := map[string]bool{}
	for _, raw := range document.Skills {
		var fields struct {
			Name        string   `json:"name"`
			Description string   `json:"description"`
			Files       []string `json:"files"`
			Type        string   `json:"type"`
			URL         string   `json:"url"`
			Digest      string   `json:"digest"`
		}
		valid := json.Unmarshal(raw, &fields) == nil && wellKnownName.MatchString(fields.Name) &&
			!strings.Contains(fields.Name, "--") && fields.Description != ""
		entry := wellKnownEntry{name: fields.Name, description: sanitizeRemoteText(fields.Description), version: version}
		if version == wellKnownLegacy {
			valid = valid && slices.ContainsFunc(fields.Files, func(file string) bool { return strings.EqualFold(file, "SKILL.md") })
			for _, file := range fields.Files {
				_, ok := safeSkillPath(file)
				valid = valid && ok
			}
			// A legacy index is accepted or refused as a whole.
			if !valid {
				return nil, true, fmt.Errorf("invalid skill entry %q", sanitizeRemoteText(fields.Name))
			}
			entry.files, entry.directory = fields.Files, root+"/"+fields.Name
		} else {
			valid = valid && (fields.Type == wellKnownSkillMD || fields.Type == wellKnownArchived) &&
				fields.URL != "" && wellKnownDigest.MatchString(fields.Digest)
			if !valid {
				continue
			}
			reference, err := url.Parse(fields.URL)
			if err != nil {
				continue
			}
			artifact := base.ResolveReference(reference)
			// Plain HTTP only serves artifacts of an index of this machine.
			if artifact.User != nil || !secureURL(artifact) || (artifact.Scheme == "http" && base.Scheme != "http") {
				continue
			}
			entry.kind, entry.url, entry.digest = fields.Type, artifact.String(), fields.Digest
		}
		if !seen[entry.name] {
			seen[entry.name] = true
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 {
		return nil, true, errors.New("the index lists no usable skills")
	}
	return entries, true, nil
}

// materialize writes the files of a skill into dest, which must not exist, and
// returns the digest the skills CLI records for them.
func (e wellKnownEntry) materialize(ctx context.Context, dest string) (string, error) {
	files := newSkillFiles()
	digest := e.digest
	if e.version == wellKnownCurrent {
		data, err := wellKnownGet(ctx, e.url, wellKnownLimits.download, func(*url.URL) bool { return true })
		if err != nil {
			return "", fmt.Errorf("download skill %s: %w", e.name, err)
		}
		sum := sha256.Sum256(data)
		if actual := "sha256:" + hex.EncodeToString(sum[:]); actual != e.digest {
			return "", fmt.Errorf("%w: skill %s should be %s but is %s", ErrDigestMismatch, e.name, e.digest, actual)
		}
		switch {
		case e.kind == wellKnownSkillMD:
			err = files.add("SKILL.md", bytes.NewReader(data))
		case bytes.HasPrefix(data, []byte("PK")):
			err = files.unzip(data)
		case bytes.HasPrefix(data, []byte{0x1f, 0x8b}):
			err = files.untar(data)
		default:
			err = errors.New("unsupported archive format: use .tar.gz or .zip")
		}
		if err != nil {
			return "", fmt.Errorf("skill %s: %w", e.name, err)
		}
	} else {
		for _, file := range e.files {
			segments := strings.Split(file, "/")
			for i, segment := range segments {
				segments[i] = url.PathEscape(segment)
			}
			data, err := wellKnownGet(ctx, e.directory+"/"+strings.Join(segments, "/"), wellKnownLimits.file, func(*url.URL) bool { return true })
			if err != nil {
				return "", fmt.Errorf("download skill %s: %w", e.name, err)
			}
			if err := files.add(file, bytes.NewReader(data)); err != nil {
				return "", fmt.Errorf("skill %s: %w", e.name, err)
			}
		}
	}
	if err := files.canonicalManifest(); err != nil {
		return "", fmt.Errorf("skill %s: %w", e.name, err)
	}
	if e.version == wellKnownLegacy {
		digest = files.digest()
	}
	return digest, files.write(dest)
}

// skillFiles collects the files of a downloaded skill within the limits.
type skillFiles struct {
	content map[string][]byte
	folded  map[string]bool
	total   int64
}

func newSkillFiles() *skillFiles {
	return &skillFiles{content: map[string][]byte{}, folded: map[string]bool{}}
}

// safeSkillPath normalizes a "/"-separated path of a skill and refuses anything
// that could leave the skill folder on any platform.
func safeSkillPath(name string) (string, bool) {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, `\:`) || strings.ContainsFunc(name, unicode.IsControl) {
		return "", false
	}
	var parts []string
	for _, part := range strings.Split(name, "/") {
		switch {
		case part == "" || part == ".":
		// Windows drops trailing dots and spaces, which would rename the file.
		case part == "..", strings.EqualFold(part, ".git"), strings.EqualFold(part, sourceManifest),
			strings.HasSuffix(part, "."), strings.HasSuffix(part, " "):
			return "", false
		default:
			parts = append(parts, part)
		}
	}
	cleaned := strings.Join(parts, "/")
	return cleaned, cleaned != "" && filepath.IsLocal(filepath.FromSlash(cleaned))
}

func (f *skillFiles) add(name string, from io.Reader) error {
	cleaned, ok := safeSkillPath(name)
	if !ok {
		return fmt.Errorf("unsafe file path %q", sanitizeRemoteText(name))
	}
	if f.folded[strings.ToLower(cleaned)] {
		return fmt.Errorf("duplicate file %q", cleaned)
	}
	if len(f.content) >= wellKnownLimits.files {
		return fmt.Errorf("more than %d files", wellKnownLimits.files)
	}
	data, err := io.ReadAll(io.LimitReader(from, wellKnownLimits.file+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > wellKnownLimits.file {
		return fmt.Errorf("file %q is larger than %d bytes", cleaned, wellKnownLimits.file)
	}
	if f.total += int64(len(data)); f.total > wellKnownLimits.total {
		return fmt.Errorf("skill is larger than %d bytes", wellKnownLimits.total)
	}
	f.folded[strings.ToLower(cleaned)] = true
	f.content[cleaned] = data
	return nil
}

func (f *skillFiles) unzip(data []byte) error {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("read zip archive: %w", err)
	}
	if len(reader.File) > wellKnownLimits.files {
		return fmt.Errorf("more than %d archive entries", wellKnownLimits.files)
	}
	for _, entry := range reader.File {
		mode := entry.Mode()
		if strings.HasSuffix(entry.Name, "/") {
			if name := strings.TrimRight(entry.Name, "/"); name != "." {
				if _, ok := safeSkillPath(name); !ok {
					return fmt.Errorf("unsafe archive path %q", sanitizeRemoteText(entry.Name))
				}
			}
			continue
		}
		if !mode.IsRegular() {
			return fmt.Errorf("archive entry %q is a link or special file", sanitizeRemoteText(entry.Name))
		}
		content, err := entry.Open()
		if err != nil {
			return fmt.Errorf("read zip archive: %w", err)
		}
		err = f.add(entry.Name, content)
		content.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (f *skillFiles) untar(data []byte) error {
	compressed, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("read tar.gz archive: %w", err)
	}
	defer compressed.Close()
	// Headers and padding add at most a few blocks per entry to the file bytes.
	reader := tar.NewReader(io.LimitReader(compressed, wellKnownLimits.total+int64(wellKnownLimits.files+4)*2048))
	for entries := 0; ; entries++ {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read tar.gz archive: %w", err)
		}
		if entries >= wellKnownLimits.files {
			return fmt.Errorf("more than %d archive entries", wellKnownLimits.files)
		}
		switch header.Typeflag {
		case tar.TypeXGlobalHeader:
		case tar.TypeDir:
			if name := strings.TrimRight(header.Name, "/"); name != "." {
				if _, ok := safeSkillPath(name); !ok {
					return fmt.Errorf("unsafe archive path %q", sanitizeRemoteText(header.Name))
				}
			}
		case tar.TypeReg:
			if err := f.add(header.Name, reader); err != nil {
				return err
			}
		default:
			return fmt.Errorf("archive entry %q is a link or special file", sanitizeRemoteText(header.Name))
		}
	}
}

// canonicalManifest requires a SKILL.md at the root, spelled and encoded as the
// skills CLI writes it.
func (f *skillFiles) canonicalManifest() error {
	for _, name := range slices.Sorted(maps.Keys(f.content)) {
		if strings.EqualFold(name, "SKILL.md") {
			content := bytes.TrimPrefix(f.content[name], []byte("\xEF\xBB\xBF"))
			delete(f.content, name)
			f.content["SKILL.md"] = content
			return nil
		}
	}
	return errors.New("no SKILL.md at the root of the skill")
}

// digest is the skills CLI digest of a 0.1.0 skill, which publishes none.
func (f *skillFiles) digest() string {
	hash := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(f.content)) {
		hash.Write([]byte(name + "\x00"))
		hash.Write(f.content[name])
		hash.Write([]byte{0})
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil))
}

func (f *skillFiles) write(dest string) error {
	if err := os.Mkdir(dest, 0755); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(f.content)) {
		target := filepath.Join(dest, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return err
		}
		_, err = file.Write(f.content[name])
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	return nil
}
