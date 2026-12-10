package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestCrossSessionInbound(t *testing.T) {
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"unset", nil, "accept"},
		{"user hold", map[string]string{"user/settings.json": `{"crossSessionInbound":"hold"}`}, "hold"},
		{"invalid", map[string]string{"user/settings.json": `{"crossSessionInbound":"maybe"}`}, "hold"},
		{"policy wins", map[string]string{"policy/managed-settings.json": `{"crossSessionInbound":"accept"}`, "user/settings.json": `{"crossSessionInbound":"refuse"}`}, "accept"},
		{"drop-in wins", map[string]string{"policy/managed-settings.json": `{"crossSessionInbound":"accept"}`, "policy/managed-settings.d/10.json": `{"crossSessionInbound":"refuse"}`}, "refuse"},
		{"repo stricter", map[string]string{"user/settings.json": `{"crossSessionInbound":"accept"}`, "project/.claude/settings.local.json": `{"crossSessionInbound":"hold"}`}, "hold"},
		{"repo not looser", map[string]string{"user/settings.json": `{"crossSessionInbound":"refuse"}`, "project/.claude/settings.json": `{"crossSessionInbound":"accept"}`}, "refuse"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range c.files {
				write(filepath.Join(dir, name), body)
			}
			if got := crossSessionInbound(filepath.Join(dir, "policy"), filepath.Join(dir, "user"), filepath.Join(dir, "project")); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestWatchLeavesEventsToInbox(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if err := b.Join(Agent{Session: "s", ID: "me", ClaudeSession: "sid"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(Message{Session: "s", From: "peer", To: "me", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	seen := map[string]time.Time{}
	var out bytes.Buffer
	if err := watchPass(b, "sid", 0, &out, time.Hour, seen); err != nil || out.Len() != 0 || len(seen) != 1 {
		t.Fatalf("printed within grace: %q %v %v", out.String(), err, seen)
	}
	for k := range seen {
		seen[k] = time.Now().Add(-2 * time.Hour)
	}
	if err := watchPass(b, "sid", 0, &out, time.Hour, seen); err != nil || out.Len() == 0 {
		t.Fatalf("left after grace: %v", err)
	}
	if err := watchPass(b, "sid", 0, &out, time.Hour, seen); err != nil || len(seen) != 0 {
		t.Fatalf("delivered event still tracked: %v %v", err, seen)
	}
}

func TestMayBypass(t *testing.T) {
	cases := []struct {
		name  string
		args  []string
		files map[string]string
		want  bool
	}{
		{"default", []string{"claude"}, nil, false},
		{"other mode", []string{"claude", "--permission-mode", "auto"}, nil, false},
		{"skip flag", []string{"claude", "--dangerously-skip-permissions"}, nil, true},
		{"allow flag", []string{"claude", "--allow-dangerously-skip-permissions"}, nil, true},
		{"mode flag", []string{"claude", "--permission-mode", "bypassPermissions"}, nil, true},
		{"mode flag joined", []string{"claude", "--permission-mode=bypassPermissions"}, nil, true},
		{"user default", []string{"claude"}, map[string]string{"user/settings.json": `{"permissions":{"defaultMode":"bypassPermissions"}}`}, true},
		{"project default", []string{"claude"}, map[string]string{"project/.claude/settings.local.json": `{"permissions":{"defaultMode":"bypassPermissions"}}`}, true},
		{"policy disables", []string{"claude", "--dangerously-skip-permissions"}, map[string]string{"policy/managed-settings.d/10.json": `{"permissions":{"disableBypassPermissionsMode":"disable"}}`}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range c.files {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := mayBypass(c.args, filepath.Join(dir, "policy"), filepath.Join(dir, "user"), filepath.Join(dir, "project")); got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestProcessArgs(t *testing.T) {
	got := processArgs(os.Getpid())
	if !slices.Equal(got, os.Args) {
		t.Fatalf("got %q, want %q", got, os.Args)
	}
}
