//go:build linux

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPTYChild(t *testing.T) {
	if os.Getenv("LAZYSKILL_PTY_CHILD") == "" {
		return
	}
	if err := run([]string{"--dir", os.Getenv("LAZYSKILL_PTY_DIR"), "--store", os.Getenv("LAZYSKILL_PTY_STORE")}, os.Stdout, os.Stderr); err != nil {
		t.Fatal(err)
	}
}

func TestTUIRealPTY(t *testing.T) {
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("util-linux script not installed")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	path := filepath.Join(root, "store")
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, script, "-q", "-e", "-E", "never", "-c",
		`stty raw -echo rows 26 cols 100; exec "$LAZYSKILL_PTY_EXE" -test.run '^TestPTYChild$'`, "/dev/null")
	cmd.Env = append(os.Environ(), "TERM=xterm-256color", "HOME="+root, "LAZYSKILL_PTY_CHILD=1",
		"LAZYSKILL_PTY_EXE="+exe, "LAZYSKILL_PTY_DIR="+root, "LAZYSKILL_PTY_STORE="+path)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		cmd.Wait()
	}()
	chunks := make(chan string, 32)
	go func() {
		defer close(chunks)
		data := make([]byte, 4096)
		for {
			n, err := output.Read(data)
			if n > 0 {
				select {
				case chunks <- string(data[:n]):
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	waitFor := func(want string) {
		t.Helper()
		var got strings.Builder
		for {
			select {
			case chunk, ok := <-chunks:
				got.WriteString(chunk)
				if strings.Contains(got.String(), want) {
					return
				}
				if !ok {
					t.Fatalf("PTY exited before %q: %q", want, got.String())
				}
			case <-ctx.Done():
				t.Fatalf("PTY did not render %q: %q", want, got.String())
			}
		}
	}
	send := func(keys string) {
		t.Helper()
		if _, err := io.WriteString(input, keys); err != nil {
			t.Fatal(err)
		}
	}
	waitFor("No skills found")
	send("n")
	waitFor("New skill")
	for _, key := range "guide" {
		send(string(key))
	}
	send("\r")
	waitFor("Created guide")
	if _, err := os.Stat(filepath.Join(path, "guide", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	send("4")
	send("q")
	input.Close()
}
