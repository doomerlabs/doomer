package cmd

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/doomerlabs/doomer/internal/doctor"
	"github.com/doomerlabs/doomer/internal/livewatch"
	watching "github.com/doomerlabs/doomer/internal/watch"
	"github.com/doomerlabs/doomer/pkg/adversarylabs"
	"github.com/doomerlabs/doomer/pkg/sourcesnapshot"
	"github.com/spf13/cobra"
)

var turnExecutable = os.Executable

// Session/turn identity belongs to the hook, never to the watcher.
type hookIdentity struct{ Namespace, Agent, Session, Turn string }

func (id hookIdentity) Key() string {
	return livewatch.Key(id.Namespace + "\x00" + id.Agent + "\x00" + id.Session + "\x00" + id.Turn)
}

// The manager owns installation and approval. Hooks read that data directly;
// neither starting a watcher nor delivering a result requires Node at runtime.
type agentHookState struct {
	Managed *struct {
		Agents []string `json:"agents"`
	} `json:"managed"`
	CodexPolicies         []nodeCodexPolicy  `json:"codexPolicies"`
	Version               int                `json:"version"`
	API                   string             `json:"api"`
	Identities            map[string]string  `json:"identities"`
	CredentialDirs        map[string]string  `json:"credentialDirs"`
	AntigravityPermission string             `json:"antigravityReviewPermission"`
	Grants                []agentUploadGrant `json:"grants"`
}

type nodeCodexPolicy struct {
	ConfigPath  string `json:"configPath"`
	ExtraPolicy string `json:"extraPolicy"`
}

type agentUploadGrant struct {
	Scope      string    `json:"scope"`
	API        string    `json:"api"`
	Repo       string    `json:"repo,omitempty"`
	Agents     []string  `json:"agents,omitempty"`
	ApprovedAt time.Time `json:"approvedAt"`
}

func agentHookAPI(explicit, environment, saved string) (string, error) {
	api := explicit
	if api == "" {
		api = environment
	}
	if api == "" {
		api = saved
	}
	if api == "" {
		api = adversarylabs.DefaultAPIURL
	}
	api = strings.TrimRight(api, "/")
	return api, adversarylabs.ValidateAPIURL(api)
}

func agentHookConsent(state agentHookState, api, agent, repo string) (watching.Config, error) {
	if state.Managed != nil && (state.API != api || !slices.Contains(state.Managed.Agents, agent)) {
		return watching.Config{}, fmt.Errorf("agent or service is outside managed Doomer policy")
	}
	cfg := watching.Config{Version: 1, API: api, Profile: "node-" + agent, ExplicitConsent: true, AllChanges: true}
	for _, grant := range state.Grants {
		if grant.API != api || grant.ApprovedAt.IsZero() {
			continue
		}
		if grant.Scope == "global" {
			cfg.AllRepositories, cfg.ConsentedAt = true, grant.ApprovedAt
			break
		}
		for _, allowed := range grant.Agents {
			if allowed == agent && grant.Repo != "" {
				cfg.Directories = append(cfg.Directories, grant.Repo)
				if grant.Repo == repo || repo == "" {
					cfg.ConsentedAt = grant.ApprovedAt
				}
				break
			}
		}
	}
	if cfg.ConsentedAt.IsZero() {
		return cfg, fmt.Errorf("upload approval is required for this service; run the installer’s onboard command")
	}
	return cfg, nil
}

