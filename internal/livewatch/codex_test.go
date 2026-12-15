package livewatch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/doomerlabs/doomer/pkg/adversarylabs"
)

func codexWatcher(t *testing.T, dir string, client Client, notices ...adversarylabs.ClientNotice) (string, <-chan error) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Unix IPC")
	}
	cfg := Config{ID: Key(t.TempDir()), ControlKey: Key(t.TempDir()), Directory: dir, Agent: "codex", RequireHypotheses: true}
	if len(notices) > 0 {
		cfg.Notices = func() []adversarylabs.ClientNotice { return notices }
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, cfg, client, func(context.Context, string) bool { return true }) }()
	for {
		if _, ok := Available(ctx, cfg.ControlKey); ok {
			return cfg.ControlKey, done
		}
		select {
		case err := <-done:
			t.Fatalf("watcher exited during startup: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestCodexConcurrentTurnsOnlyCaptureRegisteredCheckouts(t *testing.T) {
	dir := t.TempDir()
	repos := []string{makeRepository(t, dir, "first"), makeRepository(t, dir, "nested/second")}
	ctx := t.Context()
	var keys []string
	clients := []*fakeClient{{}, {}}
	for i, repo := range repos {
		key, _ := codexWatcher(t, dir, clients[i])
		if _, err := AddDirectory(ctx, key, repo); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	for _, repo := range repos {
		if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("after\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i, key := range keys {
		r, err := Call(ctx, key, "checkpoint")
		want, _ := filepath.EvalSymlinks(repos[i])
		if err != nil || len(r.HypothesisRequests) != 1 || r.HypothesisRequests[0].Repository != want || r.OtherReviewPending {
			t.Fatalf("turn %d captured another checkout: %+v %v", i, r, err)
		}
		if _, err = Call(ctx, key, "cancel"); err != nil {
			t.Fatal(err)
		}
		clients[i].mu.Lock()
		uploads := clients[i].uploads
		clients[i].mu.Unlock()
		if uploads != 0 {
			t.Fatal("full snapshot upload before assessment approval")
		}
	}
}

func TestCodexCommitReusesReadyReviewButNewContentGetsFreshAssessment(t *testing.T) {
	repo := makeRepository(t, t.TempDir(), "repo")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("checkout", "-b", "edits")
	client := &fakeClient{}
	key, _ := codexWatcher(t, repo, client)
	ctx := t.Context()
	edit := func(content string) HypothesisRequest {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		r, err := Call(ctx, key, "checkpoint")
		if err != nil || len(r.HypothesisRequests) != 1 {
			t.Fatalf("wanted one request: %+v %v", r, err)
		}
		return r.HypothesisRequests[0]
	}
	first := edit("changed\n")
	if _, err := SubmitHypotheses(ctx, key, HypothesisResponse{RequestID: first.ID, Hypotheses: []adversarylabs.WorkspaceHypothesis{}}); err != nil {
		t.Fatal(err)
	}
	checkReady := func() {
		t.Helper()
		r, err := Call(ctx, key, "checkpoint")
		if err != nil || r.ReviewPending || len(r.Results) != 1 || r.Results[0].Status != "ready" || r.Results[0].ID != first.ReviewID {
			t.Fatalf("did not preserve ready result: %+v %v", r, err)
		}
	}
	checkReady()
	git("commit", "-am", "commit identical source")
	checkReady()
	now := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(repo, "file.txt"), now, now); err != nil {
		t.Fatal(err)
	}
	checkReady()
	later := edit("another change\n")
	if later.Snapshot == first.Snapshot || later.DiffHash == first.DiffHash || later.ID == first.ID {
		t.Fatal("a real edit reused the old assessment")
	}
	if _, err := Call(ctx, key, "cancel"); err != nil {
		t.Fatal(err)
	}
}

func TestCodexStopDoesNotDrainBlockedReview(t *testing.T) {
	repo := makeRepository(t, t.TempDir(), "repo")
	client := &fakeClient{started: make(chan adversarylabs.WorkspaceSubmission, 1), block: true}
	key, done := codexWatcher(t, repo, client)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := Call(ctx, key, "checkpoint")
	if err != nil || len(r.HypothesisRequests) != 1 {
		t.Fatalf("checkpoint: %+v %v", r, err)
	}
	if _, err := SubmitHypotheses(ctx, key, HypothesisResponse{RequestID: r.HypothesisRequests[0].ID, Hypotheses: []adversarylabs.WorkspaceHypothesis{}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.started:
	case <-ctx.Done():
		t.Fatal("submission did not start")
	}
	r, err = Call(ctx, key, "finish")
	if err != nil || !r.ReviewPending || !r.WatcherClosed {
		t.Fatalf("finish should return pending immediately: %+v %v", r, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("Stop left a running review behind")
	}
}

type codexPendingSubmission struct {
	*fakeClient
	finished chan error
}

func (c *codexPendingSubmission) StartWorkspace(ctx context.Context, token string, input adversarylabs.WorkspaceSubmission) (adversarylabs.WorkspaceReview, error) {
	result, err := c.fakeClient.StartWorkspace(ctx, token, input)
	c.finished <- err
	return result, err
}

func TestCodexPendingNoticeCannotCancelApprovedSubmission(t *testing.T) {
	repo := makeRepository(t, t.TempDir(), "repo")
	release := make(chan struct{})
	client := &codexPendingSubmission{
		fakeClient: &fakeClient{started: make(chan adversarylabs.WorkspaceSubmission, 1), release: release},
		finished:   make(chan error, 1),
	}
	key, done := codexWatcher(t, repo, client, adversarylabs.ClientNotice{ID: "update", Revision: 1, NotifyUser: true})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := Call(ctx, key, "checkpoint")
	if err != nil || len(r.HypothesisRequests) != 1 {
		t.Fatalf("checkpoint: %+v %v", r, err)
	}
	if _, err := SubmitHypotheses(ctx, key, HypothesisResponse{RequestID: r.HypothesisRequests[0].ID, Hypotheses: []adversarylabs.WorkspaceHypothesis{}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.started:
	case <-ctx.Done():
		t.Fatal("submission did not start")
	}
	r, err = Call(ctx, key, "finish")
	if err != nil || !r.ReviewPending || !r.WatcherClosed || len(r.Notices) != 1 {
		t.Fatalf("Stop should close the listener before the submission finishes: %+v %v", r, err)
	}
	if _, live := Available(ctx, key); live {
		t.Fatal("pending notice held the turn open")
	}
	select {
	case err := <-client.finished:
		t.Fatalf("Stop aborted the submission before release: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-client.finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("pending notice kept the worker alive")
	}
}
