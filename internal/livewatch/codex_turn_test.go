package livewatch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/doomerlabs/doomer/pkg/adversarylabs"
)

func TestCodexIdenticalEditGetsFreshIDsAfterRevertAndInAnotherTurn(t *testing.T) {
	repo := makeRepository(t, t.TempDir(), "repo")
	file := filepath.Join(repo, "file.txt")
	ctx := t.Context()
	client := &fakeClient{}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	request := func(key string) HypothesisRequest {
		t.Helper()
		write("changed contents\n")
		r, err := Call(ctx, key, "checkpoint")
		if err != nil || len(r.HypothesisRequests) != 1 {
			t.Fatalf("expected a fresh assessment: %+v %v", r, err)
		}
		req := r.HypothesisRequests[0]
		if req.ID == "" || req.ReviewID == "" {
			t.Fatalf("missing request or review identity: %+v", req)
		}
		return req
	}
	stop := func(key string, done <-chan error) {
		t.Helper()
		if _, err := Call(ctx, key, "cancel"); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}

	key, done := codexWatcher(t, repo, client)
	first := request(key)
	if _, err := SubmitHypotheses(ctx, key, HypothesisResponse{RequestID: first.ID, Hypotheses: []adversarylabs.WorkspaceHypothesis{}}); err != nil {
		t.Fatal(err)
	}
	ready, err := Call(ctx, key, "checkpoint")
	if err != nil || ready.ReviewPending || len(ready.Results) != 1 || ready.Results[0].Status != "ready" || ready.Results[0].ID != first.ReviewID {
		t.Fatalf("first review did not complete: %+v %v", ready, err)
	}

	write("before\n")
	clean, err := Call(ctx, key, "checkpoint")
	if err != nil || clean.ReviewPending || len(clean.HypothesisRequests) != 0 || len(clean.Results) != 1 || clean.Results[0].Status != "unchanged" {
		t.Fatalf("reversion did not clear the ready review: %+v %v", clean, err)
	}
	reapplied := request(key)
	stop(key, done)

	write("before\n")
	nextKey, nextDone := codexWatcher(t, repo, client)
	next := request(nextKey)
	stop(nextKey, nextDone)

	for _, req := range []HypothesisRequest{reapplied, next} {
		if req.Snapshot != first.Snapshot || req.DiffHash != first.DiffHash {
			t.Fatal("the same edit must produce identical review inputs")
		}
		if req.ID == first.ID || req.ReviewID == first.ReviewID {
			t.Fatalf("identical edit reused the original request or review ID: %+v", req)
		}
	}
	if next.ID == reapplied.ID || next.ReviewID == reapplied.ReviewID {
		t.Fatal("new turn reused the previous turn's pending request or review ID")
	}
}
