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
	if len(lines) != 3 || strings.Join(strings.Fields(lines[0]), " ") != "Name Store Scopes Agents" ||
		strings.Join(strings.Fields(lines[1]), " ") != "guide yes global, project Antigravity, Pi" ||
		strings.Join(strings.Fields(lines[2]), " ") != "stored-only yes - -" {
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
