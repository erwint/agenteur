package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeOpencode serves the synthetic-message endpoint of an opencode service
// and registers it in a service file, as opencode does.
func fakeOpencode(t *testing.T, status int) chan map[string]any {
	t.Helper()
	got := make(chan map[string]any, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["_path"], body["_auth"] = r.URL.Path, user+":"+pass
		got <- body
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "service.json")
	data, _ := json.Marshal(map[string]any{"id": "x", "version": "2.4.5", "url": srv.URL + "/", "pid": 1, "password": "secret"})
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTEUR_OPENCODE_SERVICE", file)
	return got
}

func TestOpencodeDelivery(t *testing.T) {
	got := fakeOpencode(t, http.StatusOK)
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if err := b.Join(Agent{Session: "s", ID: "oc", Kind: "opencode", ThreadID: "ses_1"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(Message{Session: "s", From: "peer", To: "oc", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(Message{Session: "s", From: "peer", To: "oc", Text: "again"}); err != nil {
		t.Fatal(err)
	}
	if err := deliverOpencode(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	r := <-got
	text, _ := r["text"].(string)
	if r["_path"] != "/api/session/ses_1/synthetic" || r["_auth"] != "opencode:secret" || r["delivery"] != "steer" || !strings.Contains(text, `from peer: "hello"`) || !strings.Contains(text, `from peer: "again"`) {
		t.Fatal(r)
	}
	if err := deliverOpencode(context.Background(), b); err != nil || len(got) != 0 {
		t.Fatalf("delivered twice: %v %d", err, len(got))
	}
	// Codex delivery never sees an opencode agent's session.
	if agents, err := b.CodexAgents(); err != nil || len(agents) != 0 {
		t.Fatal(agents, err)
	}
}

func TestOpencodeDeliveryFailureKeepsEvent(t *testing.T) {
	fakeOpencode(t, http.StatusNotFound)
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if err := b.Join(Agent{Session: "s", ID: "oc", Kind: "opencode", ThreadID: "ses_gone"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(Message{Session: "s", From: "peer", To: "oc", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := deliverOpencode(context.Background(), b); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("got %v", err)
	}
	if events, err := b.PendingEvents("s", "oc"); err != nil || len(events) != 1 {
		t.Fatal(events, err)
	}
}

func TestHost(t *testing.T) {
	for _, c := range []struct{ hostEnv, pi, claude, want string }{
		{"", "", "", "codex"},
		{"", "", "sid", "claude"},
		{"", "pi-1", "sid", "pi"},
		{"opencode", "", "sid", "opencode"},
	} {
		t.Setenv("AGENTEUR_HOST", c.hostEnv)
		t.Setenv("COAI_HOST", "")
		t.Setenv("AGENTEUR_PI_SESSION", c.pi)
		t.Setenv("CLAUDE_CODE_SESSION_ID", c.claude)
		if got := host(); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}
