package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/doomerlabs/doomer/internal/doctor"
	"github.com/doomerlabs/doomer/internal/livewatch"
	watching "github.com/doomerlabs/doomer/internal/watch"
	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
	"mvdan.cc/sh/v3/syntax"
)

type codexDoctorReceipt struct {
	At              time.Time
	Turn            string
	Directory       string
	ReviewCompleted bool
	Probe           bool
}

func codexDoctorReceiptPath(manager, profile, root, session string) string {
	return filepath.Join(manager, "doctor-sessions", "codex-"+watching.Key(profile+"\x00"+root+"\x00"+session)+".json")
}

func recordCodexDoctorReceipt(ctx context.Context, manager, directory string, id hookIdentity, completed, probe bool) {
	config, err := codexConfigPath()
	if err != nil {
		return
	}
	root, err := livewatch.Root(ctx, directory)
	if err == nil {
		// Doctor evidence is best effort. It has no bearing on hook execution.
		path := codexDoctorReceiptPath(manager, config, root, id.Session)
		if probe {
			var existing codexDoctorReceipt
			if watching.Read(path, &existing) == nil && !existing.Probe {
				return
			}
		}
		_ = watching.Write(path, codexDoctorReceipt{At: time.Now(), Turn: id.Turn, Directory: directory, ReviewCompleted: completed, Probe: probe})
	}
}

