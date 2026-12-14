package main

import (
	"bytes"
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
	if got := output.String(); got != "lazyskill v0.1.0\n" {
		t.Fatalf("version = %q", got)
	}
}

func TestList(t *testing.T) {
	home, project, store := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	for _, path := range []string{
		filepath.Join(home, ".gemini/antigravity/skills/guide/SKILL.md"),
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
