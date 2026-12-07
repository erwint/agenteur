package main

import "os"

// host names the client that started this agenteur process, which decides
// how its agents receive events:
//
//   - claude: the session inbox, or the monitor the join skill starts.
//   - codex: thread/queue/add on the Codex app-server, from this process.
//   - pi: the agenteur pi extension, which runs agenteur watch for its
//     session and passes the session ID as AGENTEUR_PI_SESSION.
//   - opencode: POSTs to the opencode service, from this process. opencode
//     sets nothing that identifies it, so its config sets AGENTEUR_HOST.
//
// The explicit settings come first: pi or opencode started from a shell in
// Claude Code inherits that session's variables.
func host() string {
	switch h := setting("HOST"); {
	case h != "":
		return h
	case os.Getenv("AGENTEUR_PI_SESSION") != "":
		return "pi"
	case os.Getenv("CLAUDE_CODE_SESSION_ID") != "":
		return "claude"
	default:
		return "codex"
	}
}

// watchedSession returns the session and process agenteur watch serves: a pi
// session, or the Claude Code session the monitor runs in.
func watchedSession() (string, int) {
	if host() == "pi" {
		return os.Getenv("AGENTEUR_PI_SESSION"), 0
	}
	return os.Getenv("CLAUDE_CODE_SESSION_ID"), claudePID()
}
