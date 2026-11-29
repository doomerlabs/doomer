package doctor

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

func (c collector) antigravityHooks() []any {
	user, userGroups := antigravityHookConfig(c.home, filepath.Join(".gemini", "config", "hooks.json"), "user")
	project, projectGroups := antigravityHookConfig(c.repo, filepath.Join(".agents", "hooks.json"), "checkout")
	active, other := user, project
	if projectGroups != 0 || project["installation"] == "unreadable" {
		active, other = project, user
	}
	if _, err := exec.LookPath("agy"); err == nil || userGroups+projectGroups != 0 {
		active["active_profile_agent"] = "antigravity"
	}
	if userGroups+projectGroups > 1 {
		active["duplicate_installation"] = true
		active["other_hook_path"] = other["path"]
	}
	return []any{user, project}
}

func antigravityHookConfig(root, relative, scope string) (object, int) {
	path := filepath.Join(root, relative)
	result := object{"path": path, "scope": scope, "exists": false, "installation": "missing", "activation": "unverified"}
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return result, 0
	}
	result["exists"] = true
	var config map[string]json.RawMessage
	if err != nil || json.Unmarshal(readFile(root, relative), &config) != nil || config == nil {
		result["installation"] = "unreadable"
		return result, 0
	}
	type handler struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	active := 0
	for _, name := range []string{"doomer-node", "doomer-node-dev"} {
		if config[name] == nil {
			continue
		}
		var group struct {
			Enabled       *bool     `json:"enabled"`
			PreInvocation []handler `json:"PreInvocation"`
			PreToolUse    []struct {
				Matcher string
				Hooks   []handler
			} `json:"PreToolUse"`
			Stop []handler `json:"Stop"`
		}
		if json.Unmarshal(config[name], &group) != nil {
			result["installation"] = "partial"
			continue
		}
		matches := func(h handler, event string, timeout int) bool {
			args := strings.Fields(h.Command)
			return h.Type == "command" && h.Timeout == timeout && strings.Contains(h.Command, " watch agent ") &&
				slices.Contains(args, "--agent=antigravity") && slices.Contains(args, "--event="+event) &&
				slices.Contains(args, "--owner="+name)
		}
		if group.Enabled != nil && !*group.Enabled {
			if result["installation"] == "missing" {
				result["installation"] = "disabled"
			}
			continue
		}
		active++
		if len(group.PreInvocation) == 1 && matches(group.PreInvocation[0], "PreInvocation", 45) &&
			len(group.PreToolUse) == 1 && group.PreToolUse[0].Matcher == ".*" &&
			len(group.PreToolUse[0].Hooks) == 1 && matches(group.PreToolUse[0].Hooks[0], "PreToolUse", 25) &&
			len(group.Stop) == 1 && matches(group.Stop[0], "Stop", 60) {
			result["installation"] = "installed"
		} else if result["installation"] != "installed" {
			result["installation"] = "partial"
		}
	}
	return result, active
}
