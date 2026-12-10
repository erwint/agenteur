package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sort"
)

// inboxDelivers reports whether posting to this Claude Code session's inbox
// makes the session act on the message. That needs Claude Code 2.1.224 or
// later, which exports the socket, and a crossSessionInbound setting of
// "accept": "hold" parks messages for the user's approval and "refuse" drops
// them, both without telling the sender, so then the monitor delivers instead.
// A session that may bypass permissions holds them too, see mayBypass.
func inboxDelivers() bool {
	if os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET") == "" {
		return false
	}
	project := os.Getenv("CLAUDE_PROJECT_DIR")
	if project == "" {
		project, _ = os.Getwd()
	}
	policy, config := claudePolicyDir(), claudeConfigDir()
	return crossSessionInbound(policy, config, project) == "accept" &&
		!mayBypass(processArgs(claudePID()), policy, config, project)
}

// mayBypass reports whether a Claude Code session can run in
// bypassPermissions mode. Such a session holds a cross-session message for the
// user's approval unless its sender declares the same permission class, which
// only a host writing to Claude Code's stdin can do, not a socket client like
// agenteur (Claude Code 2.1.341). Other modes, auto and dontAsk included,
// deliver at once. The mode can change during a session, but it can only
// become bypassPermissions in a session started with one of the flags below or
// with defaultMode set to it, unless managed policy disables the mode.
func mayBypass(args []string, policyDir, configDir, projectDir string) bool {
	policy := policyFiles(policyDir)
	for _, p := range policy {
		var s struct {
			Permissions struct {
				Disable string `json:"disableBypassPermissionsMode"`
			} `json:"permissions"`
		}
		if readJSON(p, &s) && s.Permissions.Disable == "disable" {
			return false
		}
	}
	for i, a := range args {
		switch {
		case a == "--dangerously-skip-permissions", a == "--allow-dangerously-skip-permissions",
			a == "--permission-mode=bypassPermissions",
			a == "--permission-mode" && i+1 < len(args) && args[i+1] == "bypassPermissions":
			return true
		}
	}
	files := append(policy, filepath.Join(configDir, "settings.json"),
		filepath.Join(projectDir, ".claude", "settings.json"), filepath.Join(projectDir, ".claude", "settings.local.json"))
	for _, f := range files {
		var s struct {
			Permissions struct {
				DefaultMode string `json:"defaultMode"`
			} `json:"permissions"`
		}
		if readJSON(f, &s) && s.Permissions.DefaultMode == "bypassPermissions" {
			return true
		}
	}
	return false
}

func readJSON(path string, v any) bool {
	data, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(data, v) == nil
}

func policyFiles(policyDir string) []string {
	policy := []string{filepath.Join(policyDir, "managed-settings.json")}
	dropIns, _ := filepath.Glob(filepath.Join(policyDir, "managed-settings.d", "*.json"))
	sort.Strings(dropIns)
	return append(policy, dropIns...)
}

var inboundRank = map[string]int{"accept": 0, "hold": 1, "refuse": 2}

// crossSessionInbound resolves the setting the way Claude Code does: managed
// policy, then the user's settings, decide; project and local settings can
// only make it stricter. An unknown value counts as "hold", as in Claude Code.
// Settings passed on the command line (--settings) cannot be seen from here.
func crossSessionInbound(policyDir, configDir, projectDir string) string {
	policy := policyFiles(policyDir)
	value, set := "", false
	for i := len(policy) - 1; i >= 0 && !set; i-- {
		value, set = inboundSetting(policy[i])
	}
	if !set {
		value, set = inboundSetting(filepath.Join(configDir, "settings.json"))
	}
	if !set {
		value = "accept"
	}
	for _, name := range []string{"settings.local.json", "settings.json"} {
		if v, ok := inboundSetting(filepath.Join(projectDir, ".claude", name)); ok && inboundRank[v] > inboundRank[value] {
			value = v
		}
	}
	return value
}

func inboundSetting(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var s struct {
		Inbound json.RawMessage `json:"crossSessionInbound"`
	}
	if json.Unmarshal(data, &s) != nil || len(s.Inbound) == 0 || string(s.Inbound) == "null" {
		return "", false
	}
	var v string
	if json.Unmarshal(s.Inbound, &v) != nil {
		return "hold", true
	}
	if _, ok := inboundRank[v]; !ok {
		return "hold", true
	}
	return v, true
}

func claudeConfigDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

func claudePolicyDir() string {
	switch runtime.GOOS {
	case "darwin":
		return "/Library/Application Support/ClaudeCode"
	case "windows":
		return `C:\Program Files\ClaudeCode`
	default:
		return "/etc/claude-code"
	}
}
