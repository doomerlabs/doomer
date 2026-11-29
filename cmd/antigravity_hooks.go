package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	watching "github.com/doomerlabs/doomer/internal/watch"
)

const antigravityAgent = "antigravity"

var antigravityConversation = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

type antigravityHook struct {
	Event          string   `json:"hookEventName"`
	Conversation   string   `json:"conversationId"`
	CWD            string   `json:"cwd"`
	WorkspacePaths []string `json:"workspacePaths"`
	Transcript     string   `json:"transcriptPath"`
	Prompt         string   `json:"lastUserInput"`
	Invocation     int      `json:"invocationNum"`
	InitialSteps   int      `json:"initialNumSteps"`
	Idle           bool     `json:"fullyIdle"`
	Continuing     bool     `json:"continuationActive"`
	Termination    string   `json:"terminationReason"`
	Tool           struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"toolCall"`
}

type antigravityStep struct {
	Index  *int              `json:"step_index"`
	Source string            `json:"source"`
	Type   string            `json:"type"`
	Status string            `json:"status"`
	Text   string            `json:"content"`
	Calls  []json.RawMessage `json:"tool_calls"`
}

func (h antigravityHook) trustedTranscript() bool {
	home, err := os.UserHomeDir()
	if err != nil || !antigravityConversation.MatchString(h.Conversation) {
		return false
	}
	dir := filepath.Join(home, ".gemini", "antigravity-cli", "brain", h.Conversation, ".system_generated", "logs")
	name := filepath.Base(h.Transcript)
	return filepath.Dir(h.Transcript) == dir && (name == "transcript.jsonl" || name == "transcript_full.jsonl")
}

// Read only the recent trajectory of this CLI conversation. Tool output and
// injected messages cannot stand in for a genuine user prompt or final reply.
func (h antigravityHook) steps() []antigravityStep {
	real, err := filepath.EvalSymlinks(h.Transcript)
	if err != nil || real != h.Transcript {
		return nil
	}
	file, err := os.Open(real)
	if err != nil {
		return nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	const limit = 2 << 20
	offset := max(info.Size()-limit, 0)
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return nil
	}
	if offset != 0 {
		_, data, _ = bytes.Cut(data, []byte("\n"))
	}
	var steps []antigravityStep
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		var step antigravityStep
		if json.Unmarshal(line, &step) == nil && step.Index != nil {
			steps = append(steps, step)
		}
	}
	return steps
}

func (h antigravityHook) startsUserTurn() bool {
	if h.Invocation != 0 || h.InitialSteps < 1 || h.Prompt == "" {
		return false
	}
	steps := h.steps()
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if *step.Index == h.InitialSteps-1 {
			return step.Source == "USER_EXPLICIT" && step.Type == "USER_INPUT"
		}
	}
	// Some builds create the transcript after the first prompt hook.
	return h.InitialSteps == 1 && len(steps) == 0
}

func (h antigravityHook) reply() string {
	steps := h.steps()
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if step.Source == "USER_EXPLICIT" && step.Type == "USER_INPUT" {
			break
		}
		if step.Source == "MODEL" && step.Type == "PLANNER_RESPONSE" && step.Status == "DONE" && len(step.Calls) == 0 {
			return step.Text
		}
	}
	return ""
}

func decodeAntigravityHook(raw []byte) (antigravityHook, watching.HookInput, error) {
	var h antigravityHook
	if err := json.Unmarshal(raw, &h); err != nil {
		return h, watching.HookInput{}, err
	}
	if !h.trustedTranscript() {
		// The global Antigravity hooks are also discovered by other surfaces.
		return h, watching.HookInput{}, nil
	}
	cwd := h.CWD
	if !filepath.IsAbs(cwd) && len(h.WorkspacePaths) == 1 {
		cwd = h.WorkspacePaths[0]
	}
	if !filepath.IsAbs(cwd) {
		return h, watching.HookInput{}, nil
	}
	input := watching.HookInput{Session: h.Conversation, CWD: cwd, Prompt: h.Prompt, StopActive: h.Continuing}
	switch h.Event {
	case "PreInvocation":
		if h.startsUserTurn() {
			input.Event = "UserPromptSubmit"
		}
	case "PreToolUse":
		input.Event = h.Event
		input.Tool, input.Input = antigravityEditArguments(h)
	case "Stop":
		switch {
		case h.Termination == "USER_CANCELED" || h.Termination == "ERROR":
			input.Event = "Interrupt"
		case h.Idle:
			input.Event, input.Message = "Stop", h.reply()
		}
	}
	return h, input, nil
}

func antigravityEditArguments(h antigravityHook) (string, json.RawMessage) {
	var args struct {
		Command  string `json:"CommandLine"`
		CWD      string `json:"Cwd"`
		Target   string `json:"TargetFile"`
		Path     string `json:"Path"`
		FilePath string `json:"FilePath"`
	}
	if json.Unmarshal(h.Tool.Args, &args) != nil {
		return h.Tool.Name, h.Tool.Args
	}
	switch h.Tool.Name {
	case "run_command":
		raw, _ := json.Marshal(map[string]string{"command": args.Command, "cwd": args.CWD})
		return "Bash", raw
	case "write_file", "write_to_file", "edit_file", "replace_file_content", "multi_replace_file_content", "delete_file":
		if args.Target == "" {
			args.Target = args.Path
		}
		if args.Target == "" {
			args.Target = args.FilePath
		}
		raw, _ := json.Marshal(map[string]string{"file_path": args.Target})
		return "Edit", raw
	default:
		return h.Tool.Name, h.Tool.Args
	}
}

func antigravityInject(text string) map[string]any {
	return map[string]any{"injectSteps": []any{
		map[string]any{"systemMessage": map[string]string{"systemMessage": text}},
	}}
}

func antigravityContinue(text string) map[string]any {
	return map[string]any{"decision": "continue", "reason": text}
}

func antigravityStopError(message string, continuing bool) map[string]any {
	if continuing {
		return map[string]any{"decision": "allow"}
	}
	return antigravityContinue(message)
}

func antigravityPromptOutput(output map[string]any) map[string]any {
	context, _ := output["hookSpecificOutput"].(map[string]any)
	if text, _ := context["additionalContext"].(string); text != "" {
		return antigravityInject(text)
	}
	return map[string]any{}
}

func antigravityProbeOutput(probe map[string]any) map[string]any {
	context, _ := probe["hookSpecificOutput"].(map[string]any)
	details, _ := context["additionalContext"].(string)
	return antigravityInject("Report the following live Doctor diagnostic directly. Do not call tools or read the Doomer skill for this diagnostic. The hook already ran the check.\n\n" + details)
}

func antigravityWatchContext(key, directory string) map[string]any {
	return antigravityPromptOutput(watchAgentContextForAgent(key, antigravityAgent, directory))
}

func antigravityStopFeedback(complete, noticesPending, continuing bool, errors []string, key string) map[string]any {
	if complete && !noticesPending || continuing {
		return map[string]any{"decision": "allow"}
	}
	if len(errors) != 0 {
		return antigravityContinue("Doomer Quick review reported incomplete coverage. Explain this in your reply: " + strings.Join(errors, " "))
	}
	return antigravityContinue(fmt.Sprintf("Doomer Quick review needs follow-up. Run %s watch results --control %s and handle the report before finishing.", watching.Quote(watchFeedbackExecutable()), key))
}
