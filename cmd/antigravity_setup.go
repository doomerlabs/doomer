package cmd

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
)

const antigravityProjectHookPath = ".agents/hooks.json"

func isAntigravityHookFile(file string) bool {
	return filepath.Base(file) == "hooks.json" && (filepath.Base(filepath.Dir(file)) == ".agents" ||
		filepath.Base(filepath.Dir(file)) == "config" && filepath.Base(filepath.Dir(filepath.Dir(file))) == ".gemini")
}

var antigravityEvents = []struct {
	name    string
	timeout int
	grouped bool
}{
	{"PreInvocation", 45, false},
	{"PreToolUse", 25, true},
	{"Stop", 60, false},
}

func mergeAntigravityHooks(config npmJSONObject, owner, command string) (bool, error) {
	name := owner[len("--owner="):]
	existing, present := config[name]
	var enabled any
	if present {
		group, ok := existing.(npmJSONObject)
		if !ok {
			return false, fmt.Errorf("invalid Antigravity %s hook group", name)
		}
		// Only replace the manager's own group. Refuse a name collision.
		enabled = group["enabled"]
		if enabled != nil {
			if _, valid := enabled.(bool); !valid {
				return false, fmt.Errorf("invalid Antigravity %s hook activation", name)
			}
		}
		for key := range group {
			if key != "enabled" && key != "PreInvocation" && key != "PreToolUse" && key != "Stop" {
				return false, fmt.Errorf("unexpected Antigravity hook setting %s in %s", key, name)
			}
		}
		for _, event := range antigravityEvents {
			if _, exists := group[event.name]; !exists {
				continue
			}
			entries, ok := npmObjects(group[event.name])
			if !ok {
				return false, fmt.Errorf("invalid Antigravity %s hooks", event.name)
			}
			for _, entry := range entries {
				handlers := []npmJSONObject{entry}
				if event.grouped {
					handlers, ok = npmObjects(entry["hooks"])
				}
				for _, handler := range handlers {
					ok = ok && npmOwnsHook(handler, owner)
				}
				if !ok {
					return false, fmt.Errorf("Antigravity hook group %s contains a command owned by another installer", name)
				}
			}
		}
	}
	if command == "" {
		return false, nil
	}
	group := npmJSONObject{}
	if enabled != nil {
		group["enabled"] = enabled
	}
	for _, event := range antigravityEvents {
		handler := npmJSONObject{"type": "command", "command": command + " --event=" + event.name, "timeout": json.Number(strconv.Itoa(event.timeout))}
		if event.grouped {
			group[event.name] = []any{npmJSONObject{"matcher": ".*", "hooks": []any{handler}}}
		} else {
			group[event.name] = []any{handler}
		}
	}
	if reflect.DeepEqual(existing, group) {
		return false, nil
	}
	config[name] = group
	return true, nil
}
