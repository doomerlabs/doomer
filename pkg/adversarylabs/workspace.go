package adversarylabs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/doomerlabs/doomer/pkg/sourcesnapshot"
)

type WorkspaceLead struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Concern string `json:"concern"`
	Check   string `json:"check"`
}
type WorkspaceAssessment struct {
	Partial     bool            `json:"partial,omitempty"`
	Status      string          `json:"status"`
	FailureCode string          `json:"failure_code,omitempty"`
	Stage       string          `json:"stage,omitempty"`
	Leads       []WorkspaceLead `json:"leads"`
}
type WorkspaceReview struct {
	Scan                *WorkspaceScan       `json:"scan,omitempty"`
	Notices             []ClientNotice       `json:"notices,omitempty"`
	LookCloserThreshold *int                 `json:"look_closer_threshold,omitempty"`
	URL                 string               `json:"url,omitempty"`
	Anonymous           bool                 `json:"anonymous,omitempty"`
	Upgrade             *WorkspaceUpgrade    `json:"upgrade,omitempty"`
	LookCloserEnabled   *bool                `json:"look_closer_enabled,omitempty"`
	ID                  string               `json:"id"`
	Status              string               `json:"status"`
	Early               *WorkspaceAssessment `json:"early_assessment"`
	Error               string               `json:"error,omitempty"`
	Full                *WorkspaceFullReview `json:"full_review,omitempty"`
}
type WorkspaceFullReview struct {
	Enabled bool          `json:"enabled"`
	Status  string        `json:"status"`
	Result  *ReviewResult `json:"result,omitempty"`
}
type WorkspaceUserRequest struct {
	Prompt    string `json:"prompt"`
	SessionID string `json:"session_id"`
	TurnID    string `json:"turn_id"`
}
type WorkspaceHypothesis struct {
	Path       string `json:"path"`
	Line       int    `json:"line"`
	Hypothesis string `json:"hypothesis"`
	Check      string `json:"check"`
}
type WorkspaceSubmission struct {
	Scan               *WorkspaceScan `json:"scan,omitempty"`
	AgentHandoff       map[string]any `json:"agent_handoff,omitempty"`
	FullSnapshotID     string         `json:"full_snapshot_id,omitempty"`
	FullBaseSnapshotID string         `json:"full_base_snapshot_id,omitempty"`

	EvidenceContext         bool                        `json:"evidence_context,omitempty"`
	AgentAssessmentComplete bool                        `json:"agent_assessment_complete,omitempty"`
	GitIdentity             *sourcesnapshot.GitIdentity `json:"git_identity,omitempty"`
	LookCloserThreshold     *int                        `json:"look_closer_threshold,omitempty"`
	ReviewScope             string                      `json:"review_scope,omitempty"`
	LookCloser              *bool                       `json:"look_closer,omitempty"`
	FullReview              *bool                       `json:"full_review,omitempty"`
	Hypotheses              []WorkspaceHypothesis       `json:"hypotheses"`
	AgentDiff               string                      `json:"agent_diff,omitempty"`
	UserRequest             *WorkspaceUserRequest       `json:"user_request,omitempty"`
	RepositoryID            string                      `json:"repository_id"`
	SnapshotID              string                      `json:"snapshot_id"`
	BaseSnapshotID          string                      `json:"base_snapshot_id"`
	ReviewID                string                      `json:"review_id"`
	GroupID                 string                      `json:"review_group_id"`
	Revision                int                         `json:"revision"`
	Repository              string                      `json:"repository"`
	Branch                  string                      `json:"branch"`
	Diff                    string                      `json:"diff"`
	Continuity              bool                        `json:"review_continuity"`
	Client                  map[string]string           `json:"client"`
	PromptProvenance        any                         `json:"prompt_provenance,omitempty"`
}
type workspaceUpload struct {
	RepositoryID string             `json:"repository_id"`
	SnapshotID   string             `json:"snapshot_id"`
	Complete     bool               `json:"complete"`
	Checking     bool               `json:"checking"`
	PackURL      string             `json:"pack_url"`
	ProofURL     string             `json:"proof_url"`
	Missing      []workspaceMissing `json:"missing"`
	Finalize     string             `json:"finalize_url"`
}

type workspaceMissing struct {
	SHA  string `json:"sha256"`
	Size int    `json:"size"`
	URL  string `json:"upload_url"`
}

// Workspace snapshots use the same content-addressed upload as the desktop.
// Server-provided URLs are checked rather than followed with a bearer token.
func (c Client) UploadWorkspaceTree(ctx context.Context, token, repository string, entries []sourcesnapshot.Entry, blobs map[string][]byte) (string, string, error) {
	tree, err := c.UploadWorkspaceIncremental(ctx, token, repository, entries, blobs, nil, nil)
	return tree.RepositoryID, tree.SnapshotID, err
}

func workspaceID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}
func (c Client) workspaceRequest(ctx context.Context, token, method, path string, body []byte, out any) error {
	return c.workspaceRequestWithLimit(ctx, token, method, path, body, out, 1)
}

