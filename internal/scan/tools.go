package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/doomerlabs/doomer/pkg/sourcesnapshot"
)

type scanTools struct {
	sources      map[string]map[string][]byte
	hunks        []hunk
	calls, bytes int
}

func sourceFiles(m sourcesnapshot.Manifest) (map[string]map[string][]byte, error) {
	files := map[string]map[string][]byte{"head": {}, "base": {}}
	for side, entries := range map[string][]sourcesnapshot.Entry{"head": m.Target, "base": m.Base} {
		for _, entry := range entries {
			data, found := m.Blobs[entry.Hash]
			if !found {
				return nil, fmt.Errorf("Quick scan source unavailable for %s path %q", side, entry.Path)
			}
			if len(data) > 0 {
				files[side][entry.Path] = data
			}
		}
	}
	return files, nil
}

var toolDefinitions = []any{
	scanTool("read_source", "Read up to 60 lines of a path from the captured head or base.", map[string]string{"path": "string", "side": "string", "start": "integer", "end": "integer"}, "path", "side", "start", "end"),
	scanTool("read_diff", "Read the captured patch for an exact path near a head-side line in diff scope.", map[string]string{"path": "string", "line": "integer"}, "path", "line"),
	scanTool("search_source", "Search eligible captured head paths for an exact literal. Optionally supply a path prefix.", map[string]string{"query": "string", "prefix": "string"}, "query"),
}

func scanTool(name, description string, fields map[string]string, required ...string) any {
	properties := map[string]any{}
	for field, kind := range fields {
		properties[field] = map[string]string{"type": kind}
	}
	return map[string]any{"type": "function", "function": map[string]any{
		"name": name, "description": description, "parameters": map[string]any{
			"type": "object", "properties": properties, "required": required, "additionalProperties": false,
		},
	}}
}

func (t *scanTools) call(ctx context.Context, call toolCall) (string, error) {
	if call.Type != "function" || call.ID == "" || len(call.ID) > 200 || len(call.Function.Arguments) > 2048 {
		return "", fmt.Errorf("invalid Quick model tool request")
	}
	t.calls++
	if t.calls > maxToolCalls {
		return "", fmt.Errorf("Quick assessment exhausted its repository tool budget")
	}
	var args struct {
		Path, Side, Query, Prefix string
		Start, End, Line          int
	}
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		return "Invalid arguments.", nil
	}
	result := "No eligible data for those arguments."
	switch call.Function.Name {
	case "read_source":
		if args.Start > 0 && args.End >= args.Start && args.End-args.Start < 60 {
			if excerpt := t.sourceExcerpt(args.Side, args.Path, args.Start, args.End); excerpt != "" {
				result = excerpt
			}
		}
	case "read_diff":
		if args.Line > 0 {
			for _, h := range t.hunks {
				if h.path == args.Path && args.Line >= max(1, h.head) && args.Line <= h.anchor(args.Line) {
					result = fmt.Sprintf("Base starts at %d; head starts at %d\n%s", h.old, h.head, truncate(h.text, 7000))
					break
				}
			}
		}
	case "search_source":
		if args.Query != "" && len(args.Query) <= 200 {
			var matches []string
			names := make([]string, 0, len(t.sources["head"]))
			for name := range t.sources["head"] {
				if strings.HasPrefix(name, args.Prefix) {
					names = append(names, name)
				}
			}
			sort.Strings(names)
			for _, path := range names {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				i := 0
				for line := range strings.SplitSeq(string(t.sources["head"][path]), "\n") {
					i++
					if strings.Contains(line, args.Query) {
						matches = append(matches, fmt.Sprintf("%s:%d %s", path, i, truncate(line, 250)))
						if len(matches) == 12 {
							break
						}
					}
				}
				if len(matches) == 12 {
					break
				}
			}
			if len(matches) > 0 {
				result = strings.Join(matches, "\n")
			}
		}
	default:
		return "", fmt.Errorf("Quick model requested an unsupported tool")
	}
	t.bytes += len(result)
	if t.bytes > maxToolBytes {
		return "", fmt.Errorf("Quick assessment exhausted its repository evidence budget")
	}
	return result, nil
}

func (t *scanTools) sourceExcerpt(side, path string, start, end int) string {
	data := t.sources[side][path]
	if len(data) == 0 {
		return ""
	}
	var out strings.Builder
	number := 0
	for line := range strings.SplitSeq(strings.TrimSuffix(string(data), "\n"), "\n") {
		number++
		if number > end || out.Len() >= 6000 {
			break
		}
		if number >= start {
			fmt.Fprintf(&out, "%d %s\n", number, truncate(line, 1000))
		}
	}
	return out.String()
}
