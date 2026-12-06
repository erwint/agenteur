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
func inboxDelivers() bool {
	if os.Getenv("CLAUDE_CODE_MESSAGING_SOCKET") == "" {
		return false
	}
	project := os.Getenv("CLAUDE_PROJECT_DIR")
	if project == "" {
		project, _ = os.Getwd()
	}
	return crossSessionInbound(claudePolicyDir(), claudeConfigDir(), project) == "accept"
}

var inboundRank = map[string]int{"accept": 0, "hold": 1, "refuse": 2}

// crossSessionInbound resolves the setting the way Claude Code does: managed
// policy, then the user's settings, decide; project and local settings can
// only make it stricter. An unknown value counts as "hold", as in Claude Code.
// Settings passed on the command line (--settings) cannot be seen from here.
func crossSessionInbound(policyDir, configDir, projectDir string) string {
	policy := []string{filepath.Join(policyDir, "managed-settings.json")}
	dropIns, _ := filepath.Glob(filepath.Join(policyDir, "managed-settings.d", "*.json"))
	sort.Strings(dropIns)
	policy = append(policy, dropIns...)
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
