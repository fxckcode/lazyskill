package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fxckcode/lazyskill/internal/skillslock"
	"github.com/fxckcode/lazyskill/internal/store"
)

func TestUpdateBulkCheckUsage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, args := range [][]string{{"list", "--check"}, {"version", "--all"}, {"update"}, {"update", "--all"}, {"update", "key", "--all", "--check"}, {"update", "key", "--check", "--message", "x"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var usage usageError
			if err := run(args, io.Discard, io.Discard); !errors.As(err, &usage) {
				t.Fatalf("expected usage error, got %v", err)
			}
		})
	}
	var out bytes.Buffer
	path := filepath.Join(t.TempDir(), "missing")
	if err := run([]string{"--store", path, "update", "--check", "--all", "--json"}, &out, io.Discard); err != nil || strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("check: %q %v", out.String(), err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store created: %v", err)
	}
}

func TestUpdateBulkCLIWithLocalSources(t *testing.T) {
	if testing.Short() {
		t.Skip("uses local Git repositories")
	}
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	upstream := filepath.Join(root, "u")
	if err := os.Mkdir(upstream, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", upstream}, args...)...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("local git: %s: %v", output, err)
		}
	}
	git("init")
	git("config", "user.name", "test")
	git("config", "user.email", "test@local")
	file := filepath.Join(upstream, "SKILL.md")
	if err := os.WriteFile(file, []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "SKILL.md")
	git("commit", "-m", "base")
	storage := store.New(filepath.Join(root, "s"))
	for _, key := range []string{"guide", "dirty"} {
		if err := storage.InstallFromGit(upstream, "", key); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(storage.Path, "dirty", "SKILL.md"), []byte("dirty\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("remote\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("commit", "-am", "remote")
	base := []string{"--dir", root, "--store", storage.Path}
	for _, args := range [][]string{{"update", "guide", "--check"}, {"update", "--check", "--all"}, {"update", "--check", "--all", "--json"}} {
		var out bytes.Buffer
		if err := run(append(append([]string{}, base...), args...), &out, io.Discard); err != nil || !strings.Contains(out.String(), "update_available") {
			t.Fatalf("%v: %q %v", args, out.String(), err)
		}
	}
	var out bytes.Buffer
	err := run(append(append([]string{}, base...), "update", "--upstream", "--all", "--json"), &out, io.Discard)
	var results []store.UpstreamBatchResult
	if !errors.Is(err, store.ErrSkillDirty) || json.Unmarshal(out.Bytes(), &results) != nil || len(results) != 2 {
		t.Fatalf("partial update: %s %v", out.String(), err)
	}
	if results[0].Outcome != store.BatchDirty || results[1].Outcome != store.BatchUpdated {
		t.Fatalf("outcomes: %+v", results)
	}
	out.Reset()
	err = run(append(append([]string{}, base...), "update", "--upstream", "--all"), &out, io.Discard)
	if !errors.Is(err, store.ErrSkillDirty) || !strings.Contains(out.String(), "up_to_date") {
		t.Fatalf("partial text: %q %v", out.String(), err)
	}
}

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
	err := run(append(args, "share", "guide", "--agent", "all", "--scope", "project", "--include-undetected", "--json"), &out, io.Discard)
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

func TestDoctorRegistryRecoveryAcrossProjects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	for _, scenario := range []string{"valid", "stale", "missing snapshot", "corrupt snapshot", "missing primary"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store")
			projectA, projectB := t.TempDir(), t.TempDir()
			command := func(project string, args ...string) error {
				return run(append(args, "--dir", project, "--store", path), io.Discard, io.Discard)
			}
			mustRun := func(project string, args ...string) {
				t.Helper()
				if err := command(project, args...); err != nil {
					t.Fatalf("%v: %v", args, err)
				}
			}
			mustRun(projectA, "create", "guide")
			mustRun(projectB, "share", "guide", "--agent", "cursor", "--scope", "project")
			registry := filepath.Join(path, ".lazyskill-links.json")
			lkg := registry + ".lkg"
			original, err := os.ReadFile(registry)
			if err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(lkg); err != nil || !bytes.Equal(data, original) {
				t.Fatalf("snapshot does not match saved registry: %s, %v", data, err)
			}
			const corrupt = "{broken"
			var lateManifest string
			if scenario == "stale" {
				lateProject := t.TempDir()
				mustRun(lateProject, "share", "guide", "--agent", "cursor", "--scope", "project")
				lateManifest = filepath.Join(lateProject, ".cursor", "skills", "guide", "SKILL.md")
				if err := os.WriteFile(lkg, original, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "missing primary" {
				if err := os.Remove(registry); err != nil {
					t.Fatal(err)
				}
				if err := command(projectA, "rename", "guide", "renamed", "--force"); err == nil || !strings.Contains(err.Error(), "recovery required") {
					t.Fatalf("write with missing primary should require recovery: %v", err)
				}
				for _, subcommand := range []string{"doctor", "list"} {
					var out, stderr bytes.Buffer
					if err := run([]string{subcommand, "--dir", projectA, "--store", path}, &out, &stderr); err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(out.String()+stderr.String(), "recovery required") {
						t.Fatalf("%s did not report missing primary: stdout=%q stderr=%q", subcommand, &out, &stderr)
					}
				}
				if _, err := os.Stat(registry); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("registry recreated before repair: %v", err)
				}
			} else if err := os.WriteFile(registry, []byte(corrupt), 0600); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "missing snapshot":
				if err := os.Remove(lkg); err != nil {
					t.Fatal(err)
				}
			case "corrupt snapshot":
				if err := os.WriteFile(lkg, []byte("{\"incomplete\":null}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			mustRun(projectA, "doctor", "--fix")
			if data, err := os.ReadFile(registry + ".bak"); scenario == "missing primary" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected backup for missing primary: %q, %v", data, err)
				}
			} else if err != nil || string(data) != corrupt {
				t.Fatalf("corrupt registry backup = %q, %v", data, err)
			}
			link := filepath.Join(projectB, ".cursor", "skills", "guide")
			restored := scenario != "missing snapshot" && scenario != "corrupt snapshot"
			if restored {
				var expected map[string]any
				if err := json.Unmarshal(original, &expected); err != nil {
					t.Fatal(err)
				}
				expected["incomplete"] = true
				data, err := json.Marshal(expected)
				if err != nil {
					t.Fatal(err)
				}
				if live, err := os.ReadFile(registry); err != nil || !bytes.Equal(bytes.TrimSpace(live), data) {
					t.Fatalf("registry did not restore B's link as incomplete: %s, %v", live, err)
				}
			}
			for _, args := range [][]string{{"rename", "guide", "renamed"}, {"delete", "guide"}} {
				if err := command(projectA, args...); err == nil || !strings.Contains(err.Error(), "link registry is incomplete") || !strings.Contains(err.Error(), "--force") {
					t.Fatalf("%v should refuse with a warning: %v", args, err)
				}
			}
			if _, err := os.Stat(filepath.Join(link, "SKILL.md")); err != nil {
				t.Fatalf("refused operations broke B's link: %v", err)
			}
			if lateManifest != "" {
				if _, err := os.Stat(lateManifest); err != nil {
					t.Fatalf("refused operations broke the unrecorded late link: %v", err)
				}
			}
			mustRun(projectA, "rename", "guide", "renamed", "--force")
			if restored {
				if data, err := os.ReadFile(filepath.Join(link, "SKILL.md")); err != nil || !strings.Contains(string(data), "name: renamed") {
					t.Fatalf("B's restored link did not follow forced rename: %q, %v", data, err)
				}
				if data, err := os.ReadFile(lkg); err != nil || !strings.Contains(string(data), `:"renamed"`) {
					t.Fatalf("snapshot did not follow rename: %s, %v", data, err)
				}
			}
			if err := command(projectA, "delete", "renamed"); err == nil || !strings.Contains(err.Error(), "link registry is incomplete") {
				t.Fatalf("forced rename lost the incomplete guard: %v", err)
			}
			mustRun(projectA, "delete", "renamed", "--force")
			if _, err := os.Stat(filepath.Join(path, "renamed")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("forced delete left the skill: %v", err)
			}
			for _, file := range []string{registry, lkg} {
				if data, err := os.ReadFile(file); err != nil || string(data) != "{\"incomplete\":true}\n" {
					t.Fatalf("%s lost incomplete state: %q, %v", file, data, err)
				}
			}
		})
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

func TestAgentsCommandReadOnly(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", "")
	t.Setenv("PATH", "")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0755); err != nil {
		t.Fatal(err)
	}
	storage := store.New(filepath.Join(t.TempDir(), "store"))

	var textOut, textErr bytes.Buffer
	if err := run([]string{"agents", "--dir", project, "--store", storage.Path}, &textOut, &textErr); err != nil {
		t.Fatalf("agents text mode: %v (stderr=%q)", err, textErr.String())
	}
	text := textOut.String()
	for _, col := range []string{"ID", "Name", "Status", "Evidence", "claude", "config"} {
		if !strings.Contains(text, col) {
			t.Fatalf("agents text output missing %q:\n%s", col, text)
		}
	}

	var jsonOut, jsonErr bytes.Buffer
	if err := run([]string{"agents", "--dir", project, "--store", storage.Path, "--json"}, &jsonOut, &jsonErr); err != nil {
		t.Fatalf("agents json mode: %v (stderr=%q)", err, jsonErr.String())
	}
	var detected []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &detected); err != nil {
		t.Fatalf("decode agents json: %v\n%s", err, jsonOut.String())
	}
	statuses := make(map[string]string, len(detected))
	for _, d := range detected {
		statuses[d.ID] = d.Status
	}
	if statuses["claude"] != "config" {
		t.Fatalf("claude status = %q, want config", statuses["claude"])
	}
	if statuses["codex"] != "not_installed" {
		t.Fatalf("codex status = %q, want not_installed", statuses["codex"])
	}
	if _, err := os.Stat(storage.Path); !os.IsNotExist(err) {
		t.Fatalf("store initialized by read-only agents command: %v", err)
	}
}

