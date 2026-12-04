package adversarylabs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

type WorkspaceScan struct {
	Version     int      `json:"version"`
	Scope       string   `json:"scope"`
	Adversaries []string `json:"adversaries,omitempty"`
}

type ScanCatalog struct {
	Version           int      `json:"version"`
	Adversaries       []string `json:"adversaries"`
	Categories        []string `json:"categories"`
	SnapshotScreening bool     `json:"snapshot_screening"`
	PQCAssessment     string   `json:"pqc_assessment"`
	PQCResultCache    bool     `json:"pqc_result_cache"`
	PQCSavedGroups    bool     `json:"pqc_saved_groups"`
}

func (c Client) WorkspaceScanCatalog(ctx context.Context, token string, quick bool) (ScanCatalog, error) {
	var catalog ScanCatalog
	endpoint := "/v1/reviews/workspace/scan"
	if quick {
		endpoint += "?catalog=quick"
	}
	err := c.workspaceRequest(ctx, token, http.MethodGet, endpoint, nil, &catalog)
	return catalog, err
}

type ScanCandidate struct {
	Path     string `json:"path"`
	Side     string `json:"side"`
	Line     int    `json:"line"`
	Anchor   int    `json:"anchor_line"`
	RuleID   string `json:"rule_id"`
	Category string `json:"category"`
	Signal   string `json:"signal"`
	Failure  string `json:"failure"`
	Positive string `json:"positive"`
	Negative string `json:"negative"`
	Check    string `json:"check,omitempty"`
}

type ScanScreening struct {
	Candidates  []ScanCandidate `json:"candidates"`
	Files       int             `json:"files_screened"`
	Complete    bool            `json:"complete"`
	Assessment  *ScanAssessment `json:"assessment,omitempty"`
	ReusedFiles *int            `json:"reused_files,omitempty"`
}

type ScanAssessment struct {
	Method    string         `json:"method"`
	Decisions []ScanDecision `json:"decisions"`
}

type ScanDecision struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Side     string `json:"side"`
	RuleID   string `json:"rule_id"`
	Signal   string `json:"signal"`
	Outcome  string `json:"outcome"`
	Severity string `json:"severity,omitempty"`
}

type WorkspaceScanSource struct {
	RepositoryID   string `json:"repository_id,omitempty"`
	BaseSnapshotID string `json:"base_snapshot_id,omitempty"`
	SnapshotID     string `json:"snapshot_id,omitempty"`
}

func (c Client) ScreenWorkspaceScan(ctx context.Context, token, scope, diff string, source WorkspaceScanSource, categories []string, assessment string) (ScanScreening, error) {
	return c.screenWorkspaceScan(ctx, token, scope, diff, source, categories, assessment, false)
}

func (c Client) RescreenWorkspaceTree(ctx context.Context, token string, source WorkspaceScanSource, categories []string, assessment string) (ScanScreening, error) {
	return c.screenWorkspaceScan(ctx, token, "tree", "", source, categories, assessment, true)
}

func (c Client) screenWorkspaceScan(ctx context.Context, token, scope, diff string, source WorkspaceScanSource, categories []string, assessment string, force bool) (ScanScreening, error) {
	if categories == nil {
		categories = []string{}
	}
	input := struct {
		Version    int      `json:"version"`
		Scope      string   `json:"scope"`
		Diff       string   `json:"diff,omitempty"`
		Categories []string `json:"categories"`
		Assessment string   `json:"assessment,omitempty"`
		Force      bool     `json:"force,omitempty"`
		WorkspaceScanSource
	}{1, scope, diff, categories, assessment, force, source}
	var result ScanScreening
	err := c.postJSON(ctx, "/v1/reviews/workspace/scan", input, token, &result)
	return result, err
}

type ScanExplanation struct {
	Evidence string `json:"evidence"`
	Risk     string `json:"risk"`
	Limits   string `json:"limits,omitempty"`
	Group    string `json:"group"`
}

type ScanExplanationCache struct {
	Entries map[string]ScanExplanation `json:"entries"`
	Saved   bool                       `json:"saved"`
	Exact   bool                       `json:"exact"`
	ScanID  string                     `json:"scan_id,omitempty"`
}

func (c Client) WorkspaceScanExplanations(ctx context.Context, token string, source WorkspaceScanSource, fingerprint string, save map[string]ScanExplanation) (ScanExplanationCache, error) {
	return c.workspaceScanExplanations(ctx, token, source, fingerprint, save, nil)
}

func (c Client) SaveWorkspaceScanReport(ctx context.Context, token string, source WorkspaceScanSource, fingerprint string, entries map[string]ScanExplanation, report any) (string, error) {
	response, err := c.workspaceScanExplanations(ctx, token, source, fingerprint, entries, report)
	if err == nil && response.ScanID == "" {
		return "", fmt.Errorf("Doomer did not return a saved scan ID")
	}
	return response.ScanID, err
}

func (c Client) workspaceScanExplanations(ctx context.Context, token string, source WorkspaceScanSource, fingerprint string, save map[string]ScanExplanation, report any) (ScanExplanationCache, error) {
	input := struct {
		Version int `json:"version"`
		WorkspaceScanSource
		Fingerprint string                     `json:"fingerprint"`
		Entries     map[string]ScanExplanation `json:"entries,omitempty"`
		Report      any                        `json:"report,omitempty"`
	}{1, source, fingerprint, save, report}
	var result ScanExplanationCache
	if err := c.postJSON(ctx, "/v1/reviews/workspace/scan/explanations", input, token, &result); err != nil {
		return result, err
	}
	if len(save) > 0 && !result.Saved || len(save) == 0 && result.Entries == nil {
		return result, fmt.Errorf("Doomer did not confirm the PQC explanation cache request")
	}
	return result, nil
}

type SavedWorkspaceScan struct {
	Version    int             `json:"version"`
	SnapshotID string          `json:"snapshot_id"`
	Report     json.RawMessage `json:"report"`
}

func (c Client) SavedWorkspaceScan(ctx context.Context, token, id string) (SavedWorkspaceScan, error) {
	var saved SavedWorkspaceScan
	err := c.workspaceRequestWithLimit(ctx, token, http.MethodGet, "/v1/reviews/workspace/scan/saved?scan_id="+url.QueryEscape(id), nil, &saved, 9)
	return saved, err
}
