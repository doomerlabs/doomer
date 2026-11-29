package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAntigravityManagedHookErrorIncludesNativeDecision(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "state.json"), []byte(`{"managed":{"agents":["antigravity"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	command := newAgentWatchHookCommand()
	command.SetArgs([]string{"--manager-home", home, "--agent", "antigravity", "--event", "PreToolUse"})
	command.SetIn(strings.NewReader("invalid JSON"))
	command.SetOut(&output)
	command.SetErr(io.Discard)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatalf("hook did not emit JSON: %s (%v)", output.Bytes(), err)
	}
	if result["decision"] != "allow" || result["managedDoomerError"] == nil {
		t.Fatalf("hook omitted native decision or managed error: %v", result)
	}
}

func TestAntigravityIdentifiesRealTurnsAndFinalReplies(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	// The parser below receives an isolated file while the hook decoder tests
	// the actual CLI path contract without reading or writing the live profile.
	h := antigravityHook{Conversation: "ec33ebf9-0cba-4100-8142-c61503f6c587"}
	h.Transcript = filepath.Join(home, ".gemini", "antigravity-cli", "brain", h.Conversation, ".system_generated", "logs", "transcript_full.jsonl")
	if !h.trustedTranscript() {
		t.Fatal("CLI transcript was not recognized")
	}
	h.Transcript = filepath.Join(home, ".gemini", "antigravity", "brain", h.Conversation, ".system_generated", "logs", "transcript_full.jsonl")
	if h.trustedTranscript() {
		t.Fatal("desktop transcript was accepted as CLI")
	}
	h.Transcript = filepath.Join(t.TempDir(), "transcript_full.jsonl")
	h.Prompt = "Same prompt"
	h.InitialSteps = 1
	if !h.startsUserTurn() {
		t.Fatal("first prompt can precede the first transcript write")
	}
	rows := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"Same prompt"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Final reply"}
{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"Same prompt"}
{"step_index":3,"source":"SYSTEM_SDK","type":"USER_INPUT","content":"injected request"}
{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","tool_calls":[{}],"content":"before tool"}
{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Current final reply"}
`
	if err := os.WriteFile(h.Transcript, []byte(rows), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		invocation, steps int
		starts            bool
	}{
		{0, 1, true}, {0, 3, true}, {0, 4, false}, {0, 6, false}, {1, 3, false},
	} {
		h.Invocation, h.InitialSteps = tc.invocation, tc.steps
		if got := h.startsUserTurn(); got != tc.starts {
			t.Errorf("invocation %d, steps %d: got %v, want %v", tc.invocation, tc.steps, got, tc.starts)
		}
	}
	if reply := h.reply(); reply != "Current final reply" {
		t.Fatalf("wrong final reply: %q", reply)
	}
}

func TestAntigravityScopedPermissionRejectsExtraShellActions(t *testing.T) {
	executable := "/dev path/doomer-dev"
	key := strings.Repeat("a", 64)
	prefix := "'/dev path/doomer-dev' watch "
	review := prefix + "results --control " + key
	hypotheses := prefix + "hypotheses --control " + key
	for _, tc := range []struct {
		line     string
		approved bool
	}{
		{review, true},
		{prefix + "findings ls --control " + key, true},
		{hypotheses + " <<'DOOMER_HYPOTHESES'\n{\"literal\":\"$(no expansion)\"}\nDOOMER_HYPOTHESES", true},
		{hypotheses + " <<DOOMER_HYPOTHESES\n{}\nDOOMER_HYPOTHESES", false},
		{review + " > /tmp/file", false}, {review + " && touch /tmp/file", false},
		{review + " | cat", false}, {review + " &", false},
		{"wrapper " + review, false}, {"ENV=override " + review, false},
		{prefix + "stop --control " + key, false}, {prefix + "add /tmp/repo --control " + key, false},
		{prefix + "results --control \"$CONTROL\"", false},
		{prefix + "results --control " + key + "\nother", false},
	} {
		if got := antigravityReviewControl(tc.line, executable); (got == key) != tc.approved {
			t.Errorf("permission on %q = %v, want %v", tc.line, got == key, tc.approved)
		}
	}
}

func TestAntigravityInstallPreservesOtherHookGroups(t *testing.T) {
	config := npmJSONObject{"custom": npmJSONObject{"enabled": false}}
	const owner = "--owner=doomer-node"
	const command = "/private/doomer watch agent --agent=antigravity " + owner
	if changed, err := mergeAntigravityHooks(config, owner, command); err != nil || !changed {
		t.Fatalf("install changed=%v, err=%v", changed, err)
	}
	data, err := json.Marshal(config)
	if err != nil || !strings.Contains(string(data), `"custom":{"enabled":false}`) ||
		!strings.Contains(string(data), "--event=PreInvocation") || !strings.Contains(string(data), "--event=Stop") {
		t.Fatalf("invalid Antigravity config: %s (%v)", data, err)
	}
	if changed, err := mergeAntigravityHooks(config, owner, command); err != nil || changed {
		t.Fatalf("reinstall changed=%v, err=%v", changed, err)
	}
}

func TestAntigravityPermissionRequiresQuotedExecutable(t *testing.T) {
	executable := "/tmp/literal*/doomer"
	args := " watch results --control " + strings.Repeat("a", 64)
	if antigravityReviewControl(executable+args, executable) != "" {
		t.Fatal("approval accepted an expandable executable path")
	}
	if antigravityReviewControl("'"+executable+"'"+args, executable) == "" {
		t.Fatal("approval rejected the literal executable path")
	}
}
