package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestMessageEventDeliveredOnce(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if err := b.Send(Message{Session: "s", From: "a", To: "b", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	events, err := b.PendingEvents("s", "b")
	if err != nil || len(events) != 1 || events[0].From != "a" || events[0].Text != "hi" {
		t.Fatalf("%v %v", events, err)
	}
	if ok, err := b.ClaimEvent(events[0]); !ok || err != nil {
		t.Fatalf("first claim: %v %v", ok, err)
	}
	if ok, _ := b.ClaimEvent(events[0]); ok {
		t.Fatal("event claimed twice")
	}
	if events, _ = b.PendingEvents("s", "b"); len(events) != 0 {
		t.Fatal(events)
	}
}

func TestTaskEventsFollowLifecycle(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	id, err := b.Start(Task{Session: "s", From: "req", To: "work", Description: "build it"})
	if err != nil {
		t.Fatal(err)
	}
	if events, _ := b.PendingEvents("s", "req"); len(events) != 0 {
		t.Fatal("requester notified of its own assignment")
	}
	events, _ := b.PendingEvents("s", "work")
	if len(events) != 1 || events[0].Status != "pending" || events[0].From != "req" || events[0].Text != "build it" {
		t.Fatal(events)
	}
	if ok, _ := b.ClaimEvent(events[0]); !ok {
		t.Fatal("assignment not claimed")
	}
	if err := b.ClaimTask(id); err != nil {
		t.Fatal(err)
	}
	if events, _ := b.PendingEvents("s", "work"); len(events) != 0 {
		t.Fatal(events)
	}
	if err := b.Complete(id, "built"); err != nil {
		t.Fatal(err)
	}
	events, _ = b.PendingEvents("s", "req")
	if len(events) != 1 || events[0].Status != "completed" || events[0].From != "work" || events[0].Text != "built" {
		t.Fatal(events)
	}
	if events[0].Key() != "agenteur-task-"+id+"-completed" {
		t.Fatal(events[0].Key())
	}
	if ok, _ := b.ClaimEvent(events[0]); !ok {
		t.Fatal("completion not claimed")
	}
	if err := b.UnclaimEvent(events[0]); err != nil {
		t.Fatal(err)
	}
	if events, _ = b.PendingEvents("s", "req"); len(events) != 1 {
		t.Fatal("unclaimed event not pending again")
	}
}

func TestMigrationDoesNotReplayHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TABLE agents(session TEXT,id TEXT,kind TEXT,cwd TEXT,thread_id TEXT,socket TEXT,joined TEXT,PRIMARY KEY(session,id));
		CREATE TABLE messages(id TEXT PRIMARY KEY,session TEXT,sender TEXT,recipient TEXT,text TEXT,created TEXT,acked INTEGER DEFAULT 0);
		CREATE TABLE tasks(id TEXT PRIMARY KEY,session TEXT,sender TEXT,recipient TEXT,description TEXT,status TEXT,result TEXT,created TEXT,updated TEXT);
		INSERT INTO messages VALUES('1','s','a','b','old','2026-01-01T00:00:00Z',0);
		INSERT INTO tasks VALUES('2','s','b','a','old','completed','r','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	b := NewBroker(path)
	for _, agent := range []string{"a", "b"} {
		if events, err := b.PendingEvents("s", agent); err != nil || len(events) != 0 {
			t.Fatalf("%s: %v %v", agent, events, err)
		}
	}
	// Reopening an already migrated database is a no-op.
	NewBroker(path)
}

func TestClaudeSessionFollowsLatestJoin(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	for _, a := range []Agent{
		{Session: "s", ID: "old", ClaudeSession: "sid", ClaudePID: 7},
		{Session: "s", ID: "other", ClaudeSession: "other-sid", ClaudePID: 8},
		{Session: "s", ID: "new", ClaudeSession: "sid", ClaudePID: 7},
	} {
		if err := b.Join(a); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []struct {
		sid string
		pid int
	}{{"sid", 0}, {"", 7}} {
		agents, err := b.ClaudeAgents(q.sid, q.pid)
		if err != nil || len(agents) != 1 || agents[0].ID != "new" {
			t.Fatalf("%v: %v %v", q, agents, err)
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestWatchPrintsEventLines(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if err := b.Join(Agent{Session: "s", ID: "me", ClaudeSession: "sid"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(Message{Session: "s", From: "peer", To: "me", Text: "two\nlines"}); err != nil {
		t.Fatal(err)
	}
	if err := watchOnce(b, "sid", 0, failWriter{}); !isWriteErr(err) {
		t.Fatalf("got %v", err)
	}
	var out bytes.Buffer
	if err := watchOnce(b, "sid", 0, &out); err != nil {
		t.Fatal(err)
	}
	line := out.String()
	if strings.Count(line, "\n") != 1 || !strings.HasPrefix(line, "agenteur message ") || !strings.Contains(line, `from peer: "two\nlines"`) {
		t.Fatalf("%q", line)
	}
	out.Reset()
	if err := watchOnce(b, "sid", 0, &out); err != nil || out.Len() != 0 {
		t.Fatalf("redelivered: %q %v", out.String(), err)
	}
}

func TestJoinSeesRunningWatcher(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if ok, _ := b.Watching("sess", 42); ok {
		t.Fatal("watching before any watcher ran")
	}
	if err := watchOnce(b, "", 42, io.Discard); err != nil {
		t.Fatal(err)
	}
	if ok, _ := b.Watching("sess", 42); !ok {
		t.Fatal("watcher for the same Claude process not seen")
	}
	if ok, _ := b.Watching("other", 7); ok {
		t.Fatal("another Claude session counted as watched")
	}
}

func TestLeaveStopsDelivery(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if err := b.Join(Agent{ID: "a", Session: "s", ClaudePID: 42}); err != nil {
		t.Fatal(err)
	}
	if err := b.Send(Message{Session: "s", From: "b", To: "a", Text: "before"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Leave("s", "a"); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := watchOnce(b, "", 42, &out); err != nil || out.Len() != 0 {
		t.Fatalf("delivered after leaving: %q %v", out.String(), err)
	}
	if err := b.Leave("s", "a"); err == nil {
		t.Fatal("leaving twice reported success")
	}
}

func TestOthersHearJoinsRoleChangesAndLeaves(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if err := b.Join(Agent{ID: "web", Session: "s", ClaudePID: 42}); err != nil {
		t.Fatal(err)
	}
	lines := func() string {
		var out strings.Builder
		if err := watchOnce(b, "", 42, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	steps := []struct {
		do   func() error
		want string
	}{
		{func() error { return b.Join(Agent{ID: "api", Session: "s", Role: "owns the REST API"}) }, `agenteur agent api joined session "s" with role: "owns the REST API"` + "\n"},
		{func() error { return b.Join(Agent{ID: "api", Session: "s"}) }, ""},
		{func() error { return b.Join(Agent{ID: "api", Session: "s", Role: "owns the REST API"}) }, ""},
		{func() error { return b.Join(Agent{ID: "api", Session: "s", Role: "reviews"}) }, `agenteur agent api in session "s" changed its role to: "reviews"` + "\n"},
		{func() error { return b.Leave("s", "api") }, `agenteur agent api left session "s"` + "\n"},
	}
	for i, st := range steps {
		if err := st.do(); err != nil {
			t.Fatal(err)
		}
		if got := lines(); got != st.want {
			t.Fatalf("step %d: got %q, want %q", i, got, st.want)
		}
	}
	if m, _ := b.Messages("s", "web"); len(m) != 0 {
		t.Fatalf("notices in inbox: %v", m)
	}
	if st, _ := b.Snapshot("s"); len(st.Messages) != 0 {
		t.Fatalf("notices in session history: %v", st.Messages)
	}
}

func TestListAgentsGroupsSessionsAndShowsMonitors(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	defer b.db.Close()
	for _, a := range []Agent{
		{ID: "web", Session: "s", Kind: "claude", ClaudePID: 42, Role: "owns the web frontend"},
		{ID: "gone", Session: "s", Kind: "claude", ClaudePID: 43},
		{ID: "api", Session: "t", Kind: "codex"},
	} {
		if err := b.Join(a); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.WatcherSeen("", 42); err != nil {
		t.Fatal(err)
	}
	all, err := participants(b, "")
	if err != nil || len(all) != 2 || all[0]["session"] != "s" || all[1]["session"] != "t" {
		t.Fatalf("%v %v", all, err)
	}
	s := all[0]["agents"].([]map[string]any)
	if len(s) != 2 || s[0]["agent"] != "web" || s[0]["role"] != "owns the web frontend" || s[0]["events_monitor"] != true || s[1]["events_monitor"] != false {
		t.Fatal(s)
	}
	if _, ok := all[1]["agents"].([]map[string]any)[0]["events_monitor"]; ok {
		t.Fatal("codex agent reported a Claude monitor")
	}
	one, err := participants(b, "t")
	if err != nil || len(one) != 1 || one[0]["session"] != "t" {
		t.Fatalf("%v %v", one, err)
	}
	none, err := participants(b, "missing")
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("%v %v", none, err)
	}
}

func TestSessionStartRejoinsResumedSession(t *testing.T) {
	t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", "")
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if err := b.Join(Agent{Session: "s", ID: "me", ClaudeSession: "sid", ClaudePID: 7}); err != nil {
		t.Fatal(err)
	}
	hook := func(input string) (bool, string) {
		var out, context bytes.Buffer
		wake, err := sessionStart(b, strings.NewReader(input), &out, &context)
		if err != nil {
			t.Fatal(err)
		}
		if context.Len() != 0 {
			t.Fatalf("%s: context for a Claude session: %q", input, context.String())
		}
		return wake, out.String()
	}
	if wake, got := hook(`{"session_id":"sid","source":"resume"}`); !wake || !strings.Contains(got, "agenteur:join skill") || !strings.Contains(got, "`s me`") {
		t.Fatalf("%v %q", wake, got)
	}
	// A new conversation, and one that never joined, are left alone.
	for _, input := range []string{`{"session_id":"sid","source":"startup"}`, `{"session_id":"other","source":"resume"}`} {
		if wake, got := hook(input); wake || got != "" {
			t.Fatalf("%s: %v %q", input, wake, got)
		}
	}
	// A session with an inbox gets its events from its new MCP server.
	t.Setenv("CLAUDE_CODE_MESSAGING_SOCKET", "/some/socket")
	config, project := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("CLAUDE_PROJECT_DIR", project)
	if wake, got := hook(`{"session_id":"sid","source":"resume"}`); wake || got != "" {
		t.Fatalf("with inbox: %v %q", wake, got)
	}
	// Unless the session holds inbox messages: then the monitor must come back.
	if err := os.WriteFile(filepath.Join(config, "settings.json"), []byte(`{"crossSessionInbound":"hold"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if wake, got := hook(`{"session_id":"sid","source":"resume"}`); !wake || got == "" {
		t.Fatalf("holding inbox: %v %q", wake, got)
	}
}

// fakeInbox listens like a Claude Code session inbox and returns the JSON
// lines of each connection.
func fakeInbox(t *testing.T) (string, chan []string) {
	dir, err := os.MkdirTemp("", "agenteur-inbox-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	// macOS Unix socket paths have a small length limit.
	socket := filepath.Join(dir, "s")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	got := make(chan []string, 10)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			data, _ := io.ReadAll(c)
			c.Close()
			got <- strings.Split(strings.TrimSpace(string(data)), "\n")
		}
	}()
	return socket, got
}

// The MCP server posts a Claude session's events to its inbox as one message
// after authenticating, and once only; a failed post returns them to the queue.
func TestInboxDelivery(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	if err := b.Join(Agent{Session: "s", ID: "me", ClaudeSession: "sid", ClaudePID: 7}); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"one", "two"} {
		if err := b.Send(Message{Session: "s", From: "x", To: "me", Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	if err := inboxOnce(b, "sid", 8, func(string) error { return errors.New("gone") }); err == nil {
		t.Fatal("post error not returned")
	}
	socket, got := fakeInbox(t)
	post := func(text string) error { return postInbox(socket, "tok", text) }
	if err := inboxOnce(b, "sid", 8, post); err != nil {
		t.Fatal(err)
	}
	lines := <-got
	var auth map[string]string
	var msg struct {
		Type    string
		Message struct{ Role, Content string }
	}
	if len(lines) != 2 || json.Unmarshal([]byte(lines[0]), &auth) != nil || json.Unmarshal([]byte(lines[1]), &msg) != nil {
		t.Fatalf("%q", lines)
	}
	if auth["type"] != "auth" || auth["token"] != "tok" || msg.Type != "user" || msg.Message.Role != "user" || !strings.Contains(msg.Message.Content, `"one"`) || !strings.Contains(msg.Message.Content, `"two"`) {
		t.Fatalf("%q", lines)
	}
	if err := inboxOnce(b, "sid", 8, post); err != nil {
		t.Fatal(err)
	}
	select {
	case again := <-got:
		t.Fatalf("delivered twice: %q", again)
	case <-time.After(100 * time.Millisecond):
	}
	if ok, _ := b.Watching("sid", 0); !ok {
		t.Fatal("no heartbeat for join_session and status")
	}
}

// A resumed Codex thread gets the request to rejoin as additionalContext on
// stdout, since a Codex SessionStart hook cannot start a turn, and the hook
// exits 0. It names the agent that joined from the thread last.
func TestSessionStartAsksResumedCodexThreadToRejoin(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	for _, a := range []Agent{{Session: "old", ID: "cx", ThreadID: "thread-1"}, {Session: "new", ID: "cx", ThreadID: "thread-1"}} {
		if err := b.Join(a); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	var wakeOut, context bytes.Buffer
	wake, err := sessionStart(b, strings.NewReader(`{"session_id":"thread-1","source":"resume"}`), &wakeOut, &context)
	if err != nil || wake || wakeOut.Len() != 0 {
		t.Fatalf("%v %v %q", wake, err, wakeOut.String())
	}
	var out struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(context.Bytes(), &out); err != nil {
		t.Fatalf("%v: %q", err, context.String())
	}
	if out.HookSpecificOutput.HookEventName != "SessionStart" || !strings.Contains(out.HookSpecificOutput.AdditionalContext, "agenteur:join skill") || !strings.Contains(out.HookSpecificOutput.AdditionalContext, "`new cx`") {
		t.Fatalf("%+v", out)
	}
	context.Reset()
	if _, err := sessionStart(b, strings.NewReader(`{"session_id":"thread-2","source":"resume"}`), &wakeOut, &context); err != nil || context.Len() != 0 {
		t.Fatalf("unknown thread: %v %q", err, context.String())
	}
}

// The Codex hooks hand a thread its agents' pending events, in every session
// the thread joined: Stop continues the turn with them (exit 2, stderr), and
// UserPromptSubmit adds them to the prompt as additionalContext. Each event
// goes out once.
func TestCodexHookDeliversToThread(t *testing.T) {
	b := NewBroker(filepath.Join(t.TempDir(), "state.db"))
	for _, a := range []Agent{{Session: "a", ID: "cx", ThreadID: "thread-1"}, {Session: "b", ID: "cx", ThreadID: "thread-1"}, {Session: "a", ID: "other", ThreadID: "thread-2"}} {
		if err := b.Join(a); err != nil {
			t.Fatal(err)
		}
	}
	// Joining queued notices; deliver them so only the messages below remain.
	for _, a := range []Agent{{Session: "a", ID: "cx"}, {Session: "b", ID: "cx"}, {Session: "a", ID: "other"}} {
		events, _ := b.PendingEvents(a.Session, a.ID)
		for _, e := range events {
			_, _ = b.ClaimEvent(e)
		}
	}
	hook := func(event string) (bool, string, string) {
		var wake, context bytes.Buffer
		cont, err := codexHook(b, event, strings.NewReader(`{"session_id":"thread-1","hook_event_name":"Stop"}`), &wake, &context)
		if err != nil {
			t.Fatal(err)
		}
		return cont, wake.String(), context.String()
	}
	for _, m := range []Message{{Session: "a", From: "x", To: "cx", Text: "one"}, {Session: "b", From: "x", To: "cx", Text: "two"}, {Session: "a", From: "x", To: "other", Text: "not mine"}} {
		if err := b.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	cont, wake, context := hook("stop")
	if !cont || context != "" || !strings.Contains(wake, `"one"`) || !strings.Contains(wake, `"two"`) || strings.Contains(wake, "not mine") {
		t.Fatalf("stop: %v %q %q", cont, wake, context)
	}
	if cont, wake, context := hook("stop"); cont || wake != "" || context != "" {
		t.Fatalf("delivered twice: %v %q %q", cont, wake, context)
	}
	if err := b.Send(Message{Session: "a", From: "x", To: "cx", Text: "three"}); err != nil {
		t.Fatal(err)
	}
	cont, wake, context = hook("prompt")
	var out struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(context), &out); cont || wake != "" || err != nil || out.HookSpecificOutput.HookEventName != "UserPromptSubmit" || !strings.Contains(out.HookSpecificOutput.AdditionalContext, `"three"`) {
		t.Fatalf("prompt: %v %q %q %v", cont, wake, context, err)
	}
	if events, _ := b.PendingEvents("a", "other"); len(events) != 1 {
		t.Fatalf("other thread's event: %v", events)
	}
}
