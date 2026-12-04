package scan

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/doomerlabs/doomer/pkg/sourcesnapshot"
)

type hunk struct {
	path             string
	old, head, count int
	rows             []string
	text             string
}

func (h hunk) anchor(line int) int {
	return max(1, min(line, h.head+max(0, h.count-1)))
}

var hunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,[0-9]+)? \+([0-9]+)(?:,([0-9]+))? @@`)

func parseHunks(diff string) ([]hunk, error) {
	var result []hunk
	var oldPath, newPath string
	var current *hunk
	for row := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(row, "diff --git "):
			current, oldPath, newPath = nil, "", ""
		case strings.HasPrefix(row, "@@ "):
			matches := hunkHeader.FindStringSubmatch(row)
			name := newPath
			if name == "" {
				name = oldPath
			}
			if matches == nil || !sourcesnapshot.ValidPath(name) {
				return nil, fmt.Errorf("invalid captured scan diff")
			}
			old, _ := strconv.Atoi(matches[1])
			head, _ := strconv.Atoi(matches[2])
			count := 1
			if matches[3] != "" {
				count, _ = strconv.Atoi(matches[3])
			}
			result = append(result, hunk{path: name, old: old, head: head, count: count})
			current = &result[len(result)-1]
		case current != nil && row != "" && strings.ContainsRune("+- ", rune(row[0])):
			current.rows = append(current.rows, row)
		case current == nil && strings.HasPrefix(row, "--- "):
			oldPath = diffPath(row[4:], "a/")
		case current == nil && strings.HasPrefix(row, "+++ "):
			newPath = diffPath(row[4:], "b/")
		}
	}
	for i := range result {
		result[i].text = strings.Join(result[i].rows, "\n")
	}
	return result, nil
}

func diffPath(line, prefix string) string {
	value, _, _ := strings.Cut(line, "\t")
	if unquoted, err := strconv.Unquote(value); err == nil {
		value = unquoted
	}
	if !strings.HasPrefix(value, prefix) {
		return ""
	}
	return strings.TrimPrefix(value, prefix)
}

func truncate(value string, size int) string {
	if len(value) <= size {
		return value
	}
	for i := range value {
		if i >= size {
			return value[:i]
		}
	}
	return value
}
