package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// watch runs as a Claude Code plugin monitor, and under the agenteur pi
// extension, which passes each line to its session with pi.sendMessage.
// Claude Code turns each line it prints into a notification that wakes the
// session, so it prints nothing but events. Claude Code starts monitors without CLAUDE_PLUGIN_* variables but
// with the session's own CLAUDE_CODE_SESSION_ID and CLAUDE_PID, which
// join_session records for the agent.
func watch(b *Broker) error {
	sid, pid := watchedSession()
	if host() == "claude" {
		pid, _ = strconv.Atoi(os.Getenv("CLAUDE_PID"))
	}
	if sid == "" && pid == 0 {
		return errors.New("agenteur watch: not running inside a Claude Code or pi session")
	}
	// Report a closed stdout as a write error instead of dying on SIGPIPE, so
	// the event that failed to print is returned to the queue.
	signal.Ignore(syscall.SIGPIPE)
	// Where the session's inbox delivers, the MCP server posts events there
	// and the monitor only takes those it has left for inboxGrace, as when
	// the inbox refuses them or the MCP server has gone.
	var grace time.Duration
	if host() == "claude" && inboxDelivers() {
		grace = inboxGrace
	}
	seen := map[string]time.Time{}
	for {
		if err := watchPass(b, sid, pid, os.Stdout, grace, seen); err != nil && isWriteErr(err) {
			return err
		}
		time.Sleep(time.Second)
	}
}

// sessionStart runs as the plugins' SessionStart hook for resumed
// conversations, whose agent is still in a session but whose new process has
// not joined, and asks the agent to invoke the join skill again.
//
// Claude Code: a monitor started by a skill does not survive a restart, and
// joining starts agenteur watch anew. The hook is an asyncRewake hook: what it
// writes to wakeOut reaches the model at once, and wake reports that it
// should, which the caller signals with exit code 2. Interactive Claude Code
// ignores a SessionStart initialUserMessage, so that cannot do it.
//
// Codex: the hook's session_id is the thread ID. A SessionStart hook cannot
// start a turn, so the request goes to contextOut as additionalContext, which
// the model reads in the thread's next turn. Joining makes the thread's new
// agenteur process deliver to it.
func sessionStart(b *Broker, in io.Reader, wakeOut, contextOut io.Writer) (wake bool, err error) {
	var hook struct {
		SessionID string `json:"session_id"`
		Source    string `json:"source"`
	}
	if err := json.NewDecoder(in).Decode(&hook); err != nil {
		return false, err
	}
	if hook.Source != "resume" || hook.SessionID == "" {
		return false, nil
	}
	agents, err := b.ClaudeAgents(hook.SessionID, 0)
	if err != nil {
		return false, err
	}
	if len(agents) > 0 && inboxDelivers() {
		// The session's new MCP server delivers through its inbox.
		return false, nil
	}
	if len(agents) > 0 {
		a := agents[0]
		_, err = fmt.Fprintf(wakeOut, "This conversation was resumed. Its agent %q is still in agenteur session %q, but the event monitor stopped with the old process, so no messages or task updates reach it. Invoke the agenteur:join skill now with the arguments `%s %s` and no role, which keeps the current one, then tell the user in one line that you rejoined.\n", a.ID, a.Session, a.Session, a.ID)
		return err == nil, err
	}
	a, ok, err := b.ThreadAgent(hook.SessionID)
	if err != nil || !ok {
		return false, err
	}
	msg := fmt.Sprintf("This Codex thread was resumed. It is agent %q in agenteur session %q, but its new agenteur process has not joined, so messages and task updates for it may not arrive. Before anything else in your next turn, invoke the agenteur:join skill with the arguments `%s %s` and no role, which keeps the current one, then tell the user in one line that you rejoined.", a.ID, a.Session, a.Session, a.ID)
	return false, json.NewEncoder(contextOut).Encode(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "SessionStart", "additionalContext": msg}})
}

// codexHook runs as the Codex plugin's Stop and UserPromptSubmit hooks and
// hands the thread its agents' pending events. The hooks run inside the Codex
// process that hosts the thread, so they reach threads the app-server agenteur
// connects to does not host, such as those a Codex TUI runs in-process. Codex
// cannot be asked to start a turn from outside such a thread, so an idle one
// receives its events only at its next turn.
//
// event "stop": the events go to wakeOut and cont reports that the turn should
// continue with them, which the caller signals with exit code 2. event
// "prompt": they go to contextOut as additionalContext for the user's prompt.
// Events are claimed first, so they go out once across hooks and processes.
func codexHook(b *Broker, event string, in io.Reader, wakeOut, contextOut io.Writer) (cont bool, err error) {
	var hook struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(in).Decode(&hook); err != nil {
		return false, err
	}
	if hook.SessionID == "" || (event != "stop" && event != "prompt") {
		return false, nil
	}
	agents, err := b.ThreadAgents(hook.SessionID)
	if err != nil {
		return false, err
	}
	var lines []string
	for _, a := range agents {
		events, err := b.PendingEvents(a.Session, a.ID)
		if err != nil {
			return false, err
		}
		for _, e := range events {
			if ok, err := b.ClaimEvent(e); err == nil && ok {
				lines = append(lines, e.Line())
			}
		}
	}
	if len(lines) == 0 {
		return false, nil
	}
	text := strings.Join(lines, "\n")
	if event == "stop" {
		_, err = fmt.Fprintln(wakeOut, text)
		return err == nil, err
	}
	return false, json.NewEncoder(contextOut).Encode(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "UserPromptSubmit", "additionalContext": text}})
}

