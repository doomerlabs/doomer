package doctor

import (
	"strings"
	"testing"
)

func TestIsSessionPrompt(t *testing.T) {
	escaped := strings.ReplaceAll(SessionPrompt, "\n", "\\\n")
	for _, tt := range []struct {
		name, prompt string
		want         bool
	}{
		{"literal", SessionPrompt, true},
		{"Codex Desktop hard breaks", escaped, true},
		{"hard breaks with CRLF", strings.ReplaceAll(escaped, "\n", "\r\n"), true},
		{"escaped leading newline", "\\\n" + escaped, false},
		{"escaped trailing newline", escaped + "\\\n", false},
		{"padded prompt", "  " + escaped + "\n", true},
		{"additional request", escaped + "\nMake an edit.", false},
		{"changed test", strings.Replace(escaped, "without editing", "after editing", 1), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsSessionPrompt(tt.prompt); got != tt.want {
				t.Errorf("IsSessionPrompt returned %v, want %v", got, tt.want)
			}
		})
	}
}