func TestIncludeUndetectedRejectedForList(t *testing.T) {
	var out, errOut bytes.Buffer
	err := run([]string{"--include-undetected", "list"}, &out, &errOut)
	var usage usageError
	if !errors.As(err, &usage) || !strings.Contains(err.Error(), "only supported") {
		t.Fatalf("expected command-specific usage error, got %v", err)
	}
}

func TestBatchShareDetectedDefaultAndCLIOutput(t *testing.T) {
	home, project, storePath := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "store")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", "")

	base := []string{"--store", storePath, "--dir", project}
	if err := run(append(base, "create", "guide"), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")

	var out bytes.Buffer
	if err := run(append(base, "share", "guide", "--agent", "all", "--scope", "project"), &out, io.Discard); err == nil || !strings.Contains(err.Error(), "no CLI agents detected") {
		t.Fatalf("zero detected share = %q, %v", out.String(), err)
	}

	out.Reset()
	if err := run(append(base, "unshare", "guide", "--agent", "all", "--scope", "project"), &out, io.Discard); err != nil || !strings.Contains(out.String(), "unshare guide: no managed links in project") {
		t.Fatalf("empty smart unshare output = %q, %v", out.String(), err)
	}

	if err := run(append(base, "share", "guide", "--agent", "pi", "--scope", "project"), io.Discard, io.Discard); err != nil {
		t.Fatalf("explicit undetected share failed: %v", err)
	}

	out.Reset()
	if err := run(append(base, "unshare", "guide", "--agent", "all", "--scope", "project"), &out, io.Discard); err != nil || !strings.Contains(out.String(), "pi: unlinked") {
		t.Fatalf("smart unshare output = %q, %v", out.String(), err)
	}

	for _, dir := range []string{
		filepath.Join(project, ".claude"),
		filepath.Join(project, ".cursor", "skills", "guide"),
	} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	cursorFile := filepath.Join(project, ".cursor", "skills", "guide", "SKILL.md")
	if err := os.WriteFile(cursorFile, []byte("local copy"), 0644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	err := run(append(base, "share", "guide", "--agent", "all", "--scope", "project"), &out, io.Discard)
	if err == nil || !strings.Contains(out.String(), "claude: linked") || !strings.Contains(out.String(), "cursor: error") {
		t.Fatalf("text partial share = %q, %v", out.String(), err)
	}
	if data, readErr := os.ReadFile(cursorFile); readErr != nil || string(data) != "local copy" {
		t.Fatalf("local copy modified: %q, %v", data, readErr)
	}

	out.Reset()
	err = run(append(base, "share", "guide", "--agent", "all", "--scope", "project", "--json"), &out, io.Discard)
	var results []struct{ Agent, Status, Error string }
	if decodeErr := json.Unmarshal(out.Bytes(), &results); err == nil || decodeErr != nil || len(results) != 3 {
		t.Fatalf("json partial share = %q, %v, %v", out.String(), err, decodeErr)
	}
	if results[0].Agent != "claude" || results[0].Status != "linked" ||
		results[1].Agent != "cursor" || results[1].Status != "error" || !strings.Contains(results[1].Error, "already exists") ||
		results[2].Agent != "pi" || results[2].Status != "linked" {
		t.Fatalf("unexpected json results: %+v", results)
	}
}

func TestUpdateRejectsMessageWithUpstream(t *testing.T) {
	o := commandOptions{upstream: true, message: "local"}
	err := o.run("update", []string{"guide"}, t.TempDir(), t.TempDir(), store.New(t.TempDir()), io.Discard, io.Discard)
	var usage usageError
	if !errors.As(err, &usage) {
		t.Fatalf("expected usage error, got %v", err)
	}
}

func TestUpdateUpstreamCLIOutcomes(t *testing.T) {
	root := t.TempDir()
	home, project, storePath := filepath.Join(root, "home"), filepath.Join(root, "project"), filepath.Join(root, "store")
	for _, dir := range []string{home, project} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	upstreamDir := filepath.Join(root, "upstream")
	gitUpstream := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", upstreamDir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(upstreamDir, 0755); err != nil {
		t.Fatal(err)
	}
	gitUpstream("init")
	gitUpstream("config", "--local", "user.name", "test")
	gitUpstream("config", "--local", "user.email", "test@local")
	gitUpstream("config", "--local", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(upstreamDir, "SKILL.md"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitUpstream("add", "SKILL.md")
	gitUpstream("commit", "-m", "Base")
	base := gitUpstream("rev-parse", "HEAD")

	args := []string{"--store", storePath, "--dir", project}
	for _, cmdArgs := range [][]string{
		{"create", "local"},
		{"install", upstreamDir, "--name", "guide"},
		{"install", upstreamDir, "--name", "pinned", "--ref", base},
	} {
		if err := run(append(append([]string{}, args...), cmdArgs...), io.Discard, io.Discard); err != nil {
			t.Fatalf("%v: %v", cmdArgs, err)
		}
	}

	if err := run(append(args, "update", "local", "--upstream"), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "no Git upstream") {
		t.Fatalf("local update --upstream = %v", err)
	}

	var out bytes.Buffer
	if err := run(append(args, "update", "guide", "--upstream"), &out, io.Discard); err != nil || !strings.Contains(out.String(), "guide is already up to date") {
		t.Fatalf("up_to_date text = %q, %v", out.String(), err)
	}

	out.Reset()
	if err := run(append(args, "update", "guide", "--upstream", "--json"), &out, io.Discard); err != nil {
		t.Fatalf("up_to_date json: %v", err)
	}
	var res struct {
		Outcome        string `json:"outcome"`
		PreviousCommit string `json:"previous_commit"`
		Commit         string `json:"commit"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Outcome != "up_to_date" {
		t.Fatalf("up_to_date json = %q, %+v, %v", out.String(), res, err)
	}

	out.Reset()
	if err := run(append(args, "update", "pinned", "--upstream"), &out, io.Discard); err != nil || !strings.Contains(out.String(), "pinned is pinned to") {
		t.Fatalf("pinned text = %q, %v", out.String(), err)
	}

	if err := os.WriteFile(filepath.Join(storePath, "guide", "SKILL.md"), []byte("dirty\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := run(append(args, "update", "guide", "--upstream"), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "unsaved") {
		t.Fatalf("dirty update --upstream = %v", err)
	}
	if err := run(append(args, "update", "guide", "--message", "local edit"), io.Discard, io.Discard); err != nil {
		t.Fatalf("local save failed: %v", err)
	}

	if err := os.WriteFile(filepath.Join(upstreamDir, "extra.txt"), []byte("from upstream\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitUpstream("add", "extra.txt")
	gitUpstream("commit", "-m", "Upstream 1")

	out.Reset()
	if err := run(append(args, "update", "guide", "--upstream"), &out, io.Discard); err != nil || !strings.Contains(out.String(), "Updated guide from source (") || !strings.Contains(out.String(), "->") {
		t.Fatalf("updated text = %q, %v", out.String(), err)
	}

	if err := os.WriteFile(filepath.Join(upstreamDir, "extra2.txt"), []byte("from upstream 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitUpstream("add", "extra2.txt")
	gitUpstream("commit", "-m", "Upstream 2")

	out.Reset()
	if err := run(append(args, "update", "guide", "--upstream", "--json"), &out, io.Discard); err != nil {
		t.Fatalf("updated json: %v", err)
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil || res.Outcome != "updated" || res.Commit == res.PreviousCommit {
		t.Fatalf("updated json = %q, %+v, %v", out.String(), res, err)
	}
}

func TestDoctorReportsSymlinkProbeFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Cleanup(store.SetSymlinkProbe(func() error { return errors.New("probe failed") }))
	var out bytes.Buffer
	_ = run([]string{"--store", filepath.Join(t.TempDir(), "store"), "doctor", "--json"}, &out, io.Discard)
	if !strings.Contains(out.String(), "symlink") || !strings.Contains(out.String(), "probe failed") {
		t.Fatalf("doctor output: %s", out.String())
	}
}

func TestDoctorPrintsIncompleteRegistryGuidance(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	missing := filepath.Join(t.TempDir(), "missing")
	data, err := json.Marshal(map[string]interface{}{"incomplete": true, missing: "guide"})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, ".lazyskill-links.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	args := []string{"--store", root, "--dir", t.TempDir(), "doctor"}
	if err = run(args, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Registry verification guide") || !strings.Contains(out.String(), "[missing]") {
		t.Fatalf("output: %s", out.String())
	}
	out.Reset()
	if err = run(append(args, "--json"), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var issues []store.DoctorIssue
	if err = json.Unmarshal(out.Bytes(), &issues); err != nil {
		t.Fatal(err)
	}
}

func TestListAndShowSurfaceVersionAndProvenance(t *testing.T) {
	home, project, storePath := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "store")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	installed := filepath.Join(project, ".agents", "skills", "guide")
	write(filepath.Join(installed, "SKILL.md"), "---\nname: guide\ndescription: d\nversion: 1.2.0\n---\n")
	lockPath := filepath.Join(project, "skills-lock.json")
	lock := `{"version":2,"skills":{"guide":{"source":"acme/skills","sourceType":"github","computedHash":"stale"}}}`
	write(lockPath, lock)
	call := func(args ...string) (string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		if err := run(append([]string{"--dir", project, "--store", storePath}, args...), &out, &stderr); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String(), stderr.String()
	}
	type report struct {
		Name, Description, Content, Version string
		InStore                             bool
		Installations                       []struct{ AgentID, Scope, Path string }
		Provenance                          *store.SkillProvenance
	}
	checkReport := func(got report) {
		t.Helper()
		if got.Name != "guide" || got.Description != "d" || got.Version != "1.2.0" || got.Content == "" ||
			len(got.Installations) == 0 || got.Provenance == nil ||
			got.Provenance.ManagedBy != "skills-project" || got.Provenance.Source != "acme/skills" ||
			got.Provenance.LockState != "modified" {
			t.Fatalf("report = %+v, provenance = %+v", got, got.Provenance)
		}
	}

	out, _ := call("list", "--json")
	var listed []report
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed) != 1 {
		t.Fatalf("list: %s, %v", out, err)
	}
	checkReport(listed[0])
	if !strings.Contains(out, `"managed_by":"skills-project"`) || !strings.Contains(out, `"lock_state":"modified"`) {
		t.Fatalf("list keys: %s", out)
	}

	for _, query := range []string{"guide", installed} {
		out, _ = call("show", query, "--json")
		var shown report
		if err := json.Unmarshal([]byte(out), &shown); err != nil {
			t.Fatalf("show: %s, %v", out, err)
		}
		if query == installed {
			if shown.Version != "1.2.0" || shown.Provenance == nil || shown.Provenance.ManagedBy != "skills-project" {
				t.Fatalf("show by path: %s", out)
			}
		} else {
			checkReport(shown)
		}
	}

	out, _ = call("list")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || strings.Join(strings.Fields(lines[0]), " ") != "Name Store Scopes Agents" ||
		strings.Join(strings.Fields(lines[1]), " ") != "guide no project Codex, .agents, Antigravity [v1.2.0] [skills:project]" {
		t.Fatalf("list text:\n%s", out)
	}
	if data, err := os.ReadFile(lockPath); err != nil || string(data) != lock {
		t.Fatalf("lockfile changed: %s, %v", data, err)
	}

	write(lockPath, "{broken")
	out, stderr := call("list")
	if !strings.Contains(out, "[v1.2.0]") || strings.Contains(out, "[skills:") || !strings.Contains(stderr, "invalid skills lockfile") {
		t.Fatalf("corrupt lock list: stdout=%q stderr=%q", out, stderr)
	}
	for _, args := range [][]string{{"list", "--json"}, {"show", "guide", "--json"}} {
		out, stderr = call(args...)
		if !strings.Contains(out, `"lock_warning":"invalid skills lockfile`) || !strings.Contains(stderr, "invalid skills lockfile") {
			t.Fatalf("%v: stdout=%q stderr=%q", args, out, stderr)
		}
	}
	if _, err := os.Stat(storePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store created by read-only commands: %v", err)
	}
}

func gitFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "mono")
	for path, content := range files {
		path = filepath.Join(repo, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init"}, {"config", "user.name", "test"}, {"config", "user.email", "test@local"}, {"add", "-A"}, {"commit", "-m", "base"}} {
		if output, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("local git %v: %s: %v", args, output, err)
		}
	}
	return repo
}