// inboxOnce delivers a Claude session's pending events through the session's
// own cross-session inbox (Claude Code 2.1.224 and later), which starts a turn
// when the session is idle and is read between tool calls when it is busy.
// The MCP server runs it, so a resumed conversation, whose new MCP server keeps
// the session ID, receives its events without joining again or starting the
// monitor. It records the same heartbeat as agenteur watch, so join_session
// and status see a delivery path. The events go out as one message, because
// the inbox refuses bursts.
func inboxOnce(b *Broker, sid string, pid int, post func(string) error) error {
	if err := b.WatcherSeen(sid, pid); err != nil {
		return err
	}
	agents, err := b.ClaudeAgents(sid, pid)
	if err != nil {
		return err
	}
	var claimed []Event
	var lines []string
	for _, a := range agents {
		events, err := b.PendingEvents(a.Session, a.ID)
		if err != nil {
			return err
		}
		for _, e := range events {
			if ok, err := b.ClaimEvent(e); err == nil && ok {
				claimed = append(claimed, e)
				lines = append(lines, e.Line())
			}
		}
	}
	if len(lines) == 0 {
		return nil
	}
	if err := post(strings.Join(lines, "\n")); err != nil {
		for _, e := range claimed {
			_ = b.UnclaimEvent(e)
		}
		return err
	}
	return nil
}

// postInbox writes text as a user message to a Claude Code session's inbox
// socket: an auth line with the session's token, then the message, one JSON
// object per line. The session closes the connection once it has read them.
func postInbox(socket, token, text string) error {
	c, err := net.DialTimeout("unix", socket, 5*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	enc := json.NewEncoder(c)
	if err := enc.Encode(map[string]string{"type": "auth", "token": token}); err != nil {
		return err
	}
	if err := enc.Encode(map[string]any{"type": "user", "message": map[string]string{"role": "user", "content": text}}); err != nil {
		return err
	}
	if u, ok := c.(*net.UnixConn); ok {
		_ = u.CloseWrite()
	}
	_, _ = io.Copy(io.Discard, c)
	return nil
}

// claudePID returns the Claude Code process an agenteur process runs under.
func claudePID() int {
	if pid, _ := strconv.Atoi(os.Getenv("CLAUDE_PID")); pid != 0 {
		return pid
	}
	return os.Getppid()
}

type writeErr struct{ error }

func isWriteErr(err error) bool {
	var w writeErr
	return errors.As(err, &w)
}

// inboxGrace is how long the monitor leaves an event to the session inbox.
const inboxGrace = 10 * time.Second

func watchOnce(b *Broker, sid string, pid int, w io.Writer) error {
	return watchPass(b, sid, pid, w, 0, nil)
}

// watchPass prints the session's pending events. With a grace period, it
// prints only events that seen says have been pending for at least that long.
func watchPass(b *Broker, sid string, pid int, w io.Writer, grace time.Duration, seen map[string]time.Time) error {
	// Lets join_session tell whether this session will see its events.
	if err := b.WatcherSeen(sid, pid); err != nil {
		return err
	}
	agents, err := b.ClaudeAgents(sid, pid)
	if err != nil {
		return err
	}
	pending := map[string]time.Time{}
	defer func() {
		if seen != nil {
			clear(seen)
			maps.Copy(seen, pending)
		}
	}()
	for _, a := range agents {
		events, err := b.PendingEvents(a.Session, a.ID)
		if err != nil {
			return err
		}
		for _, e := range events {
			if grace > 0 {
				first, ok := seen[e.Key()]
				if !ok {
					first = time.Now()
				}
				pending[e.Key()] = first
				if time.Since(first) < grace {
					continue
				}
			}
			if ok, err := b.ClaimEvent(e); err != nil || !ok {
				continue
			}
			if _, err := fmt.Fprintln(w, e.Line()); err != nil {
				_ = b.UnclaimEvent(e)
				return writeErr{err}
			}
		}
	}
	return nil
}
