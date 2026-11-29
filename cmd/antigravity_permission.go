package cmd

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/doomerlabs/doomer/internal/livewatch"
	watching "github.com/doomerlabs/doomer/internal/watch"
	"mvdan.cc/sh/v3/syntax"
)

func antigravityApproveCommand(ctx context.Context, home, hookKey string, hook antigravityHook) bool {
	var state agentHookState
	if runtime.GOOS == "windows" || watching.Read(filepath.Join(home, "state.json"), &state) != nil || state.AntigravityPermission != "allow" {
		return false
	}
	var args struct {
		Command string `json:"CommandLine"`
	}
	if json.Unmarshal(hook.Tool.Args, &args) != nil {
		return false
	}
	key := antigravityReviewControl(args.Command, watchFeedbackExecutable())
	if key == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	watcher, ok := livewatch.Available(ctx, hookKey)
	return ok && watcher.ControlKey == key
}

// Only a direct native review command may be approved. Use the shell AST to
// reject expansion, pipelines, compound commands and file redirects. The two
// submission commands accept one literal heredoc, matching the review protocol.
func antigravityReviewControl(command, executable string) string {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) != 1 || !filepath.IsAbs(executable) {
		return ""
	}
	stmt := file.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Negated || stmt.Background || len(call.Assigns) != 0 || len(call.Args) < 5 {
		return ""
	}
	program := call.Args[0]
	if command[program.Pos().Offset():program.End().Offset()] != watching.Quote(executable) {
		return ""
	}
	args := make([]string, 0, len(call.Args)-1)
	for _, arg := range call.Args[1:] {
		var word strings.Builder
		for _, part := range arg.Parts {
			switch part := part.(type) {
			case *syntax.Lit:
				word.WriteString(part.Value)
			case *syntax.SglQuoted:
				if part.Dollar {
					return ""
				}
				word.WriteString(part.Value)
			default:
				return ""
			}
		}
		args = append(args, word.String())
	}
	if args[0] != "watch" {
		return ""
	}
	verb, rest := args[1], args[2:]
	if verb == "findings" {
		if rest[0] != "ls" && rest[0] != "respond" {
			return ""
		}
		verb, rest = rest[0], rest[1:]
	}
	if len(rest) < 2 || rest[0] != "--control" || !watchControlKey.MatchString(rest[1]) {
		return ""
	}
	key, extra := rest[1], rest[2:]
	switch verb {
	case "hypotheses", "respond":
		if len(extra) != 0 || len(stmt.Redirs) != 1 {
			return ""
		}
		redirect := stmt.Redirs[0]
		if redirect.Op != syntax.Hdoc || redirect.N != nil || redirect.Hdoc == nil || len(redirect.Word.Parts) != 1 {
			return ""
		}
		delimiter, ok := redirect.Word.Parts[0].(*syntax.SglQuoted)
		if !ok || delimiter.Dollar || !slices.Contains([]string{"DOOMER_RESPONSES", "DOOMER_HYPOTHESES"}, delimiter.Value) {
			return ""
		}
	case "results":
		if len(stmt.Redirs) != 0 || (len(extra) != 0 && (len(extra) != 2 || extra[0] != "--diff-request" || !watchControlKey.MatchString(extra[1]))) {
			return ""
		}
	case "ls":
		if len(stmt.Redirs) != 0 || len(extra) != 0 {
			return ""
		}
	default:
		return ""
	}
	return key
}
