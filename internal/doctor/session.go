package doctor

import (
	"fmt"
	"strings"
)

// SessionPrompt is the full prompt matched by the installed prompt hook.
// Keep it identical to the copyable prompt in the troubleshooting UI.
const SessionPrompt = `Doomer Doctor: Test this session

Please check the Quick review hook and watcher in this chat without editing files or sending source. Report only the live Doctor result from this turn, including the last confirmed step and next action. If no live Doctor result arrived, say “No hook receipt for this session” and ask me to check that the Doomer prompt hook is loaded and trusted in this agent profile, then retry this prompt.`

func IsSessionPrompt(prompt string) bool {
	prompt = strings.ReplaceAll(prompt, "\r\n", "\n")
	// Codex Desktop can serialize pasted newlines as Markdown hard breaks.
	prompt = strings.ReplaceAll(prompt, "\\\n", "\n")
	return strings.TrimSpace(prompt) == SessionPrompt
}

type SessionResult struct {
	Code  string `json:"code"`
	Label string `json:"label"`
	Last  string `json:"last_confirmed_step"`
	Next  string `json:"next"`
}

func SessionCheck(code string) SessionResult {
	switch code {
	case "watcher_ready":
		return SessionResult{code, "Hook and watcher verified", "Watcher initialized for an approved target in this workspace", "Run a first Quick review with a small edit after confirming upload approval."}
	case "checkout_unavailable":
		return SessionResult{code, "Workspace directory unavailable", "Agent called the hook", "Open the affected folder in this agent and retry the same prompt."}
	case "upload_approval_missing":
		return SessionResult{code, "Upload approval required", "Agent called the hook", "Check upload approval for the folder or its nested repositories for the selected service, then retry the same prompt."}
	case "watcher_credentials_unavailable":
		return SessionResult{code, "Watcher credentials unavailable", "Agent called the hook", "Check the selected account and profile with doomer doctor --no-upload, then retry the same prompt."}
	default:
		return SessionResult{"watcher_startup_unverified", "Watcher startup unverified", "Agent called the hook", "Run doomer doctor --no-upload in this workspace to inspect the installation and watcher settings."}
	}
}

func (r SessionResult) String() string {
	return fmt.Sprintf("Doomer Doctor session test\n%s [%s]\nLast confirmed step: %s\nNext: %s\nNo source or report was sent. The test ends before review submission and chat delivery.", r.Label, r.Code, r.Last, r.Next)
}
