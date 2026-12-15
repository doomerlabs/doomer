package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/doomerlabs/doomer/internal/livewatch"
	watching "github.com/doomerlabs/doomer/internal/watch"
	"github.com/doomerlabs/doomer/pkg/adversarylabs"
)

func TestWatchTokenPrefersScopedAccount(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOOMER_TOKEN", "")
	t.Setenv("DOOMER_PROFILE", "")
	t.Setenv("DOOMER_CONFIG_DIR", dir)
	api := "https://doomer.ai/api"
	store := adversarylabs.ConfigStore{Path: filepath.Join(dir, "config.json")}
	if err := store.SetAuth(adversarylabs.AuthKey(api, "default"), adversarylabs.Auth{Token: "account-token"}); err != nil {
		t.Fatal(err)
	}
	state := agentHookState{Identities: map[string]string{api: "anonymous-token", "http://localhost:3000/api": "local-anonymous"}, CredentialDirs: map[string]string{api: dir}}
	check := func(service, want string) {
		t.Helper()
		got, err := watchToken(NewRootCommand(), service, state, watchEnvironment{})
		if err != nil || got != want {
			t.Fatalf("credential resolution: got %q, err %v", got, err)
		}
	}
	check(api, "account-token")
	check("http://localhost:3000/api", "local-anonymous")
	t.Setenv("DOOMER_CONFIG_DIR", "")
	check(api, "account-token") // Onboard's service-specific directory survives missing inherited env.
	t.Setenv("DOOMER_TOKEN", "explicit-token")
	check(api, "explicit-token")
}