func newAgentWatchHookCommand() *cobra.Command {
	var home, agent, owner, event string
	c := &cobra.Command{Use: "agent", Aliases: []string{"agent-hook"}, Short: "Start and stop watch for an agent", Args: cobra.NoArgs}
	// Hook execution must not load or create legacy watcher state as a side effect.
	c.PersistentPreRunE = func(*cobra.Command, []string) error { return nil }
	c.PersistentPostRun = func(*cobra.Command, []string) {}
	c.RunE = func(c *cobra.Command, _ []string) error {
		result, err := runAgentWatchHook(c, home, agent, event)
		if err != nil {
			var state agentHookState
			if agent == antigravityAgent {
				message := "Doomer Quick review was not completed: " + err.Error()
				c.PrintErrln(message)
				if event == "PreInvocation" {
					result = antigravityInject(message)
				}
				if watching.Read(filepath.Join(home, "state.json"), &state) == nil && state.Managed != nil {
					result["managedDoomerError"] = err.Error()
				}
			} else if agent == "copilot" {
				message := "Doomer Quick review was not completed: " + err.Error()
				c.PrintErrln(message)
				if event == "postToolUse" {
					result = map[string]any{"additionalContext": message}
				}
			} else if watching.Read(filepath.Join(home, "state.json"), &state) == nil && state.Managed != nil {
				result = map[string]any{"managedDoomerError": err.Error()}
			} else {
				result = map[string]any{"systemMessage": "Doomer Quick review was not completed: " + err.Error()}
			}
		}
		if agent == antigravityAgent && (event == "Stop" || event == "PreToolUse") && result["decision"] == nil {
			result["decision"] = "allow"
		}
		return json.NewEncoder(c.OutOrStdout()).Encode(result)
	}
	c.Flags().StringVar(&home, "manager-home", "", "installer state directory")
	c.Flags().StringVar(&agent, "agent", "", "coding agent identity")
	c.Flags().StringVar(&owner, "owner", "", "installer ownership marker")
	c.Flags().StringVar(&event, "event", "", "native hook event")
	return c
}

