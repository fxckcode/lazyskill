package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandHelpUsageAndPartialBulkOutput(t *testing.T) {
	for command := range commandUsage {
		for _, flag := range []string{"--help", "-h"} {
			var out bytes.Buffer
			if err := run([]string{command, flag}, &out, &out); err != nil || !strings.Contains(out.String(), command) {
				t.Fatalf("%s %s: %q, %v", command, flag, out.String(), err)
			}
		}
	}
	for _, args := range [][]string{{"unknown"}, {"list", "--unknown"}, {"delete"}, {"share", "guide", "--agent", "all", "--scope", "bad"}} {
		var usage usageError
		if err := run(args, io.Discard, io.Discard); !errors.As(err, &usage) {
			t.Fatalf("%v must be a usage error: %v", args, err)
		}
	}
	store, project := filepath.Join(t.TempDir(), "store"), t.TempDir()
	args := []string{"--store", store, "--dir", project}
	if err := run(append(args, "create", "guide"), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	conflicting := filepath.Join(project, ".cursor", "skills", "guide")
	if err := os.MkdirAll(conflicting, 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := run(append(args, "share", "guide", "--agent", "all", "--scope", "project", "--json"), &out, io.Discard)
	var results []struct{ Agent, Error string }
	if decodeErr := json.Unmarshal(out.Bytes(), &results); err == nil || decodeErr != nil || len(results) != 9 {
		t.Fatalf("partial share: %s, %v, %v", out.String(), err, decodeErr)
	}
	if results[0].Error != "" || results[2].Agent != "cursor" || results[2].Error == "" {
		t.Fatalf("unexpected target results: %+v", results)
	}
}

func TestExplicitPathAndDuplicateJSON(t *testing.T) {
	home, project, store := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "store")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	args := []string{"--store", store, "--dir", project}
	claude, pi := filepath.Join(home, ".claude", "skills", "deploy.md"), filepath.Join(project, ".pi", "skills", "deploy.md")
	for path, body := range map[string]string{claude: "Claude", pi: "Pi"} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("---\nname: deploy\n---\n"+body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := run(append(args, "import", pi), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(append(args, "show", claude), &out, io.Discard); err != nil || !strings.Contains(out.String(), "Claude") {
		t.Fatalf("explicit path redirected: %q, %v", out.String(), err)
	}
	out.Reset()
	if err := run(append(args, "duplicate", "deploy", "copy", "--json"), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var result map[string]string
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(result["path"], "SKILL.md"))
	if err != nil || !strings.Contains(string(content), "name: copy\n---\nPi") {
		t.Fatalf("duplicate: %q, %v", content, err)
	}
}

func TestListReportsStoreMetadataWithoutChangingJSON(t *testing.T) {
	path := t.TempDir()
	for file, content := range map[string]string{".lazyskill-links.json": "invalid", ".lazyskill-journal.json": "{}"} {
		if err := os.WriteFile(filepath.Join(path, file), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var out, stderr bytes.Buffer
	if err := run([]string{"list", "--store", path, "--dir", t.TempDir(), "--json"}, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out.Bytes()) || !strings.Contains(stderr.String(), "corrupt link registry") || !strings.Contains(stderr.String(), "pending recovery") {
		t.Fatalf("list stdout=%q stderr=%q", out.String(), stderr.String())
	}
}

func TestVersion(t *testing.T) {
	t.Setenv("HOME", "")
	var output bytes.Buffer
	if err := run([]string{"version"}, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != "lazyskill "+version+"\n" {
		t.Fatalf("version = %q", got)
	}
}

func TestList(t *testing.T) {
	home, project, store := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, path := range []string{
		filepath.Join(home, ".gemini/config/skills/guide/SKILL.md"),
		filepath.Join(project, ".pi/skills/guide.md"),
		filepath.Join(store, "guide/SKILL.md"),
		filepath.Join(store, "stored-only/SKILL.md"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("Skill"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	var output bytes.Buffer
	if err := run([]string{"--store", store, "list", "--dir", project}, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 4 || strings.Join(strings.Fields(lines[0]), " ") != "Name Store Scopes Agents" ||
		strings.Join(strings.Fields(lines[1]), " ") != "guide yes - -" ||
		strings.Join(strings.Fields(lines[2]), " ") != "guide no global, project Antigravity, Pi" ||
		strings.Join(strings.Fields(lines[3]), " ") != "stored-only yes - -" {
		t.Fatalf("unexpected list:\n%s", output.String())
	}
}

func TestEmptyListAndErrors(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	var output bytes.Buffer
	if err := run([]string{"list", "--dir", project}, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if strings.Join(strings.Fields(output.String()), " ") != "Name Store Scopes Agents" {
		t.Fatalf("empty list = %q", output.String())
	}
	for _, args := range [][]string{{"unknown"}, {"list", "extra"}, {"list", "--dir", filepath.Join(project, "missing")}} {
		if err := run(args, io.Discard, io.Discard); err == nil {
			t.Errorf("expected an error for %v", args)
		}
	}
}

func TestLifecycleCLIJSON(t *testing.T) {
	home, project, store := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "store")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	call := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := run(append([]string{"--dir", project, "--store", store, "--json"}, args...), &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if !json.Valid(out.Bytes()) {
			t.Fatalf("%v produced invalid JSON: %s", args, out.String())
		}
		return strings.TrimSpace(out.String())
	}
	if got := call("list"); got != "[]" {
		t.Fatalf("empty list: %s", got)
	}
	if got := call("doctor"); got != "[]" {
		t.Fatalf("empty doctor: %s", got)
	}
	call("create", "guide", "--description", "A test skill")
	if got := call("show", "guide"); !strings.Contains(got, "A test skill") {
		t.Fatalf("show: %s", got)
	}
	if got := call("history", "guide"); !strings.Contains(got, "Create skill guide") {
		t.Fatalf("history: %s", got)
	}
	call("rename", "guide", "renamed")
	call("delete", "renamed")
	var usage usageError
	if err := run([]string{"list", "--bad-flag"}, io.Discard, io.Discard); !errors.As(err, &usage) {
		t.Fatalf("expected usage error for invalid flag, got %v", err)
	}
}

func TestShowBySecondInstallationPath(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	first := filepath.Join(home, ".claude", "skills", "guide.md")
	second := filepath.Join(project, ".cursor", "skills", "guide.md")
	for _, path := range []string{first, second} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("same content"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := run([]string{"--dir", project, "show", second}, &out, io.Discard); err != nil || out.String() != "same content\n" {
		t.Fatalf("show by second installation = %q, %v", out.String(), err)
	}
}

func TestTrailingValueFlagRequiresArgument(t *testing.T) {
	for _, args := range [][]string{{"list", "--dir"}, {"list", "--dir", "--"}} {
		var usage usageError
		err := run(args, io.Discard, io.Discard)
		if !errors.As(err, &usage) || !strings.Contains(err.Error(), "flag needs an argument: -dir") {
			t.Fatalf("%v = %v; expected missing argument usage error", args, err)
		}
	}
}