func TestWatchTokenHonorsProfileAndRejectsExpiredLogin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOOMER_TOKEN", "")
	t.Setenv("DOOMER_CONFIG_DIR", dir)
	t.Setenv("DOOMER_PROFILE", "work")
	api := "https://doomer.ai/api"
	store := adversarylabs.ConfigStore{Path: filepath.Join(dir, "config.json")}
	if err := store.SetAuth(adversarylabs.AuthKey(api, "work"), adversarylabs.Auth{Token: "work-account"}); err != nil {
		t.Fatal(err)
	}
	state := agentHookState{Identities: map[string]string{api: "anonymous-token"}}
	got, err := watchToken(NewRootCommand(), api, state, watchEnvironment{})
	if err != nil || got != "work-account" {
		t.Fatalf("wrong profile: %q, %v", got, err)
	}
	if err := store.SetAuth(adversarylabs.AuthKey(api, "work"), adversarylabs.Auth{Token: "expired", ExpiresAt: time.Now().Add(-time.Hour).Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if _, err := watchToken(NewRootCommand(), api, state, watchEnvironment{}); err == nil || !strings.Contains(err.Error(), "--profile 'work' login --device") {
		t.Fatalf("expired account must retain its identity and explain recovery: %v", err)
	}
}

func TestForegroundWatchRunsUntilCallerStopsIt(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	api := "http://localhost:1/api"
	t.Setenv("DOOMER_HOME", home)
	t.Setenv("DOOMER_TOKEN", "test")
	t.Setenv("DOOMER_API_URL", "https://doomer.ai/api")
	t.Setenv("DOOMER_CONFIG_DIR", t.TempDir())
	if err := os.WriteFile(filepath.Join(workspace, ".doomer.env"), []byte("DOOMER_API_URL="+api+"\nDOOMER_TOKEN=\n"), 0600); err != nil {
		t.Fatal(err)
	}
	state := map[string]any{"version": 1, "api": "https://doomer.ai/api", "identities": map[string]string{api: "local-token"}, "grants": []any{map[string]any{"scope": "global", "api": api, "approvedAt": time.Now().UTC()}}}
	data, _ := json.Marshal(state)
	if err := os.WriteFile(filepath.Join(home, "state.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := NewRootCommand()
	c.SetArgs([]string{"watch", "--", workspace})
	c.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- c.Execute() }()
	select {
	case err := <-done:
		t.Fatalf("watch exited before caller stopped it: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not stop")
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 1 {
		t.Fatalf("watch wrote runtime files: %v %v", entries, err)
	}
}

func TestWatchConsentTracksUninstallAndAccountRecovery(t *testing.T) {
	home := t.TempDir()
	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "unavailable", 503)
			return
		}
		_, _ = w.Write([]byte(`{"id":"verified-account"}`))
	}))
	defer server.Close()
	state := map[string]any{"grants": []any{map[string]any{"scope": "global", "api": server.URL, "approvedAt": time.Now()}}}
	raw, _ := json.Marshal(state)
	if err := os.WriteFile(filepath.Join(home, "state.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	config := watchConfiguration{ManagerHome: home}
	config.API, config.Agent, config.Token = server.URL, "codex", "test-token"
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", t.TempDir())
	environment := watchEnvironment{"DOOMER_TOKEN": "test-token", "DOOMER_CONFIG_DIR": dir, "DOOMER_PROFILE": "work"}
	command := NewRootCommand()
	command.SetContext(context.Background())
	read := func() *livewatch.ConsentEvidence {
		return currentWatchConsent(command, config, environment, dir, "work")
	}
	if read() != nil {
		t.Fatal("unverified account emitted consent")
	}
	fail.Store(false)
	if got := read(); got == nil || got.Account != "verified-account" {
		t.Fatal("account verification did not recover", got)
	}
	if err := os.WriteFile(filepath.Join(home, "uninstalling.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if read() != nil {
		t.Fatal("uninstall retained consent evidence")
	}
	if err := os.Remove(filepath.Join(home, "uninstalling.json")); err != nil {
		t.Fatal(err)
	}
	config.Token = "doomer_anon_" + strings.Repeat("a", 43)
	environment["DOOMER_TOKEN"] = config.Token
	evidence := read()
	if evidence == nil || evidence.Account != "anonymous:"+watching.Key(config.Token) ||
		evidence.ApprovedAt == nil || !evidence.AllRepositories || len(evidence.RepositoryIdentities) != 0 {
		t.Fatal("anonymous scope does not match policy", evidence)
	}
	environment["DOOMER_PROFILE"] = "other"
	if read() != nil {
		t.Fatal("a changed profile retained consent despite the same anonymous identity")
	}
	environment["DOOMER_PROFILE"] = "work"
	raw, _ = json.Marshal(evidence)
	if strings.Contains(string(raw), config.Token) {
		t.Fatal("anonymous token disclosed")
	}
	// Malformed anonymous credentials cannot use the locally validated identity
	// path. They must pass ordinary service verification, which fails here.
	fail.Store(true)
	config.Token = "doomer_anon_bad"
	environment["DOOMER_TOKEN"] = config.Token
	if read() != nil {
		t.Fatal("malformed anonymous credential emitted consent")
	}
	config.Token = "doomer_anon_" + strings.Repeat("a", 43)
	environment["DOOMER_TOKEN"] = config.Token
	if err := os.WriteFile(filepath.Join(home, "uninstalling.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if read() != nil {
		t.Fatal("uninstall retained anonymous consent")
	}
}

func TestWatchManagedCredentialIgnoresUserOverridesAndFailsClosed(t *testing.T) {
	dir := t.TempDir()
	api := "https://pilot.example/api"
	state := agentHookState{API: api, CredentialDirs: map[string]string{api: dir}, Identities: map[string]string{api: "anonymous"}}
	if err := json.Unmarshal([]byte(`{"managed":{"agents":["codex"]}}`), &state); err != nil {
		t.Fatal(err)
	}
	env := watchEnvironment{"DOOMER_TOKEN": "override", "DOOMER_CONFIG_DIR": t.TempDir(), "DOOMER_PROFILE": "personal"}
	store := adversarylabs.ConfigStore{Path: filepath.Join(dir, "config.json")}
	if err := store.SetAuth(adversarylabs.AuthKey(api, "default"), adversarylabs.Auth{Token: "managed-secret"}); err != nil {
		t.Fatal(err)
	}
	c := NewRootCommand()
	if token, err := watchToken(c, api, state, env); err != nil || token != "managed-secret" {
		t.Fatalf("managed credential did not win: %v", err)
	}
	if _, err := watchToken(c, "https://other.example/api", state, env); err == nil {
		t.Fatal("managed credential could route to another service")
	}
	if err := os.Remove(filepath.Join(dir, "config.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := watchToken(c, api, state, env); err == nil || !strings.Contains(err.Error(), "managed Doomer credential missing") {
		t.Fatalf("managed watch fell back to an alternate identity: %v", err)
	}
	if _, err := agentHookConsent(state, api, "claude", ""); err == nil || !strings.Contains(err.Error(), "outside managed") {
		t.Fatalf("unselected agent passed managed policy: %v", err)
	}
}

func TestCodexQuickConsentIdentifiesApprovedWorktreeAndReviewInputs(t *testing.T) {
	isolate(t)
	repo := newWatchTestRepo(t)
	worktree := filepath.Join(t.TempDir(), "linked")
	reviewGit(t, repo, "worktree", "add", "--detach", worktree)
	home, dir := t.TempDir(), t.TempDir()
	api := "https://example.test/api"
	approved := time.Now().UTC()
	state := agentHookState{API: api, Grants: []agentUploadGrant{{API: api, Agents: []string{"codex"}, Repo: worktree, ApprovedAt: approved}}}
	if err := watching.Write(filepath.Join(home, "state.json"), state); err != nil {
		t.Fatal(err)
	}
	config := watchConfiguration{ManagerHome: home}
	config.Agent, config.API, config.RequireHypotheses = "codex", api, true
	config.Token = "doomer_anon_" + strings.Repeat("a", 43)
	env := watchEnvironment{"DOOMER_TOKEN": config.Token, "DOOMER_CONFIG_DIR": dir}
	command := NewRootCommand()
	command.SetContext(t.Context())
	got := currentWatchConsent(command, config, env, dir, "default")
	if got == nil || got.AllRepositories || !slices.Equal(got.Repositories, []string{worktree}) ||
		got.RepositoryIdentities[worktree] != filepath.Join(repo, ".git") || got.ApprovedAt == nil || !got.ApprovedAt.Equal(approved) ||
		got.CodexConfig != filepath.Join(os.Getenv("CODEX_HOME"), "config.toml") || got.Executable != mustExecutable() {
		t.Fatal("watch consent differs from the scoped reviewer proposal", got)
	}
	if !slices.Contains(got.ReviewInputs, "assessments") || !slices.Contains(got.ReviewInputs, "hypotheses") ||
		!slices.Equal(got.Includes, []string{"repository_snapshots", "task_context", "finding_responses"}) {
		t.Fatal("Quick review inputs must be explicit and separate from the existing upload grant", got)
	}
	env["DOOMER_CONFIG_DIR"] = t.TempDir()
	if currentWatchConsent(command, config, env, dir, "default") != nil {
		t.Fatal("credential directory changed while a scoped watch was running")
	}
}