func runAgentWatchHook(c *cobra.Command, home, agent string, event ...string) (map[string]any, error) {
	empty := map[string]any{}
	if !filepath.IsAbs(home) || !slices.Contains(npmAgents, agent) {
		return empty, fmt.Errorf("invalid installed hook configuration")
	}
	raw, err := io.ReadAll(io.LimitReader(c.InOrStdin(), watching.MaxHookInputBytes+1))
	if err != nil || len(raw) > watching.MaxHookInputBytes {
		return empty, fmt.Errorf("invalid hook input")
	}
	var input watching.HookInput
	var transcript string
	var agy antigravityHook
	if agent == "copilot" && len(event) == 1 {
		input, transcript, err = decodeCopilotHook(raw, event[0])
	} else if agent == antigravityAgent {
		agy, input, err = decodeAntigravityHook(raw)
		if len(event) != 1 || agy.Event != event[0] {
			return empty, fmt.Errorf("unexpected Antigravity event")
		}
		if agy.Event == "Stop" || agy.Event == "PreToolUse" {
			empty = map[string]any{"decision": "allow"}
		}
	} else {
		err = json.Unmarshal(raw, &input)
	}
	if err != nil {
		return empty, fmt.Errorf("invalid hook input")
	}
	if input.Session == "" {
		return empty, nil
	}
	// Codex also runs composer suggestions as background tasks in the same
	// working directory. They must not observe edits made by the real task.
	if agent == "codex" && input.Event == "UserPromptSubmit" && strings.HasPrefix(strings.TrimSpace(input.Prompt), "This is an app-generated request for a suggested next user message. The user did not write this message.") {
		return empty, nil
	}
	// Copilot re-enters userPromptSubmitted with the Stop hook's reason. Its
	// continuation must keep the original baseline and pending assessment.
	if agent == "copilot" && input.Event == "UserPromptSubmit" && strings.HasPrefix(input.Prompt, copilotStopPrefix) {
		return empty, nil
	}
	var copilotProbe string
	if agent == "copilot" && input.CWD != "" {
		copilotProbe = filepath.Join(home, "doctor-sessions", livewatch.Key(input.Session+"\x00"+filepath.Clean(input.CWD))+".json")
		if input.Event == "UserPromptSubmit" || input.Event == "SessionEnd" {
			_ = os.Remove(copilotProbe)
		}
	}
	if input.Event == "UserPromptSubmit" && doctor.IsSessionPrompt(input.Prompt) {
		if agent == "copilot" {
			if copilotProbe == "" {
				return empty, nil
			}
			// Copilot displays the Stop continuation, but discards prompt-hook output.
			return empty, watching.Write(copilotProbe, true)
		}
		probe := runAgentSessionProbe(c, home, agent, input.CWD, input.Session)
		if agent == antigravityAgent {
			return antigravityProbeOutput(probe), nil
		}
		return probe, nil
	}
	turn := input.Turn
	if turn == "" {
		turn = input.PromptID
	}
	id := hookIdentity{Namespace: home, Agent: agent, Session: input.Session, Turn: turn}
	switch input.Event {
	case "PreToolUse":
		if agent == antigravityAgent && agy.Tool.Name == "run_command" {
			if antigravityApproveCommand(c.Context(), home, id.Key(), agy) {
				return map[string]any{"decision": "auto_approve"}, nil
			}
		}
		if agent == "codex" || agent == "copilot" || agent == antigravityAgent {
			failures := registerAgentEditRepositories(c.Context(), id, input)
			if len(failures) > 0 {
				message := "Doomer Quick review could not cover these edit targets. " + strings.Join(failures, ", ")
				if agent == "copilot" || agent == antigravityAgent {
					c.PrintErrln(message)
					return empty, nil
				}
				return map[string]any{"systemMessage": message}, nil
			}
		}
		return empty, nil
	case "PostToolUse":
		if agent == "copilot" {
			ctx, cancel := context.WithTimeout(c.Context(), time.Second)
			defer cancel()
			if watcher, err := livewatch.Call(ctx, id.Key(), "claim-copilot-context"); err == nil && watcher.Ready {
				return map[string]any{"additionalContext": copilotHandoff(watcher.ControlKey, watcher.Directory)}, nil
			}
		}
		return empty, nil
	case "PermissionDenied":
		if agent == "claude" && input.Tool == "Bash" {
			reportClaudeReviewDenial(c.Context(), id.Key(), input)
		}
		return empty, nil
	case "Stop", "Interrupt", "SessionEnd":
		operation := "finish"
		wait := 55 * time.Second
		if input.Event != "Stop" {
			operation = "cancel"
			wait = 10 * time.Second
		}
		ctx, cancel := context.WithTimeout(c.Context(), wait)
		defer cancel()
		if agent == "copilot" && input.Event == "Stop" {
			input.Message = copilotTurnReply(input.Session, transcript)
			if receipt, err := os.Lstat(copilotProbe); err == nil && receipt.Mode().IsRegular() &&
				os.Remove(copilotProbe) == nil && time.Since(receipt.ModTime()) < 10*time.Minute && !input.StopActive {
				probe := runAgentSessionProbe(c, home, agent, input.CWD, input.Session)
				details := probe["hookSpecificOutput"].(map[string]any)["additionalContext"].(string)
				return copilotContinue("Report this Doomer diagnostic to the user, then finish. " + details), nil
			}
		}
		watcher, live := livewatch.Available(ctx, id.Key())
		if !live {
			return empty, nil
		}
		if agent == antigravityAgent && operation == "finish" {
			// Some agy builds keep continuationActive false even when they
			// re-enter the model from Stop. The watcher owns a second guard.
			claim, err := livewatch.Call(ctx, id.Key(), "claim-antigravity-stop")
			input.StopActive = input.StopActive || err != nil || !claim.Ready
		}
		// A failed finish or receipt can leave the worker waiting for a
		// command Codex will never send. Preserve the error, but still end
		// this turn without retrying any review or acknowledgement.
		failedFinish := func(err error) (map[string]any, error) {
			if agent == "codex" && operation == "finish" {
				cleanup, done := context.WithTimeout(c.Context(), 2*time.Second)
				defer done()
				_, _ = livewatch.Call(cleanup, id.Key(), "cancel")
			}
			return empty, err
		}
		result, err := livewatch.Call(ctx, id.Key(), operation)
		if err != nil && agent == antigravityAgent && input.Event == "Stop" {
			return antigravityStopError("Doomer Quick review was not completed: "+err.Error(), input.StopActive), nil
		}
		if err != nil {
			return failedFinish(err)
		}
		if operation == "finish" {
			// The host supplies the actual final assistant message. A tool result
			// or a model's assertion that it displayed a notice is not a receipt.
			settled := !result.ReviewPending && len(result.HypothesisRequests) == 0
			for _, finding := range result.Findings {
				settled = settled && finding.Disposition != nil
			}
			acknowledged := false
			if settled {
				for _, notice := range result.Notices {
					if notice.NotifyUser && !notice.Blocking && noticeAppearsInReply(notice, input.Message) {
						result, err = livewatch.RecordNoticeInReply(ctx, id.Key(), notice.ID, notice.Revision)
						if err != nil {
							return failedFinish(err)
						}
						acknowledged = true
					}
				}
			}
			if acknowledged {
				result, err = livewatch.Call(ctx, id.Key(), "finish")
				if err != nil {
					return failedFinish(err)
				}
			}
			report := makeFeedbackReport(result)
			// With no pending handoff or advisory, finish closes the worker's
			// listener before replying. A second cancel would hit a closed socket.
			if report.NextAction == continueTask {
				return empty, nil
			}
			if agent == "claude" {
				if result.RepeatedStopHandoff {
					if _, err := livewatch.Call(ctx, id.Key(), "cancel"); err != nil {
						return empty, err
					}
				}
				return claudeStopFeedback(result, id.Key(), input.StopActive), nil
			}
			if agent == antigravityAgent {
				if input.StopActive && (!report.Complete || report.NoticesPending) {
					c.PrintErrln("Doomer Quick review has unresolved work or an undelivered advisory.")
					if _, err := livewatch.Call(ctx, id.Key(), "cancel"); err != nil {
						return empty, err
					}
				}
				return antigravityStopFeedback(report.Complete, report.NoticesPending, input.StopActive, report.Errors, watcher.ControlKey), nil
			}
			if agent == "copilot" {
				if input.StopActive && (!report.Complete || report.NoticesPending) {
					c.PrintErrln("Doomer Quick review has unresolved work or an undelivered advisory.")
					if _, err := livewatch.Call(ctx, id.Key(), "cancel"); err != nil {
						return empty, err
					}
				}
				return copilotStopFeedback(result, watcher.ControlKey, input.StopActive), nil
			}
			if report.Complete && len(report.Errors) == 0 && len(result.Results) != 0 && agent == "codex" {
				if root, err := livewatch.Root(ctx, watcher.Directory); err == nil {
					for _, review := range result.Results {
						if review.Status == "ready" && review.ID != "" && review.Repository == root {
							recordCodexDoctorReceipt(ctx, home, watcher.Directory, id, true, false)
							break
						}
					}
				}
			}
			feedback := codexStopFeedback(result, input.StopActive)
			// Current workers close the turn themselves when a handoff is
			// pending. Close any listener retained for a finding or receipt,
			// including an incomplete continuation from an older worker.
			if !result.WatcherClosed && feedback["decision"] != "block" &&
				(len(result.HypothesisRequests) != 0 || report.Unanswered != 0 ||
					(report.NoticesPending && !result.ReviewPending) || (input.StopActive && !report.Complete)) {
				if _, err := livewatch.Call(ctx, id.Key(), "cancel"); err != nil {
					return empty, err
				}
			}
			return feedback, nil
		}
		return empty, nil
	case "UserPromptSubmit":
		if input.CWD == "" {
			return empty, nil
		}
	default:
		return empty, nil
	}
	directory, err := filepath.EvalSymlinks(input.CWD)
	if err != nil {
		return empty, err
	}
	ctx, cancel := context.WithTimeout(c.Context(), 25*time.Second)
	defer cancel()
	if existing, live := livewatch.Available(ctx, id.Key()); live {
		if turn == "" {
			if _, err := livewatch.Call(ctx, id.Key(), "cancel"); err != nil {
				return empty, err
			}
		} else {
			if existing.Directory != directory {
				return empty, fmt.Errorf("this turn already has a watcher with different configuration")
			}
			if agent == "codex" {
				recordCodexDoctorReceipt(ctx, home, directory, id, false, false)
			}
			return watchAgentContextForAgent(id.Key(), agent, directory), nil
		}
	}
	requestTurn := turn
	if requestTurn == "" {
		requestTurn = rand.Text()
	}
	prompt := []rune(input.Prompt)
	if len(prompt) > 4000 {
		prompt = prompt[:4000]
	}
	cfg := watchConfiguration{Config: livewatch.Config{RequireHypotheses: true, ID: rand.Text(), ControlKey: id.Key(), Directory: directory, Agent: agent, Request: &adversarylabs.WorkspaceUserRequest{Prompt: string(prompt), SessionID: input.Session, TurnID: requestTurn}}, ManagerHome: home}
	if agent == "copilot" || agent == antigravityAgent {
		// These hosts only supply session identity to their tool and Stop hooks. Keep that routing
		// socket private and give the agent a fresh control key each turn.
		cfg.HookKey = cfg.ControlKey
		cfg.ControlKey = livewatch.Key(rand.Text())
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return empty, err
	}
	exe, err := turnExecutable()
	if err != nil {
		return empty, err
	}
	child := exec.Command(exe, agentWatchArguments(c)...)
	exited, err := startBackgroundWatch(child, data)
	if err != nil {
		return empty, err
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if result, live := livewatch.Available(ctx, id.Key()); live {
			if result.Directory != directory {
				return empty, fmt.Errorf("watcher identity collision")
			}
			if agent == "copilot" {
				return empty, nil // Deliver context after the first tool, not in the prompt hook.
			}
			if agent == antigravityAgent {
				return antigravityWatchContext(result.ControlKey, directory), nil
			}
			if agent == "codex" {
				recordCodexDoctorReceipt(ctx, home, directory, id, false, false)
			}
			return watchAgentContextForAgent(id.Key(), agent, directory), nil
		}
		select {
		case err := <-exited:
			if err != nil && strings.Contains(err.Error(), "address already in use") {
				// A duplicate delivery raced this hook. The kernel chose one
				// worker; wait for that worker's ready handshake instead.
				exited = nil
				continue
			}
			return empty, fmt.Errorf("watcher exited before startup: %v", err)
		case <-ctx.Done():
			_ = child.Process.Kill()
			return empty, fmt.Errorf("watcher did not become ready")
		case <-ticker.C:
		}
	}
}