func collectCodexDoctor(c *cobra.Command, directory, manager, evidence string) (map[string]any, error) {
	path, err := codexConfigPath()
	if err != nil {
		return nil, err
	}
	ver := detectedCodexVersion(c.Context())
	if ver == "" {
		ver = "unknown"
	}
	hooks := filepath.Join(filepath.Dir(path), "hooks.json")
	hookData, hookErr := readDoctorCodexConfig(hooks)
	var config struct {
		Hooks map[string][]struct {
			Hooks []struct{ Type, Command string }
		}
	}
	parseErr := json.Unmarshal(hookData, &config)
	var commands []string
	for _, group := range config.Hooks["UserPromptSubmit"] {
		for _, hook := range group.Hooks {
			if hook.Type == "command" && (strings.Contains(hook.Command, "watch agent --agent=codex ") || strings.Contains(hook.Command, "agent-hook --agent codex ")) {
				commands = append(commands, hook.Command)
			}
		}
	}
	installed := parseErr == nil && len(commands) > 0
	if manager == "" {
		manager, _ = defaultManagerHome()
	}
	var state agentHookState
	var executable string
	consent := "unverified"
	root, rootErr := livewatch.Root(c.Context(), directory)
	session := os.Getenv("CODEX_THREAD_ID")
	hookRun, watcher, review := "unverified", "unverified", "unverified"
	if rootErr == nil && watching.Read(filepath.Join(manager, "state.json"), &state) == nil {
		saved, err := readNPMSetupState(manager)
		if err == nil {
			_ = saved.get("executable", &executable)
		}
		// Verify the manager used by the installed hook before attributing its grant.
		matches := false
		if filepath.IsAbs(manager) && filepath.IsAbs(executable) {
			for _, owner := range []string{"--owner=doomer-node", "--owner=doomer-node-dev"} {
				command, err := npmHookCommand(npmSetupOptions{home: manager, executable: executable}, "codex", owner)
				matches = matches || err == nil && slices.Contains(commands, command)
			}
		}
		if matches {
			if env, err := directoryWatchEnvironment(root); err == nil {
				if api, err := agentHookAPI("", env.get("DOOMER_API_URL"), state.API); err == nil {
					if _, err := agentHookConsent(state, api, "codex", root); err != nil {
						consent = "mismatch"
					} else if env.get("DOOMER_TOKEN") == "" {
						if _, err := watchToken(c, api, state, env); err == nil {
							consent = "matches_saved_scope"
						}
					}
				}
			}
		}
		if session != "" {
			var receipt codexDoctorReceipt
			if watching.Read(codexDoctorReceiptPath(manager, path, root, session), &receipt) == nil && !receipt.At.IsZero() {
				hookRun, watcher = "verified", "startup_recorded"
				if receipt.Probe {
					watcher = "startup_verified_by_test"
				} else {
					id := hookIdentity{Namespace: manager, Agent: "codex", Session: session, Turn: receipt.Turn}
					ctx, cancel := context.WithTimeout(c.Context(), time.Second)
					status, running := livewatch.Available(ctx, id.Key())
					cancel()
					if running && status.Directory == receipt.Directory {
						watcher = "running"
						for _, result := range status.Results {
							if result.Repository == root && result.ID != "" && result.Status == "ready" && !status.ReviewPending {
								review = "assessment_ready"
							}
						}
					}
				}
				if receipt.ReviewCompleted {
					review = "completed"
				}
			}
		}
	}
	layer := "unverified"
	if evidence != "" {
		layer, err = readCodexApprovalEvidence(evidence, root, session, executable)
		if err != nil {
			return nil, err
		}
	}
	legacyKeys := []string{}
	var settings map[string]any
	data, err := readDoctorCodexConfig(path)
	valid := err == nil && toml.Unmarshal(data, &settings) == nil
	if section, ok := settings["auto_review"].(map[string]any); ok {
		for _, key := range []string{codexPolicyLegacy, codexPolicyTemplate} {
			if _, exists := section[key]; exists {
				legacyKeys = append(legacyKeys, key)
			}
		}
	} else if settings["auto_review"] != nil {
		valid = false
	}
	managed, managedErr := codexManagedPolicy(filepath.Dir(path))
	key := codexPolicyKey(ver)
	legacyIgnored := key == codexPolicyCurrent && len(legacyKeys) > 0
	policy, policyErr := codexAutoReviewString(data, key)
	if key != "" && policyErr != nil {
		valid = false
	}
	report := map[string]any{
		"version": ver, "profile": doctor.RedactDescription(filepath.Dir(path)),
		"hook_installed": installed, "hook_settings_readable": hookErr == nil && (parseErr == nil || hookData == nil),
		"hook_run": hookRun, "upload_consent": consent, "legacy_policy_keys": legacyKeys,
		"policy_key": key, "legacy_policy_ignored": legacyIgnored,
		"config_readable": valid, "watcher": watcher, "review": review, "approval_layer": layer,
	}
	switch {
	case layer == "codex_auto_review":
		report["next"] = "Ask the Codex reviewer policy owner to inspect the recorded denial for the scoped Doomer submission."
	case !valid:
		report["next"] = "Repair the active Codex config.toml and rerun Doctor."
	case managed != "" || managedErr != nil:
		report["next"] = "Ask your Codex administrator to inspect the managed Auto-review settings (guardian_policy_config or guardian_extra_policy)."
	case !installed:
		report["next"] = "Run the Doomer installer for Codex with this CODEX_HOME."
	case consent == "mismatch":
		report["next"] = "Check the installed Doomer account and upload scope for this checkout."
	case hookRun == "unverified":
		report["next"] = "Paste this prompt in the affected Codex chat."
		report["session_test_prompt"] = doctor.SessionPrompt
	case legacyIgnored && strings.TrimSpace(policy) == "":
		const warning = "The old settings have no effect. A local auto_review.policy would replace all default rules and stop automatic updates to them. "
		switch {
		case customCodexCatalog(data) || codexPolicyOverride(path, true) != "":
			report["next"] = warning + "Check /debug-config for a custom model catalog or policy override before updating this profile."
		case verifiedCodexDefault(path, ver) == "":
			report["next"] = warning + "Open Codex to refresh this profile’s catalogs. Setup requires a catalog for this version and matching verified reviewer rules in all available CLI and desktop catalogs."
		default:
			report["next"] = warning + "The catalog matches the verified default. Rerun setup to check whether this profile can add the scoped Doomer rule."
		}
	case legacyIgnored:
		report["next"] = "Use /debug-config to verify your full local policy, then inspect the scoped Auto-review proposal in the Doomer installer."
	default:
		report["next"] = "Check the affected chat for a completed Doomer review result."
	}
	return report, nil
}

