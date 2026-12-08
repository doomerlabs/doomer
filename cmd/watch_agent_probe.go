package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/doomerlabs/doomer/internal/doctor"
	"github.com/doomerlabs/doomer/internal/livewatch"
	watching "github.com/doomerlabs/doomer/internal/watch"
	"github.com/spf13/cobra"
)

type watchStartupProbe struct {
	doctor.SessionResult
	Targets []string `json:"targets,omitempty"`
}

func runAgentSessionProbe(c *cobra.Command, home, agent, directory, session string) map[string]any {
	ctx, cancel := context.WithTimeout(c.Context(), 25*time.Second)
	defer cancel()
	result := doctor.SessionCheck("workspace_unavailable")
	directory, err := filepath.EvalSymlinks(directory)
	if err == nil && filepath.IsAbs(directory) {
		if info, err := os.Stat(directory); err == nil && info.IsDir() {
			probe := probeWatchStartup(ctx, c, home, agent, directory)
			result = probe.SessionResult
			if agent == "codex" && result.Code == "watcher_ready" {
				for _, target := range probe.Targets {
					recordCodexDoctorReceipt(ctx, home, target, hookIdentity{Session: session}, false, true)
				}
			}
		}
	}
	details := result.String() + "\nRetry with the same prompt after making a fix."
	if result.Code != "workspace_unavailable" {
		details += "\nWorkspace: " + watching.Quote(doctor.RedactDescription(directory))
	}
	return map[string]any{
		"systemMessage": result.Label,
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": details,
		},
	}
}

func probeWatchStartup(ctx context.Context, c *cobra.Command, home, agent, directory string) watchStartupProbe {
	result := watchStartupProbe{SessionResult: doctor.SessionCheck("")}
	exe, err := turnExecutable()
	if err != nil {
		return result
	}
	data, err := json.Marshal(watchConfiguration{
		Config:      livewatch.Config{ID: rand.Text(), Directory: directory, Agent: agent},
		ManagerHome: home,
		ProbeOnly:   true,
	})
	if err != nil {
		return result
	}
	child := exec.CommandContext(ctx, exe, agentWatchArguments(c)...)
	child.Stdin = bytes.NewReader(data)
	output, err := child.Output()
	if err == nil {
		var probe watchStartupProbe
		if json.Unmarshal(output, &probe) == nil {
			probe.SessionResult = doctor.SessionCheck(probe.Code)
			return probe
		}
	}
	return result
}

func agentWatchArguments(c *cobra.Command) []string {
	arguments := []string{"watch", "--config-stdin"}
	for _, name := range []string{"api-url", "profile"} {
		if c.Flags().Changed(name) || c.InheritedFlags().Changed(name) {
			value, _ := c.Flags().GetString(name)
			arguments = append(arguments, "--"+name, value)
		}
	}
	return arguments
}