// Register before the tool runs so the watcher can distinguish this edit from
// existing changes. A missing watcher or missing consent never blocks editing.
func registerAgentEditRepositories(ctx context.Context, id hookIdentity, input watching.HookInput) []string {
	key := id.Key()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	repos := watching.HookEditRepositories(ctx, input)
	if len(repos) == 0 {
		return nil
	}
	current, ok := livewatch.Available(ctx, key)
	if !ok {
		return nil
	}
	var failures []string
	for _, repo := range repos {
		// Codex watches each checkout separately. Nested worktrees need
		// their own baseline even when they are inside the watch root.
		if repo == current.Directory {
			continue
		}
		if id.Agent != "codex" {
			relative, err := filepath.Rel(current.Directory, repo)
			if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				continue
			}
		}
		if _, err := livewatch.AddDirectory(ctx, key, repo); err != nil {
			failures = append(failures, fmt.Sprintf("%q (%v)", repo, err))
		}
	}
	return failures
}

func turnHookResult(result livewatch.Response) map[string]any {
	var findings, failures, links []string
	completed := 0
	for _, review := range result.Results {
		if review.URL != "" {
			links = append(links, "[Doomer review]("+review.URL+")")
		}
		if review.Status == "ready" {
			completed++
		}
		if review.Error != "" {
			failures = append(failures, filepath.Base(review.Repository)+": "+review.Error)
		}
		for _, lead := range review.Leads {
			if !sourcesnapshot.ValidPath(lead.Path) || lead.Line < 1 {
				continue
			}
			findings = append(findings, fmt.Sprintf("%s — %s:%d: %s\nCheck: %s", filepath.Base(review.Repository), lead.Path, lead.Line, lead.Concern, lead.Check))
		}
	}
	linkText := ""
	if len(links) > 0 {
		linkText = "\n" + strings.Join(links, "\n")
	}
	if len(findings) > 0 {
		return map[string]any{"decision": "block", "reason": "Doomer Quick review findings:\n" + strings.Join(findings, "\n\n") + linkText}
	}
	if len(failures) > 0 {
		return map[string]any{"systemMessage": "Doomer Quick review was not completed:\n" + strings.Join(failures, "\n") + linkText}
	}
	if completed > 0 {
		return map[string]any{"systemMessage": fmt.Sprintf("Doomer Quick review completed for %d repositories; no findings returned.", completed) + linkText}
	}
	return map[string]any{}
}
