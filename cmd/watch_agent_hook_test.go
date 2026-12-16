package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/doomerlabs/doomer/internal/livewatch"
	watching "github.com/doomerlabs/doomer/internal/watch"
	"github.com/doomerlabs/doomer/pkg/adversarylabs"
	"github.com/doomerlabs/doomer/pkg/sourcesnapshot"
)

type stopHandoffClient struct{ livewatch.Client }

func (stopHandoffClient) UploadWorkspaceTree(context.Context, string, string, []sourcesnapshot.Entry, map[string][]byte) (string, string, error) {
	return "fixture-repository", "fixture-tree", nil
}

type stopFindingClient struct{ stopHandoffClient }

func (stopFindingClient) StartWorkspace(context.Context, string, adversarylabs.WorkspaceSubmission) (adversarylabs.WorkspaceReview, error) {
	return adversarylabs.WorkspaceReview{
		ID: "review",
		Early: &adversarylabs.WorkspaceAssessment{
			Status: "ready",
			Leads:  []adversarylabs.WorkspaceLead{{ID: "lead", Path: "sample.txt", Line: 1, Concern: "Review the edit"}},
		},
	}, nil
}

func TestCodexPreToolUseUsesExistingSessionWatcherWithoutTurnID(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("local worker IPC requires Linux or macOS")
	}
	home, source, sibling := t.TempDir(), newWatchTestRepo(t), newWatchTestRepo(t)
	// A nested checkout must reach the same approval check as a sibling.
	denied := filepath.Join(source, "nested")
	if err := os.Rename(newWatchTestRepo(t), denied); err != nil {
		t.Fatal(err)
	}
	id := hookIdentity{Namespace: home, Agent: "codex", Session: "session-without-a-turn-id"}
	cfg := livewatch.Config{ID: id.Key(), ControlKey: id.Key(), Directory: source, Agent: id.Agent, RequireHypotheses: true}
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- livewatch.Serve(ctx, cfg, stopHandoffClient{}, func(_ context.Context, repo string) bool { return repo != denied })
	}()
	for {
		if _, live := livewatch.Available(ctx, id.Key()); live {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("worker exited during startup: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}

	preEdit := func(destination string) map[string]any {
		t.Helper()
		toolInput, err := json.Marshal(map[string]string{"command": "printf hello > " + watching.Quote(destination)})
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(watching.HookInput{Session: id.Session, CWD: source, Event: "PreToolUse", Tool: "Bash", Input: toolInput})
		if err != nil {
			t.Fatal(err)
		}
		command := NewRootCommand()
		command.SetContext(ctx)
		command.SetIn(bytes.NewReader(payload))
		output, err := runAgentWatchHook(command, home, id.Agent)
		if err != nil {
			t.Fatal(err)
		}
		return output
	}

	warning := preEdit(filepath.Join(denied, "sample.txt"))
	if len(warning) != 1 || !strings.Contains(fmt.Sprint(warning["systemMessage"]), "upload permission is required") {
		t.Fatalf("expected a nonblocking coverage warning, got %v", warning)
	}
	destination := filepath.Join(sibling, "sample.txt")
	if output := preEdit(destination); len(output) != 0 {
		t.Fatalf("approved edit returned a warning: %v", output)
	}
	if err := os.WriteFile(destination, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	for {
		result, err := livewatch.Call(ctx, id.Key(), "results")
		if err != nil {
			t.Fatal(err)
		}
		if result.ReviewPending {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the session watcher did not observe the sibling edit")
		case <-time.After(20 * time.Millisecond):
		}
	}
	if _, err := livewatch.Call(ctx, id.Key(), "cancel"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCodexStopIgnoresWorkspaceEditsWithoutCheckpoint(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("local worker IPC requires Linux or macOS")
	}
	home, repo := t.TempDir(), newWatchTestRepo(t)
	id := hookIdentity{Namespace: home, Agent: "codex", Session: "read-only", Turn: "fixture-turn"}
	cfg := livewatch.Config{ID: id.Key(), ControlKey: id.Key(), Directory: repo, Agent: id.Agent, RequireHypotheses: true}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- livewatch.Serve(ctx, cfg, stopHandoffClient{}, func(context.Context, string) bool { return true })
	}()
	for {
		if _, live := livewatch.Available(ctx, id.Key()); live {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("worker exited during startup: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Another process writes to a watched repository during the read-only turn.
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("concurrent edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for {
		result, err := livewatch.Call(ctx, id.Key(), "results")
		if err != nil {
			t.Fatal(err)
		}
		if result.ReviewPending {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("watcher did not observe the concurrent edit")
		case <-time.After(20 * time.Millisecond):
		}
	}
	input, err := json.Marshal(watching.HookInput{Event: "Stop", Session: id.Session, Turn: id.Turn, Message: "The requested version is published."})
	if err != nil {
		t.Fatal(err)
	}
	command := NewRootCommand()
	command.SetContext(ctx)
	command.SetIn(bytes.NewReader(input))
	out, err := runAgentWatchHook(command, home, id.Agent)
	if err != nil || len(out) != 0 {
		t.Fatalf("read-only turn received Stop feedback: %v, %v", out, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("watcher stayed alive after the read-only turn")
	}
}

func TestCodexStopDeliversOptionalUpdateWithoutContinuation(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("local worker IPC requires Linux or macOS")
	}
	notice := adversarylabs.ClientNotice{
		ID: "cli-update-beta", Revision: 1, Kind: "update", Channel: "beta", Severity: "available",
		Message: "A new beta release is available.", RecommendedVersion: "2099.1.1.1-beta.2", NotifyUser: true,
	}
	markdown := adversarylabs.AdvisoryMarkdown(notice)
	for _, test := range []struct {
		name, reply        string
		pending, delivered bool
		failReceipt        bool
	}{
		{name: "no update", reply: "Task complete."},
		{name: "omitted", reply: "Task complete.", pending: true},
		{name: "reformatted", reply: strings.Replace(markdown, "```bash", "```sh", 1), pending: true, delivered: true},
		{name: "verbatim", reply: markdown, pending: true, delivered: true},
		{name: "receipt error", reply: markdown, pending: true, failReceipt: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			id := hookIdentity{Namespace: home, Agent: "codex", Session: "fixture", Turn: "fixture-turn"}
			cfg := livewatch.Config{ID: id.Key(), ControlKey: id.Key(), Directory: newWatchTestRepo(t), Agent: id.Agent, RequireHypotheses: true}
			recorded := false
			receiptError := errors.New("failed to record receipt")
			if test.pending {
				cfg.Notices = func() []adversarylabs.ClientNotice { return []adversarylabs.ClientNotice{notice} }
				cfg.AcknowledgeNotice = func(noticeID string, revision int) error {
					if noticeID != notice.ID || revision != notice.Revision {
						return fmt.Errorf("unexpected delivery receipt: %s:%d", noticeID, revision)
					}
					if test.failReceipt {
						return receiptError
					}
					recorded = true
					return nil
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- livewatch.Serve(ctx, cfg, stopHandoffClient{}, func(context.Context, string) bool { return true })
			}()
			for {
				if _, live := livewatch.Available(ctx, id.Key()); live {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("worker exited during startup: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(10 * time.Millisecond):
				}
			}
			stop := func() (map[string]any, error) {
				t.Helper()
				input, err := json.Marshal(watching.HookInput{Event: "Stop", Session: id.Session, Turn: id.Turn, Message: test.reply})
				if err != nil {
					t.Fatal(err)
				}
				cmd := NewRootCommand()
				cmd.SetContext(ctx)
				cmd.SetIn(bytes.NewReader(input))
				return runAgentWatchHook(cmd, home, id.Agent)
			}
			out, err := stop()
			if test.failReceipt {
				if err == nil || err.Error() != receiptError.Error() {
					t.Fatalf("failed receipt was not reported: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if test.pending && !test.delivered {
				if len(out) != 1 || out["systemMessage"] != "Doomer 2099.1.1.1-beta.2 is available\nRun npx @doomerlabs/doomer@beta update to upgrade." {
					t.Fatalf("expected one nonblocking advisory, got %v", out)
				}
			} else if len(out) != 0 {
				t.Fatalf("unexpected Stop output: %v", out)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("watcher stayed alive after Stop")
			}
			if recorded != test.delivered {
				t.Fatalf("delivery receipt = %t, want %t", recorded, test.delivered)
			}
			if out, err := stop(); err != nil || len(out) != 0 {
				t.Fatalf("later Stop repeated feedback: %v, %v", out, err)
			}
		})
	}
}

func TestStopHandlesUnansweredAssessmentsByAgent(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("local worker IPC requires Linux or macOS")
	}
	for _, tc := range []struct {
		agent      string
		checkpoint bool
		laterEdit  bool
		finding    bool
	}{
		{agent: "claude"},
		{agent: "claude", checkpoint: true},
		{agent: "codex", checkpoint: true},
		{agent: "codex", checkpoint: true, laterEdit: true},
		{agent: "codex", checkpoint: true, finding: true},
	} {
		t.Run(fmt.Sprintf("%s/checkpoint=%t/laterEdit=%t/finding=%t", tc.agent, tc.checkpoint, tc.laterEdit, tc.finding), func(t *testing.T) {
			home, repo := t.TempDir(), newWatchTestRepo(t)
			id := hookIdentity{Namespace: home, Agent: tc.agent, Session: "fixture"}
			cfg := livewatch.Config{ID: id.Key(), ControlKey: id.Key(), Directory: repo, Agent: id.Agent, RequireHypotheses: true}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var client livewatch.Client = stopHandoffClient{}
			if tc.finding {
				client = stopFindingClient{}
			}
			done := make(chan error, 1)
			go func() {
				done <- livewatch.Serve(ctx, cfg, client, func(context.Context, string) bool { return true })
			}()
			for {
				if _, live := livewatch.Available(ctx, id.Key()); live {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("worker exited during startup: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(10 * time.Millisecond):
				}
			}
			if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("edited\n"), 0600); err != nil {
				t.Fatal(err)
			}
			stop := func(active bool) map[string]any {
				t.Helper()
				input, err := json.Marshal(watching.HookInput{Event: "Stop", Session: id.Session, StopActive: active})
				if err != nil {
					t.Fatal(err)
				}
				cmd := NewRootCommand()
				cmd.SetContext(ctx)
				cmd.SetIn(bytes.NewReader(input))
				out, err := runAgentWatchHook(cmd, home, id.Agent)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			if tc.checkpoint {
				result, err := livewatch.Call(ctx, id.Key(), "checkpoint")
				if err != nil || len(result.HypothesisRequests) != 1 {
					t.Fatalf("assessment not handed off: %+v, %v", result, err)
				}
				if tc.finding {
					assessment := livewatch.HypothesisResponse{RequestID: result.HypothesisRequests[0].ID, Hypotheses: []adversarylabs.WorkspaceHypothesis{}}
					if _, err := livewatch.SubmitHypotheses(ctx, id.Key(), assessment); err != nil {
						t.Fatal(err)
					}
					result, err = livewatch.Call(ctx, id.Key(), "checkpoint")
					if err != nil || len(result.Findings) != 1 || result.Findings[0].Disposition != nil {
						t.Fatalf("expected an unanswered finding: %+v, %v", result, err)
					}
				}
			}
			if tc.laterEdit {
				// A denied submission leaves the retrieved assessment waiting.
				// Reproduce another revision queued in the very same checkout.
				if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("later edit\n"), 0600); err != nil {
					t.Fatal(err)
				}
				result, err := livewatch.Call(ctx, id.Key(), "checkpoint")
				if err != nil || len(result.HypothesisRequests) != 1 || !result.OtherReviewPending {
					t.Fatalf("expected a queued change behind the pending assessment: %+v, %v", result, err)
				}
			}
			out := stop(false)
			if id.Agent == "codex" {
				if tc.finding {
					if len(out) != 1 || !strings.Contains(fmt.Sprint(out["systemMessage"]), "incomplete") {
						t.Fatalf("expected only a nonblocking finding warning: %v", out)
					}
				} else if len(out) != 0 {
					t.Fatalf("Codex reopened a turn for a fetched assessment: %v", out)
				}
			} else {
				// Claude can recover a checkpoint whose output was truncated.
				context, ok := out["hookSpecificOutput"].(map[string]any)
				if !ok || out["systemMessage"] != nil || !strings.Contains(fmt.Sprint(context["additionalContext"]), "Read the full output") {
					t.Fatalf("unanswered assessment did not get a Stop handoff: %v", out)
				}
				if out := stop(true); len(out) != 1 || !strings.Contains(fmt.Sprint(out["systemMessage"]), "review is incomplete") {
					t.Fatalf("pending assessment reopened the turn: %v", out)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("watcher stayed alive after the terminal Stop")
			}
			if out := stop(true); len(out) != 0 {
				t.Fatalf("later Stop repeated the message: %v", out)
			}
		})
	}
}

// Exercise subprocesses with the test executable, without building or replacing
// the developer's CLI. No Node runtime is involved.
func TestAgentHookProcess(t *testing.T) {
	if os.Getenv("DOOMER_AGENT_HOOK_TEST_PROCESS") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			command := NewRootCommand()
			command.SetArgs(os.Args[i+1:])
			if err := command.Execute(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
	os.Exit(2)
}

func TestAgentHookWorkersArePerTurnAndLeaveNoRuntimeFiles(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("local worker IPC requires Linux or macOS")
	}
	home, workspace := t.TempDir(), t.TempDir()
	api := "http://localhost:1/api"
	state := `{"version":1,"api":"` + api + `","identities":{"` + api + `":"test"},"grants":[{"scope":"global","api":"` + api + `","approvedAt":"2026-11-12T12:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(home, "state.json"), []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "test-cli")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec "+watching.Quote(executable)+" -test.run=^TestAgentHookProcess$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	previous := turnExecutable
	turnExecutable = func() (string, error) { return wrapper, nil }
	t.Cleanup(func() { turnExecutable = previous })
	t.Setenv("DOOMER_AGENT_HOOK_TEST_PROCESS", "1")
	t.Setenv("DOOMER_TOKEN", "")
	t.Setenv("DOOMER_CONFIG_DIR", t.TempDir())
	t.Setenv("DOOMER_API_URL", api)
	call := func(event, agent, turn string) {
		t.Helper()
		cwd := workspace
		if event != "UserPromptSubmit" {
			cwd = ""
		}
		input, _ := json.Marshal(watching.HookInput{Event: event, Session: "session", Turn: turn, CWD: cwd, Prompt: "test"})
		c := NewRootCommand()
		c.SetArgs([]string{"watch", "agent", "--manager-home", home, "--agent", agent})
		c.SetIn(bytes.NewReader(input))
		var output bytes.Buffer
		c.SetOut(&output)
		if err := c.Execute(); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(output.String(), "not completed") {
			t.Fatal(output.String())
		}
		if event == "UserPromptSubmit" {
			var result struct {
				Specific struct {
					Event   string `json:"hookEventName"`
					Context string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			wantContext := "before your final answer run"
			if json.Unmarshal(output.Bytes(), &result) != nil || result.Specific.Event != "UserPromptSubmit" || !strings.Contains(result.Specific.Context, wantContext) {
				t.Fatalf("startup did not supply model context: %s", output.String())
			}
		}
	}
	ids := []hookIdentity{{Namespace: home, Agent: "codex", Session: "session", Turn: "one"}, {Namespace: home, Agent: "codex", Session: "session", Turn: "two"}, {Namespace: home, Agent: "claude", Session: "session", Turn: "one"}}
	t.Cleanup(func() {
		for _, id := range ids {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_, _ = livewatch.Call(ctx, id.Key(), "cancel")
			cancel()
		}
	})
	for _, id := range ids {
		call("UserPromptSubmit", id.Agent, id.Turn)
	}
	call("UserPromptSubmit", "codex", "one") // Duplicate delivery reuses this turn only.
	call("Stop", "codex", "one")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, live := livewatch.Available(ctx, ids[0].Key()); live {
		t.Fatal("ended turn still has a worker")
	}
	for _, id := range ids[1:] {
		if _, live := livewatch.Available(ctx, id.Key()); !live {
			t.Fatal("ending one turn stopped another worker")
		}
	}
	call("Interrupt", "codex", "two")
	call("SessionEnd", "claude", "one")
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 1 {
		t.Fatalf("runtime polluted manager home: %v %v", entries, err)
	}
	after, _ := os.ReadFile(filepath.Join(home, "state.json"))
	if string(after) != state {
		t.Fatal("worker changed durable approval")
	}
}

func TestAgentHookKilledWorkerCanRestartWithoutCleanup(t *testing.T) {
	t.Setenv("DOOMER_TOKEN", "")
	t.Setenv("DOOMER_API_URL", "")
	t.Setenv("DOOMER_CONFIG_DIR", t.TempDir())

	if runtime.GOOS != "linux" {
		t.Skip("Linux abstract socket crash cleanup")
	}
	home, workspace := t.TempDir(), t.TempDir()
	api := "http://localhost:1/api"
	if err := os.WriteFile(filepath.Join(home, "state.json"), []byte(`{"version":1,"api":"`+api+`","identities":{"`+api+`":"test"},"grants":[{"scope":"global","api":"`+api+`","approvedAt":"2026-11-12T12:00:00Z"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "test-cli")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec "+watching.Quote(executable)+" -test.run=^TestAgentHookProcess$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOOMER_AGENT_HOOK_TEST_PROCESS", "1")
	id := hookIdentity{Namespace: home, Agent: "codex", Session: "session", Turn: "turn"}
	data, _ := json.Marshal(watchConfiguration{Config: livewatch.Config{ID: "watch", ControlKey: id.Key(), Directory: workspace, API: api, Token: "test"}, ManagerHome: home})
	start := func() (*exec.Cmd, <-chan error) {
		t.Helper()
		cmd := exec.Command(wrapper, "watch", "--config-stdin")
		done, err := startBackgroundWatch(cmd, data)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for {
			if _, live := livewatch.Available(ctx, id.Key()); live {
				return cmd, done
			}
			select {
			case <-ctx.Done():
				t.Fatal("worker startup timed out")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	first, done := start()
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-done
	_, replacement := start()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := livewatch.Call(ctx, id.Key(), "cancel"); err != nil {
		t.Fatal(err)
	}
	if err := <-replacement; err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 1 {
		t.Fatalf("crash left runtime files: %v %v", entries, err)
	}
}

func TestAgentHookEndpointPrecedence(t *testing.T) {
	for _, tc := range []struct{ flag, env, saved, want string }{
		{"https://flag.test/api", "http://localhost:3000/api", "https://saved.test/api", "https://flag.test/api"},
		{"", "http://localhost:3000/api", "https://saved.test/api", "http://localhost:3000/api"},
		{"", "", "https://saved.test/api", "https://saved.test/api"},
		{"", "", "", adversarylabs.DefaultAPIURL},
	} {
		got, err := agentHookAPI(tc.flag, tc.env, tc.saved)
		if err != nil || got != tc.want {
			t.Fatalf("endpoint = %q, %v; want %q", got, err, tc.want)
		}
	}
	if _, err := agentHookAPI("", "http://public.example/api", ""); err == nil {
		t.Fatal("accepted insecure public endpoint")
	}
}

func TestAgentHookApprovalIsolation(t *testing.T) {
	var state agentHookState
	if err := json.Unmarshal([]byte(`{"grants":[{"scope":"global","api":"http://localhost:3000/api","approvedAt":"2026-11-12T12:00:00Z"},{"repo":"/work/project","agents":["codex"],"api":"https://doomer.ai/api","approvedAt":"2026-11-12T12:00:00Z"}]}`), &state); err != nil {
		t.Fatal(err)
	}
	cfg, err := agentHookConsent(state, "http://localhost:3000/api", "claude", "/anywhere")
	if err != nil || !cfg.AllRepositories || !cfg.AllChanges {
		t.Fatalf("global approval: %+v %v", cfg, err)
	}
	for _, tc := range []struct{ agent, repo string }{{"codex", "/other"}, {"claude", "/work/project"}} {
		if _, err := agentHookConsent(state, "https://doomer.ai/api", tc.agent, tc.repo); err == nil {
			t.Fatal("broadened scoped approval")
		}
	}
	cfg, err = agentHookConsent(state, "https://doomer.ai/api", "codex", "/work/project")
	if err != nil || cfg.AllRepositories {
		t.Fatal("lost repository scope")
	}
	if _, err := agentHookConsent(state, "https://other.test/api", "codex", "/work/project"); err == nil {
		t.Fatal("reused another service's approval")
	}
}

func TestCopilotHookErrorsReturnAnObject(t *testing.T) {
	for _, hook := range copilotHookEvents {
		t.Run(hook.name, func(t *testing.T) {
			c := newAgentWatchHookCommand()
			var out, stderr bytes.Buffer
			c.SetOut(&out)
			c.SetErr(&stderr)
			c.SetIn(strings.NewReader("invalid JSON"))
			c.SetArgs([]string{"--manager-home", t.TempDir(), "--agent", "copilot", "--event", hook.name})
			if err := c.Execute(); err != nil {
				t.Fatal(err)
			}
			var result map[string]any
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || result == nil {
				t.Fatalf("expected a JSON object, got %q (%v)", out.String(), err)
			}
			if !strings.Contains(stderr.String(), "invalid hook input") {
				t.Fatalf("missing hook error in stderr: %q", stderr.String())
			}
			if hook.name == "postToolUse" && result["additionalContext"] != strings.TrimSpace(stderr.String()) {
				t.Fatalf("missing post-tool error context: %v", result)
			}
		})
	}
}

func TestExcludeCopilotProjectHookReportsGitFailure(t *testing.T) {
	repo := newWatchTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".git", "index"), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, filepath.FromSlash(copilotProjectHookPath))
	err := excludeCopilotProjectHook(file)
	var gitErr *exec.ExitError
	if !errors.As(err, &gitErr) {
		t.Fatalf("expected the corrupt fixture index to produce a Git exit error, got %v", err)
	}
	if detail := strings.TrimSpace(string(gitErr.Stderr)); detail == "" || !strings.Contains(err.Error(), detail) {
		t.Fatalf("expected Git's stderr %q in the setup error, got %v", detail, err)
	}
}

func TestAgentHookRejectsUnapprovedServiceBeforeWriting(t *testing.T) {
	wrapper := hookTestExecutable(t)
	previous := turnExecutable
	turnExecutable = func() (string, error) { return wrapper, nil }
	t.Cleanup(func() { turnExecutable = previous })
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "state.json"), []byte(`{"api":"https://doomer.ai/api","grants":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOOMER_API_URL", "http://localhost:3000/api")
	c := newAgentWatchHookCommand()
	c.SetIn(strings.NewReader(`{"session_id":"test","cwd":"/tmp","hook_event_name":"UserPromptSubmit"}`))
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetArgs([]string{"--manager-home", home, "--agent", "codex"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "upload approval is required") {
		t.Fatal(out.String())
	}
	if _, err := os.Stat(filepath.Join(home, "native-state")); !os.IsNotExist(err) {
		t.Fatal("unapproved hook wrote native state")
	}
}

func TestAgentHookResultsIncludeReviewLinks(t *testing.T) {
	url := "https://doomer.ai/look-closer/example/repo/review"
	result := turnHookResult(livewatch.Response{Results: []livewatch.Result{{Repository: "/repo", Status: "ready", URL: url}}})
	if !strings.Contains(result["systemMessage"].(string), url) {
		t.Fatal("review link missing")
	}
}

func hookTestExecutable(t *testing.T) string {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "test-cli")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec "+watching.Quote(binary)+" -test.run=^TestAgentHookProcess$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOOMER_AGENT_HOOK_TEST_PROCESS", "1")
	return wrapper
}

func TestAgentHookLeavesDirectoryRoutingToWatch(t *testing.T) {
	wrapper := hookTestExecutable(t)
	old := turnExecutable
	turnExecutable = func() (string, error) { return wrapper, nil }
	t.Cleanup(func() { turnExecutable = old })
	home, root := t.TempDir(), t.TempDir()
	local := "http://localhost:3000/api"
	t.Setenv("DOOMER_API_URL", "https://doomer.ai/api")
	t.Setenv("DOOMER_TOKEN", "production-token")
	t.Setenv("DOOMER_CONFIG_DIR", t.TempDir())
	state := `{"version":1,"hookRoot":"/obsolete-global-root","api":"https://doomer.ai/api","identities":{"http://localhost:3000/api":"local-token"},"grants":[{"scope":"global","api":"http://localhost:3000/api","approvedAt":"2026-11-12T12:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(home, "state.json"), []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".doomer.env"), []byte("DOOMER_API_URL="+local+"\nDOOMER_TOKEN=\n"), 0600); err != nil {
		t.Fatal(err)
	}
	input, _ := json.Marshal(watching.HookInput{Event: "UserPromptSubmit", Session: "directory-test", Turn: "one", CWD: root})
	c := NewRootCommand()
	c.SetArgs([]string{"watch", "agent", "--manager-home", home, "--agent", "codex"})
	c.SetIn(bytes.NewReader(input))
	var out bytes.Buffer
	c.SetOut(&out)
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "not completed") {
		t.Fatal(out.String())
	}
	id := hookIdentity{Namespace: home, Agent: "codex", Session: "directory-test", Turn: "one"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	defer livewatch.Call(ctx, id.Key(), "cancel")
	response, live := livewatch.Available(ctx, id.Key())
	if !live || response.API != local || response.Directory != root {
		t.Fatalf("watch did not select localhost: %+v", response)
	}
}

func TestSuggestionPromptDoesNotStartWatcher(t *testing.T) {
	c := NewRootCommand()
	c.SetIn(strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"suggestion","cwd":"/missing","prompt":"This is an app-generated request for a suggested next user message. The user did not write this message.\n\nSuggest a reply."}`))
	result, err := runAgentWatchHook(c, t.TempDir(), "codex")
	if err != nil || len(result) != 0 {
		t.Fatalf("suggestion started hook: %v %v", result, err)
	}
}

type lateQuickClient struct {
	stopFindingClient
	release    chan struct{}
	slowTriage bool
}

func (c lateQuickClient) PrepareWorkspaceTriage(ctx context.Context, _, _, _ string) (adversarylabs.WorkspaceTriage, error) {
	if c.slowTriage {
		select {
		case <-ctx.Done():
			return adversarylabs.WorkspaceTriage{}, ctx.Err()
		case <-c.release:
		}
	}
	return adversarylabs.WorkspaceTriage{}, nil
}

func (c lateQuickClient) StartWorkspace(ctx context.Context, token string, in adversarylabs.WorkspaceSubmission) (adversarylabs.WorkspaceReview, error) {
	select {
	case <-ctx.Done():
		return adversarylabs.WorkspaceReview{}, ctx.Err()
	case <-c.release:
		return c.stopFindingClient.StartWorkspace(ctx, token, in)
	}
}

// The service can finish after watch results has exhausted its wait budget.
// A late finding must remain undecided and must not reopen the agent's answer.
func TestQuickTimeoutKeepsLateFindingSilentAtStop(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("local worker IPC requires Linux or macOS")
	}
	for _, tc := range []struct {
		agent      string
		slowTriage bool
	}{
		{"codex", false}, {"claude", false}, {"codex", true},
	} {
		agent := tc.agent
		t.Run(fmt.Sprintf("%s/slowTriage=%t", agent, tc.slowTriage), func(t *testing.T) {
			home, repo := t.TempDir(), newWatchTestRepo(t)
			id := hookIdentity{Namespace: home, Agent: agent, Session: "late-review"}
			delivered := make(chan livewatch.Result, 1)
			cfg := livewatch.Config{ID: id.Key(), ControlKey: id.Key(), Directory: repo, Agent: agent, RequireHypotheses: true,
				DrainTimeout: time.Second, Report: func(r livewatch.Result) { delivered <- r }}
			client := lateQuickClient{release: make(chan struct{}), slowTriage: tc.slowTriage}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- livewatch.Serve(ctx, cfg, client, func(context.Context, string) bool { return true }) }()
			for {
				if _, live := livewatch.Available(ctx, id.Key()); live {
					break
				}
				select {
				case err := <-done:
					t.Fatal(err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(10 * time.Millisecond):
				}
			}
			edit := func(text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			edit("changed\n")
			if !tc.slowTriage {
				r, err := livewatch.Call(ctx, id.Key(), "checkpoint")
				if err != nil || len(r.HypothesisRequests) != 1 {
					t.Fatalf("missing assessment: %+v, %v", r, err)
				}
				_, err = livewatch.SubmitHypotheses(ctx, id.Key(), livewatch.HypothesisResponse{RequestID: r.HypothesisRequests[0].ID, Hypotheses: []adversarylabs.WorkspaceHypothesis{}})
				if err != nil {
					t.Fatal(err)
				}
			}
			cmd := newWatchResultsCommand()
			cmd.SetContext(ctx)
			cmd.SetArgs([]string{"--control", id.Key()})
			var out bytes.Buffer
			cmd.SetOut(&out)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			var report watchFeedbackReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil || !report.QuickTimedOut ||
				report.Complete || report.ReviewComplete || report.Unanswered != 0 || len(report.Errors) > 0 ||
				report.SuggestedSummary != "" || report.NextAction != "continue_task" ||
				!strings.Contains(report.ReplyInstructions, "without mentioning") {
				t.Fatalf("expected a silent incomplete result: %s, %v", out.String(), err)
			}
			close(client.release)
			select {
			case result := <-delivered:
				if tc.slowTriage {
					if result.Error != context.Canceled.Error() {
						t.Fatalf("late triage did not release the agent handoff: %+v", result)
					}
				} else if result.Status != "ready" || len(result.Leads) != 1 {
					t.Fatalf("lost late service result: %+v", result)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			edit("fixed before Stop\n")
			input, err := json.Marshal(watching.HookInput{Event: "Stop", Session: id.Session})
			if err != nil {
				t.Fatal(err)
			}
			stop := NewRootCommand()
			stop.SetContext(ctx)
			stop.SetIn(bytes.NewReader(input))
			feedback, err := runAgentWatchHook(stop, home, agent)
			if err != nil || len(feedback) != 0 {
				t.Fatalf("reopened a timed-out review: %v, %v", feedback, err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("watcher survived Stop")
			}
		})
	}
}
