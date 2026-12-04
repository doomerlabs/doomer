package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/doomerlabs/doomer/internal/application"
	quick "github.com/doomerlabs/doomer/internal/scan"
	watching "github.com/doomerlabs/doomer/internal/watch"
	"github.com/doomerlabs/doomer/pkg/adversarylabs"
	"github.com/spf13/cobra"
)

type savedPQCReport struct {
	TreeSHA      string                 `json:"tree_sha"`
	Head         string                 `json:"head"`
	Explanations []quick.PQCExplanation `json:"explanations"`
	Groups       []quick.PQCGroup       `json:"groups"`
}

type scanGroupPage struct {
	ScanID       string                 `json:"scan_id"`
	SnapshotID   string                 `json:"snapshot_id"`
	Scope        string                 `json:"scope"`
	TreeSHA      string                 `json:"tree_sha"`
	Head         string                 `json:"head"`
	Index        int                    `json:"index,omitempty"`
	Total        int                    `json:"total_groups"`
	Group        *quick.PQCGroup        `json:"group,omitempty"`
	Explanations []quick.PQCExplanation `json:"explanations,omitempty"`
	NextAfter    string                 `json:"next_after,omitempty"`
	seenCounts   map[string]int
}

type scanProgress struct {
	ScanID string         `json:"scan_id"`
	After  string         `json:"after,omitempty"` // legacy position
	Seen   map[string]int `json:"seen,omitempty"`
}

func withScanProgress(api, profile, checkout string, fn func(file string) error) error {
	root, _, err := consentPaths(api, profile)
	if err != nil {
		return err
	}
	checkout, err = filepath.EvalSymlinks(checkout)
	if err != nil {
		return err
	}
	key := watching.Key(checkout)
	directory := filepath.Join(root, "scan-progress")
	return watching.Locked(directory, key, func() error { return fn(filepath.Join(directory, key+".json")) })
}

func rememberScanProgress(api, profile, checkout string, report scanReport, load func(string) (adversarylabs.SavedWorkspaceScan, error)) error {
	return withScanProgress(api, profile, checkout, func(file string) error {
		var progress scanProgress
		if err := watching.Read(file, &progress); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		} else if err == nil && progress.ScanID == report.SavedScanID {
			return nil
		}
		if progress.ScanID != "" && progress.After != "" && len(report.Explanations) > 0 {
			saved, err := load(progress.ScanID)
			if err != nil {
				return fmt.Errorf("read previous scan progress: %w", err)
			}
			if err := progress.upgrade(saved); err != nil {
				return err
			}
		}
		// Forget findings that disappeared. If one returns in a later scan, show it again.
		current := scanLeadCounts(report.Explanations)
		for key, count := range progress.Seen {
			if current[key] == 0 {
				delete(progress.Seen, key)
			} else {
				progress.Seen[key] = min(count, current[key])
			}
		}
		progress.ScanID, progress.After = report.SavedScanID, ""
		return watching.Write(file, progress)
	})
}

func scanLeadCounts(explanations []quick.PQCExplanation) map[string]int {
	counts := make(map[string]int)
	for _, explanation := range explanations {
		counts[scanLeadKey(explanation)]++
	}
	return counts
}

func scanLeadKey(explanation quick.PQCExplanation) string {
	lead := explanation.Lead
	// Line numbers, model prose, and report-local IDs can change between scans.
	return watching.Key(strings.Join([]string{explanation.Group, lead.Path, lead.Side, lead.Rule, lead.Signal, lead.Outcome, lead.Severity}, "\x00"))
}

func (p *scanProgress) markSeen(counts map[string]int) {
	if p.Seen == nil {
		p.Seen = make(map[string]int)
	}
	for key, count := range counts {
		p.Seen[key] = max(p.Seen[key], count)
	}
}

func (p *scanProgress) upgrade(saved adversarylabs.SavedWorkspaceScan) error {
	if p.After == "" {
		return nil
	}
	report, err := decodeSavedPQCReport(saved)
	if err != nil {
		return err
	}
	groups, err := savedPQCGroupExplanations(report)
	if err != nil {
		return err
	}
	for i, group := range report.Groups {
		p.markSeen(scanLeadCounts(groups[i]))
		if group.ID == p.After {
			p.After = ""
			return nil
		}
	}
	return fmt.Errorf("previous group cursor %q does not exist in the saved scan", p.After)
}