func TestInstallOneSkillOfARepository(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	repo := gitFixture(t, map[string]string{
		"skills/alpha/SKILL.md": "---\nname: alpha\n---\n",
		"skills/beta/SKILL.md":  "---\nname: beta\n---\n",
	})
	storage := filepath.Join(root, "s")
	cli := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(append([]string{"--dir", root, "--store", storage}, args...), &out, io.Discard)
		return out.String(), err
	}
	for _, args := range [][]string{{"list", "--skill", "alpha"}, {"version", "--skill", "alpha"}, {"update", "x", "--skill", "alpha"}, {"--skill", "alpha"}} {
		var usage usageError
		if _, err := cli(args...); !errors.As(err, &usage) || !strings.Contains(err.Error(), "--skill is only supported by install") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	var usage usageError
	if _, err := cli("install", repo); !errors.Is(err, store.ErrMultipleSkills) || errors.As(err, &usage) ||
		!strings.Contains(err.Error(), "alpha") || !strings.Contains(err.Error(), "beta") || !strings.Contains(err.Error(), "--skill") {
		t.Fatalf("ambiguous install: %v", err)
	}
	if out, err := cli("install", repo, "--skill", "alpha"); err != nil || out != "install alpha: ok\n" {
		t.Fatalf("install: %q %v", out, err)
	}
	if out, err := cli("install", repo, "--skill=beta", "--name", "other", "--ref", "HEAD"); err != nil || out != "install other: ok\n" {
		t.Fatalf("named install: %q %v", out, err)
	}
	for _, key := range []string{"alpha", "other"} {
		if _, err := os.Stat(filepath.Join(storage, key, "SKILL.md")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cli("install", ""); !errors.As(err, &usage) {
		t.Fatalf("empty source: %v", err)
	}
	if _, err := cli("install", repo, "--skill", "alpha", "--name", ".git"); !errors.As(err, &usage) {
		t.Fatalf("invalid name: %v", err)
	}
	if out, err := cli("install", "--help"); err != nil {
		t.Fatalf("help: %q %v", out, err)
	}
	if !strings.Contains(commandUsage["install"], "--skill NAME") {
		t.Fatalf("usage = %q", commandUsage["install"])
	}
}

func TestInstallRootRepositoryKeepsItsName(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	repo := gitFixture(t, map[string]string{"SKILL.md": "base\n"})
	var out bytes.Buffer
	args := []string{"--dir", root, "--store", filepath.Join(root, "s"), "--json", "install", repo}
	if err := run(args, &out, io.Discard); err != nil || !strings.Contains(out.String(), `"install mono: ok"`) {
		t.Fatalf("install: %q %v", out.String(), err)
	}
}

func TestImportRecordsSkillsLockSource(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_STATE_HOME", "")
	project := filepath.Join(root, "p")
	source := filepath.Join(project, ".agents", "skills", "guide")
	lock := `{"version":2,"skills":{"guide":{"source":"own/repo","sourceType":"github","skillPath":"skills/guide","computedHash":"x"}}}`
	for path, content := range map[string]string{
		filepath.Join(source, "SKILL.md"):          "---\nname: guide\n---\n",
		filepath.Join(project, "skills-lock.json"): lock,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	storage := store.New(filepath.Join(root, "s"))
	if err := run([]string{"--dir", project, "--store", storage.Path, "import", source, "--keep-copy"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	upstream, err := storage.Upstream("guide")
	if err != nil || upstream.URL != "https://github.com/own/repo.git" || upstream.SkillPath != "skills/guide/SKILL.md" || upstream.Source != "own/repo" {
		t.Fatalf("source = %+v, %v", upstream, err)
	}
	if data, err := os.ReadFile(filepath.Join(project, "skills-lock.json")); err != nil || string(data) != lock {
		t.Fatalf("lockfile changed: %q %v", data, err)
	}
}

func TestUpdateForceRequiresUpstream(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	base := []string{"--dir", t.TempDir(), "--store", filepath.Join(t.TempDir(), "s")}
	for _, args := range [][]string{
		{"update", "demo", "--force"},
		{"update", "demo", "--check", "--force"},
		{"update", "--check", "--all", "--force"},
		{"update", "demo", "--check", "--upstream", "--force"},
		{"list", "--force"},
	} {
		var usage usageError
		if err := run(append(append([]string{}, base...), args...), io.Discard, io.Discard); !errors.As(err, &usage) {
			t.Errorf("%v = %v, want a usage error", args, err)
		}
	}
	var usage usageError
	err := run(append(base, "update", "demo", "--upstream", "--force"), io.Discard, io.Discard)
	if !errors.Is(err, store.ErrNoUpstream) || errors.As(err, &usage) {
		t.Fatalf("update --upstream --force = %v", err)
	}
	if !strings.Contains(commandUsage["update"], "--upstream [--force]") {
		t.Fatalf("usage = %q", commandUsage["update"])
	}
}

func TestUpdateLockfileSkillCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("uses local Git repositories")
	}
	home, project, storage := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "s")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	repo := gitFixture(t, map[string]string{"skills/alpha/SKILL.md": "---\nname: alpha\n---\nbase\n"})
	installed := filepath.Join(project, ".agents", "skills", "alpha")
	if err := os.MkdirAll(installed, 0700); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(installed, "SKILL.md")
	if err := os.WriteFile(manifest, []byte("---\nname: alpha\n---\nbase\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hash, err := skillslock.ComputeSkillFolderHash(installed, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := skillslock.UpsertLocalLockEntries(project, map[string]skillslock.LocalLockEntry{"alpha": {
		Source: "own/repo", SourceType: store.SourceGit, SourceURL: repo, SkillPath: "skills/alpha/SKILL.md", ComputedHash: hash,
	}}); err != nil {
		t.Fatal(err)
	}
	lockPath := skillslock.LocalLockPath(project)
	original, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(repo, "skills", "alpha", "SKILL.md")
	if err := os.WriteFile(remote, []byte("---\nname: alpha\n---\nremote\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("git", "-C", repo, "commit", "-am", "remote").CombinedOutput(); err != nil {
		t.Fatalf("commit: %s: %v", output, err)
	}
	cli := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(append([]string{"--dir", project, "--store", storage}, args...), &out, io.Discard)
		return out.String(), err
	}

	if out, err := cli("update", "alpha", "--check"); err != nil || out != "alpha: update_available [skills:project]\n" {
		t.Fatalf("check one: %q %v", out, err)
	}
	if err := os.WriteFile(manifest, []byte("---\nname: alpha\n---\nmine\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := cli("update", "--check", "--all"); err != nil || out != "alpha: update_available [skills:project] [dirty]\n" {
		t.Fatalf("check all: %q %v", out, err)
	}
	out, err := cli("update", "--check", "--all", "--json")
	var checks []store.UpstreamCheckResult
	if err != nil || json.Unmarshal([]byte(out), &checks) != nil || len(checks) != 1 || checks[0].ManagedBy != store.ManagedBySkillsProject ||
		checks[0].LockScope != "project" || checks[0].LockState != skillslock.StateModified {
		t.Fatalf("check json: %q %v", out, err)
	}
	if data, err := os.ReadFile(lockPath); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("check changed the lockfile: %v", err)
	}
	if _, err := os.Stat(storage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check created the store: %v", err)
	}

	for _, args := range [][]string{{"update", "alpha", "--upstream"}, {"update", "--upstream", "--all"}} {
		out, err := cli(args...)
		if !errors.Is(err, store.ErrSkillDirty) || (args[2] == "--all" && out != "alpha: dirty [skills:project]\n") {
			t.Fatalf("%v: %q %v", args, out, err)
		}
		if data, err := os.ReadFile(manifest); err != nil || !strings.HasSuffix(string(data), "mine\n") {
			t.Fatalf("%v overwrote local edits: %q %v", args, data, err)
		}
	}
	if out, err := cli("update", "alpha", "--upstream", "--force"); err != nil || !strings.HasPrefix(out, "Updated alpha from source (") {
		t.Fatalf("forced: %q %v", out, err)
	}
	if data, err := os.ReadFile(manifest); err != nil || !strings.HasSuffix(string(data), "remote\n") {
		t.Fatalf("not updated: %q %v", data, err)
	}
	if out, err := cli("update", "--upstream", "--all"); err != nil || out != "alpha: up_to_date [skills:project]\n" {
		t.Fatalf("update all: %q %v", out, err)
	}
}

func TestSearchAndFindCLI(t *testing.T) {
	home, project, storage := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "s")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") == "nothing" {
			_, _ = w.Write([]byte(`{"skills":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"skills":[{"id":"own/repo/alpha","name":"alpha\u001b[31m","source":"own/repo","installs":7}]}`))
	}))
	defer server.Close()
	t.Setenv("SKILLS_API_URL", server.URL)
	cli := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(append([]string{"--dir", project, "--store", storage}, args...), &out, io.Discard)
		return out.String(), err
	}
	for _, command := range []string{"search", "find"} {
		out, err := cli(command, "react", "testing")
		if err != nil || !strings.Contains(out, "alpha  own/repo  7") || strings.Contains(out, "\x1b") {
			t.Fatalf("%s: %q %v", command, out, err)
		}
		out, err = cli(command, "react", "--owner", "Own", "--json")
		var result store.SearchResult
		if err != nil || json.Unmarshal([]byte(out), &result) != nil || result.Query != "react" || result.Owner != "own" ||
			len(result.Skills) != 1 || result.Skills[0].Name != "alpha" || result.ExactCount != 1 {
			t.Fatalf("%s json: %q %v", command, out, err)
		}
		if out, err := cli(command, "nothing"); err != nil || !strings.Contains(out, "No skills found") {
			t.Fatalf("%s empty: %q %v", command, out, err)
		}
		if out, err := cli(command, "--help"); err != nil {
			t.Fatalf("%s help: %q %v", command, out, err)
		}
	}
	for _, args := range [][]string{
		{"search"}, {"find"}, {"search", "  "}, {"search", "x", "--bad"}, {"search", "x", "--owner", "a b"}, {"search", "x", "--owner="},
		{"search", "x", "--target", "bad"}, {"search", "x", "--target", "skills"}, {"search", "x", "--force"},
		{"search", "x", "--skill", "a"}, {"list", "--owner", "own"},
	} {
		var usage usageError
		if _, err := cli(args...); !errors.As(err, &usage) {
			t.Errorf("%q = %v, want a usage error", args, err)
		}
	}
	// Searching only reads.
	for _, dir := range []string{home, project} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("%s changed: %v %v", dir, entries, err)
		}
	}
	if _, err := os.Stat(storage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("search created the store: %v", err)
	}
}