func printCodexDoctor(c *cobra.Command, report map[string]any) {
	out := c.OutOrStdout()
	fmt.Fprintf(out, "Codex %s (%s)\n", report["version"], report["profile"])
	fmt.Fprintf(out, "Native hook installed %v, run %s. Saved upload consent %s.\n", report["hook_installed"], report["hook_run"], report["upload_consent"])
	fmt.Fprintf(out, "Legacy Auto-review keys %v. Watcher %s. Review %s. Approval layer %s.\n",
		report["legacy_policy_keys"], report["watcher"], report["review"], report["approval_layer"])
	if report["legacy_policy_ignored"] == true {
		fmt.Fprintln(out, "This Codex version ignores the legacy keys. Only auto_review.policy can set a local reviewer policy.")
	}
	fmt.Fprintln(out, report["next"])
	if prompt, ok := report["session_test_prompt"].(string); ok {
		fmt.Fprintln(out, "\n"+prompt)
	}
}

// Guardian events are transient in Codex 0.172.0. Inspect a user-supplied
// app-server event capture; never copy commands or reviewer rationale into Doctor.
func readCodexApprovalEvidence(path, root, session, executable string) (string, error) {
	data, err := readDoctorCodexConfig(path)
	if err != nil || data == nil {
		return "", fmt.Errorf("read a regular Codex event capture no larger than 4 MiB")
	}
	if root == "" || session == "" || executable == "" {
		return "unverified", nil
	}
	outcome := "unverified"
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), len(data)+4096)
	for scanner.Scan() {
		var event struct {
			Method string
			Params struct {
				ThreadID string
				Review   struct{ Status string }
				Action   struct {
					Type, Cwd, Command, Program string
					Argv                        []string
				}
			}
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Method != "item/autoApprovalReview/completed" || event.Params.ThreadID != session {
			continue
		}
		action := event.Params.Action
		cwd, err := filepath.EvalSymlinks(action.Cwd)
		if err != nil || !filepath.IsAbs(cwd) {
			continue
		}
		rel, err := filepath.Rel(root, cwd)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		var args []string
		switch action.Type {
		case "command":
			args = codexEvidenceShellArgs(action.Command)
		case "execve":
			args = append([]string{action.Program}, action.Argv...)
			if len(action.Argv) > 0 && (action.Argv[0] == action.Program || action.Argv[0] == filepath.Base(action.Program)) {
				args = args[1:]
				args[0] = action.Program
			}
		}
		if len(args) == 3 && slices.Contains([]string{"bash", "sh", "zsh"}, filepath.Base(args[0])) &&
			slices.Contains([]string{"-c", "-lc"}, args[1]) {
			args = codexEvidenceShellArgs(args[2])
		}
		submission := len(args) >= 3 && sameCodexEvidenceExecutable(args[0], executable) && args[1] == "watch" &&
			(args[2] == "hypotheses" || len(args) >= 4 && args[2] == "findings" && args[3] == "respond")
		if submission && event.Params.Review.Status == "denied" {
			outcome = "codex_auto_review"
		}
	}
	return outcome, scanner.Err()
}

// Match a literal command or shell wrapper. Redirections are never opened and
// command substitutions, variable references, pipelines and lists are ignored.
func codexEvidenceShellArgs(command string) []string {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) != 1 {
		return nil
	}
	stmt := file.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Negated || stmt.Background || stmt.Coprocess || len(call.Assigns) != 0 {
		return nil
	}
	args := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		var arg strings.Builder
		for _, part := range word.Parts {
			switch part := part.(type) {
			case *syntax.Lit:
				arg.WriteString(part.Value)
			case *syntax.SglQuoted:
				if part.Dollar {
					return nil
				}
				arg.WriteString(part.Value)
			case *syntax.DblQuoted:
				if part.Dollar {
					return nil
				}
				for _, item := range part.Parts {
					literal, ok := item.(*syntax.Lit)
					if !ok {
						return nil
					}
					arg.WriteString(literal.Value)
				}
			default:
				return nil
			}
		}
		args = append(args, arg.String())
	}
	return args
}

func sameCodexEvidenceExecutable(command, executable string) bool {
	if command == executable {
		return true
	}
	if !filepath.IsAbs(command) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(executable)
	actual, actualErr := filepath.EvalSymlinks(command)
	return err == nil && actualErr == nil && actual == resolved
}