func newScanNextCommand(app *application.App, api, profile, format *string) *cobra.Command {
	var after string
	cmd := &cobra.Command{Use: "next", Short: "Read the next group from this checkout's saved PQC scan",
		Long: "Read and advance one group in the last saved PQC scan for this checkout and Doomer profile. This reads the saved report without scanning, uploading, or calling a model.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if *format != "prompt" {
				if _, err := validateFormat(*format, false); err != nil {
					return fmt.Errorf("--format must be text, json, or prompt")
				}
			}
			for _, flag := range []string{"scope", "base", "head", "include", "verbose"} {
				if cmd.Flags().Changed(flag) {
					return fmt.Errorf("--%s does not apply to saved scan groups", flag)
				}
			}
			checkout, err := watching.Root(cmd.Context(), ".")
			if err != nil {
				return err
			}
			return withScanProgress(*api, *profile, checkout, func(file string) error {
				var progress scanProgress
				if err := watching.Read(file, &progress); errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("no saved PQC scan for this checkout; run scan quick --category pqc --scope tree --explain here first")
				} else if err != nil {
					return err
				}
				if progress.ScanID == "" {
					return writeScanGroupPage(cmd, *format, scanGroupPage{Scope: "tree"})
				}
				auth, err := reviewAuth(app, *api, *profile)
				if err != nil {
					return err
				}
				client := adversarylabs.NewClientWithBaseURL(adversarylabs.ConfigStore{}, *api)
				saved, err := client.SavedWorkspaceScan(cmd.Context(), auth.Token, progress.ScanID)
				if err != nil {
					return err
				}
				upgraded := progress.After != ""
				if err := progress.upgrade(saved); err != nil {
					return err
				}
				if cmd.Flags().Changed("after") && after == "" {
					progress.Seen = nil
				}
				page, err := scanGroupAfter(progress.ScanID, after, saved, progress.Seen)
				if err != nil {
					return err
				}
				if err := writeScanGroupPage(cmd, *format, page); err != nil {
					return err
				}
				if page.Group != nil {
					progress.markSeen(page.seenCounts)
				} else if !upgraded {
					return nil
				}
				return watching.Write(file, progress)
			})
		},
	}
	cmd.Flags().StringVar(&after, "after", "", "start after this group (an explicit empty value resets progress)")
	return cmd
}

func decodeSavedPQCReport(saved adversarylabs.SavedWorkspaceScan) (savedPQCReport, error) {
	var report savedPQCReport
	if saved.Version != 1 || json.Unmarshal(saved.Report, &report) != nil || len(report.Groups) == 0 {
		return savedPQCReport{}, fmt.Errorf("Doomer returned an invalid saved PQC report")
	}
	return report, nil
}

func savedPQCGroupExplanations(report savedPQCReport) ([][]quick.PQCExplanation, error) {
	byID := make(map[int]quick.PQCExplanation, len(report.Explanations))
	for _, explanation := range report.Explanations {
		byID[explanation.Lead.ID] = explanation
	}
	groups := make([][]quick.PQCExplanation, len(report.Groups))
	for i, group := range report.Groups {
		if group.ID == "" || len(group.LeadIDs) == 0 || len(group.Locations) == 0 {
			return nil, fmt.Errorf("Doomer returned an invalid saved PQC group")
		}
		for _, id := range group.LeadIDs {
			explanation, ok := byID[id]
			if !ok || explanation.Group != group.ID {
				return nil, fmt.Errorf("Doomer returned a saved PQC group with invalid lead references")
			}
			groups[i] = append(groups[i], explanation)
		}
	}
	return groups, nil
}

func scanGroupAfter(id, after string, saved adversarylabs.SavedWorkspaceScan, seen map[string]int) (scanGroupPage, error) {
	report, err := decodeSavedPQCReport(saved)
	if err != nil {
		return scanGroupPage{}, err
	}
	groups, err := savedPQCGroupExplanations(report)
	if err != nil {
		return scanGroupPage{}, err
	}
	start := 0
	if after != "" {
		for start < len(report.Groups) && report.Groups[start].ID != after {
			start++
		}
		if start == len(report.Groups) {
			return scanGroupPage{}, fmt.Errorf("group cursor %q does not exist in this saved scan", after)
		}
		start++
	}
	page := scanGroupPage{ScanID: id, SnapshotID: saved.SnapshotID, Scope: "tree", TreeSHA: report.TreeSHA, Head: report.Head, Total: len(report.Groups)}
	for i := start; i < len(groups); i++ {
		counts := make(map[string]int)
		var unseen []quick.PQCExplanation
		for _, explanation := range groups[i] {
			key := scanLeadKey(explanation)
			counts[key]++
			if counts[key] > seen[key] {
				unseen = append(unseen, explanation)
			}
		}
		if len(unseen) == 0 {
			continue
		}
		if page.Group != nil {
			page.NextAfter = page.Group.ID
			break
		}
		group := quick.GroupPQCExplanations(unseen)[0]
		group.Title = report.Groups[i].Title
		page.Index, page.Group, page.Explanations, page.seenCounts = i+1, &group, unseen, counts
	}
	return page, nil
}

func writeScanGroupPage(cmd *cobra.Command, format string, page scanGroupPage) error {
	out := cmd.OutOrStdout()
	if format == "json" {
		return writeJSON(out, "scan-group", page)
	}
	if page.Group == nil {
		if page.Total == 0 {
			_, err := fmt.Fprintln(out, "No groups in this checkout's last PQC scan.")
			return err
		}
		_, err := fmt.Fprintln(out, "No more groups in this saved scan.")
		return err
	}
	if format == "prompt" {
		data, err := json.MarshalIndent(page, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "%s\n%s\n", pqcReviewPrompt, data)
		return err
	}
	byID := make(map[int]quick.PQCExplanation, len(page.Explanations))
	for _, explanation := range page.Explanations {
		byID[explanation.Lead.ID] = explanation
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Saved PQC scan · group %d of %d\n\n", page.Index, page.Total)
	writePQCExplanationGroup(&text, page.Index, *page.Group, byID)
	_, err := fmt.Fprint(out, text.String())
	return err
}