func (c Client) workspaceRequestWithLimit(ctx context.Context, token, method, path string, body []byte, out any, limitMiB int64) error {
	if _, err := validateBaseURL(c.BaseURL); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if method == http.MethodPut {
		req.Body = trackWorkspaceBody(ctx, req.Body)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return responseError(resp, token)
	}
	if out == nil || resp.StatusCode == 204 {
		return nil
	}
	return decodeJSONAtMost(resp.Body, out, limitMiB)
}
func (c Client) StartWorkspace(ctx context.Context, token string, input WorkspaceSubmission) (WorkspaceReview, error) {
	const endpoint = "/v1/reviews/workspace?view=status"
	var out WorkspaceReview
	err := c.postJSON(ctx, endpoint, input, token, &out)
	var response *ResponseError
	if input.EvidenceContext && input.FullReview == nil && errors.As(err, &response) && response.StatusCode == http.StatusBadRequest && response.Code == "invalid_evidence_context" {
		// Older servers reject automatic Deep on evidence packets before
		// creating a review. Preserve Quick with one compatible retry.
		disabled := false
		input.FullReview = &disabled
		err = c.postJSON(ctx, endpoint, input, token, &out)
	}
	// A submission can be accepted before its response is lost. Replay the
	// exact payload once while the caller still allows the operation. An HTTP
	// client timeout can occur while the caller's context remains live.
	if workspaceID(input.ReviewID) && ctx.Err() == nil && (retryableAPIError(err) || errors.Is(err, context.DeadlineExceeded)) {
		err = c.postJSON(ctx, endpoint, input, token, &out)
	}
	if err == nil && !workspaceID(out.ID) {
		err = fmt.Errorf("invalid workspace review identity")
	}
	return out, err
}
func (c Client) GetWorkspace(ctx context.Context, token, id string) (WorkspaceReview, error) {
	return c.getWorkspace(ctx, token, id, false)
}
func (c Client) GetWorkspaceResults(ctx context.Context, token, id string) (WorkspaceReview, error) {
	return c.getWorkspace(ctx, token, id, true)
}
func (c Client) getWorkspace(ctx context.Context, token, id string, results bool) (WorkspaceReview, error) {
	var out WorkspaceReview
	if !workspaceID(id) {
		return out, fmt.Errorf("invalid workspace review identity")
	}
	path := "/v1/reviews/workspace/" + url.PathEscape(id) + "?view=status"
	if results {
		path += "&results=full"
	}
	err := c.workspaceRequest(ctx, token, "GET", path, nil, &out)
	if err == nil && out.ID != id {
		err = fmt.Errorf("workspace review identity changed")
	}
	return out, err
}
func (c Client) ReportWorkspaceLead(ctx context.Context, token, id, lead, status, reason string, agrees *bool) error {
	if !workspaceID(id) || len(lead) != 64 {
		return fmt.Errorf("invalid feedback identity")
	}
	var out struct {
		Recorded bool `json:"recorded"`
	}
	if err := c.postJSON(ctx, "/v1/reviews/workspace/"+id+"/feedback", map[string]any{"lead_id": lead, "status": status, "reason": reason, "agrees": agrees}, token, &out); err != nil {
		return err
	}
	if !out.Recorded {
		return fmt.Errorf("service did not confirm the finding response was recorded")
	}
	return nil
}

type WorkspaceUpgrade struct {
	URL     string `json:"url"`
	Message string `json:"message"`
}

// PrepareWorkspace queues full snapshot preparation without creating a review.
func (c Client) PrepareWorkspace(ctx context.Context, token, repo, head, base, reviewID string) error {
	return c.postJSON(ctx, "/v1/repositories/prepare", map[string]string{"repository_id": repo, "snapshot_id": head, "base_snapshot_id": base, "review_id": reviewID}, token, nil)
}

// WorkspaceSnapshotID matches the canonical uploaded manifest (including field order).
func WorkspaceSnapshotID(repository string, entries []sourcesnapshot.Entry, blobs map[string][]byte) string {
	type file struct {
		Path string `json:"path"`
		SHA  string `json:"sha256"`
		Size int    `json:"size"`
		Mode string `json:"mode"`
	}
	files := make([]file, 0, len(entries))
	for _, e := range entries {
		files = append(files, file{e.Path, e.Hash, len(blobs[e.Hash]), e.Mode})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(struct {
		Repository string `json:"repository"`
		Files      []file `json:"files"`
	}{strings.TrimSpace(repository), files})
	return sourcesnapshot.Digest(bytes.TrimSuffix(encoded.Bytes(), []byte("\n")))
}

func (c Client) ReportWorkspaceLifecycle(ctx context.Context, token string, payload any) error {
	return c.postJSON(ctx, "/v1/reviews/workspace/lifecycle", payload, token, nil)
}

// WorkspaceReviewArea identifies a scored area requiring an agent assessment.
type WorkspaceReviewArea struct {
	ID       string  `json:"id"`
	Path     string  `json:"path"`
	Line     int     `json:"line"`
	Category string  `json:"category"`
	Question string  `json:"question"`
	Score    float64 `json:"score"`
}
