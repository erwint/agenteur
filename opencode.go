package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// opencode (V2) runs one background service per user, which the TUI starts
// or joins and which runs the MCP servers. It registers itself in
// $XDG_STATE_HOME/opencode/service.json with its URL and a password for HTTP
// Basic auth (user "opencode"). POST /api/session/:id/synthetic adds text the
// model reads as user input: it starts a turn in an idle session, and with
// delivery "steer" a busy one reads it before its next model call.

type opencodeService struct {
	URL, Password string
}

func opencodeServiceFile() string {
	if f := setting("OPENCODE_SERVICE"); f != "" {
		return f
	}
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home, _ := os.UserHomeDir()
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "opencode", "service.json")
}

func findOpencodeService() (opencodeService, error) {
	var s opencodeService
	data, err := os.ReadFile(opencodeServiceFile())
	if err != nil {
		return s, fmt.Errorf("opencode service not found (a TUI started with --standalone has none): %w", err)
	}
	var info struct {
		URL      string `json:"url"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return s, fmt.Errorf("opencode service registration: %w", err)
	}
	if info.URL == "" {
		return s, errors.New("opencode service registration has no url")
	}
	return opencodeService{URL: strings.TrimRight(info.URL, "/"), Password: info.Password}, nil
}

// postOpencode adds text to an opencode session as a synthetic message.
func postOpencode(ctx context.Context, s opencodeService, session, text string) error {
	body, _ := json.Marshal(map[string]any{"text": text, "delivery": "steer"})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+"/api/session/"+url.PathEscape(session)+"/synthetic", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("opencode", s.Password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("opencode service: %s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}

// opencodeSession returns the opencode session a tool call comes from.
func opencodeSession(req *mcp.CallToolRequest) string {
	if req != nil && req.Params != nil {
		if id, _ := req.Params.Meta["ai.opencode/sessionID"].(string); id != "" {
			return id
		}
	}
	return ""
}

// deliverOpencode sends the pending events of every opencode agent, each
// agent's as one message. The service runs one MCP process per directory, or
// one for all of them, and keeps its sessions across restarts, so delivering
// for all agents reaches sessions that joined through another process, or
// before the service restarted, without joining again. Events are claimed, so
// several processes deliver nothing twice.
func deliverOpencode(ctx context.Context, b *Broker) error {
	agents, err := b.OpencodeAgents()
	if err != nil || len(agents) == 0 {
		return err
	}
	s, err := findOpencodeService()
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range agents {
		events, err := b.PendingEvents(a.Session, a.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var claimed []Event
		var lines []string
		for _, e := range events {
			if ok, err := b.ClaimEvent(e); err == nil && ok {
				claimed = append(claimed, e)
				lines = append(lines, e.Line())
			}
		}
		if len(lines) == 0 {
			continue
		}
		if err := postOpencode(ctx, s, a.ThreadID, strings.Join(lines, "\n")); err != nil {
			for _, e := range claimed {
				_ = b.UnclaimEvent(e)
			}
			errs = append(errs, fmt.Errorf("agent %s: %w", a.ID, err))
		}
	}
	return errors.Join(errs...)
}