func TestInstallTargetsCLI(t *testing.T) {
	root := t.TempDir()
	home, project, storage := filepath.Join(root, "h"), filepath.Join(root, "p"), filepath.Join(root, "s")
	for _, dir := range []string{home, project} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", "")
	repo := gitFixture(t, map[string]string{
		"skills/alpha/SKILL.md": "---\nname: alpha\n---\n",
		"skills/beta/SKILL.md":  "---\nname: beta\n---\n",
	})
	cli := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(append([]string{"--dir", project, "--store", storage}, args...), &out, io.Discard)
		return out.String(), err
	}
	for _, args := range [][]string{
		{"install", repo, "--target", "bad"},
		{"install", repo, "--scope", "project"},
		{"install", repo, "--agent", "claude"},
		{"install", repo, "--force"},
		{"install", repo, "--skill", ""},
		{"install", repo, "--target", "skills", "--name", "x"},
		{"install", repo, "--target", "skills", "--agent", "bad"},
		{"install", repo, "--target", "skills", "--scope", "bad"},
		{"list", "--target", "skills"},
		{"update", "alpha", "--target", "store"},
		{"update", "--check", "--all", "--target", "store"},
		{"update", "alpha", "--check", "--scope", "bad"},
		{"update", "alpha", "--check", "--scope", "project", "--target", "store"},
	} {
		var usage usageError
		if _, err := cli(args...); !errors.As(err, &usage) {
			t.Errorf("%q = %v, want a usage error", args, err)
		}
	}

	out, err := cli("install", repo, "--target", "skills", "--scope", "project", "--agent", "claude", "--skill", "alpha,beta")
	if err != nil || !strings.Contains(out, "Installed alpha [skills:project]") || !strings.Contains(out, "Installed beta [skills:project]") || !strings.Contains(out, "claude: ") {
		t.Fatalf("skills install: %q %v", out, err)
	}
	installed := filepath.Join(project, ".agents", "skills", "alpha", "SKILL.md")
	if _, err := os.Stat(installed); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(storage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--target skills created the store: %v", err)
	}
	if err := os.WriteFile(installed, []byte("mine\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := cli("install", repo, "--target=skills", "--scope=project", "--agent=claude", "--skill=alpha"); !errors.Is(err, store.ErrSkillExists) {
		t.Fatalf("modified = %v", err)
	}
	out, err = cli("install", repo, "--target", "skills", "--scope", "project", "--agent", "claude", "--skill", "alpha", "--force", "--json")
	var results []store.SkillsInstallResult
	if err != nil || json.Unmarshal([]byte(out), &results) != nil || len(results) != 1 || results[0].Name != "alpha" ||
		len(results[0].Agents) != 1 || results[0].Agents[0].Agent != "claude" {
		t.Fatalf("forced: %q %v", out, err)
	}
	if data, err := os.ReadFile(installed); err != nil || !strings.Contains(string(data), "name: alpha") {
		t.Fatalf("not replaced: %q %v", data, err)
	}
	if out, err := cli("install", repo, "--target", "skills", "--skill", "beta", "--agent", "agents"); err != nil || !strings.Contains(out, "agents: shared") {
		t.Fatalf("global install: %q %v", out, err)
	}
	if lock, err := skillslock.ReadGlobalLock(home); err != nil || lock.Skills["beta"].Source != repo {
		t.Fatalf("global lock = %+v, %v", lock, err)
	}

	out, err = cli("install", repo, "--target", "store", "--skill", "alpha", "--skill", "beta")
	if err != nil || out != "install alpha, beta: ok\n" {
		t.Fatalf("store install: %q %v", out, err)
	}

	// The stored alpha and the project alpha are now independent skills.
	var usage usageError
	for _, args := range [][]string{{"update", "alpha", "--check"}, {"update", "alpha", "--upstream"}} {
		if _, err := cli(args...); !errors.As(err, &usage) || !strings.Contains(err.Error(), "ambiguous skill name") {
			t.Fatalf("%q = %v, want an ambiguity", args, err)
		}
	}
	for args, want := range map[string]string{
		"--target store":  "alpha: up_to_date\n",
		"--target skills": "alpha: no_source [skills:project]\n",
		"--scope global":  "",
	} {
		out, err := cli(append([]string{"update", "alpha", "--check"}, strings.Fields(args)...)...)
		if want == "" {
			if !errors.Is(err, store.ErrNoUpstream) {
				t.Fatalf("%s: %q %v", args, out, err)
			}
		} else if err != nil || out != want {
			t.Fatalf("%s: %q %v", args, out, err)
		}
	}
}
