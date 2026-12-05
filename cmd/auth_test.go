package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/doomerlabs/doomer/pkg/adversarylabs"
)

func TestMain(m *testing.M) {
	// Commands under test must never launch the developer's actual browser.
	// Tests that exercise browser approval replace this stub with their own fake.
	openSetupBrowser = func(context.Context, string) error {
		return errors.New("browser unavailable in isolated tests")
	}
	dir, err := os.MkdirTemp("", "doomer-test-browser-")
	if err != nil {
		panic(err)
	}
	for _, name := range []string{"open", "xdg-open"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			panic(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nprintf 'codex-cli 0.167.1\\n'\n"), 0700); err != nil {
		panic(err)
	}
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func execute(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	root := NewRootCommand()
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetIn(strings.NewReader(input))
	root.SetArgs(args)
	err := root.Execute()
	return output.String(), err
}
func isolate(t *testing.T) adversarylabs.ConfigStore {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("DOOMER_CONFIG_DIR", dir)
	// Permission checks must never discover the developer's real installer grants.
	t.Setenv("DOOMER_HOME", filepath.Join(dir, "installer"))
	// Codex prefers CODEX_HOME over HOME, including when tests replace HOME.
	// Never let integration tests write hooks into the invoking agent's profile.
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	for _, key := range []string{"DOOMER_PROFILE", "DOOMER_API_URL", "DOOMER_REGISTRY_HOST", "ADVERSARY_API_URL", "ADVERSARY_REGISTRY_HOST", "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"} {
		t.Setenv(key, "")
	}
	return adversarylabs.ConfigStore{Path: filepath.Join(dir, "config.json")}
}
func TestProfilesAndCredentialIsolation(t *testing.T) {
	store := isolate(t)
	for _, args := range [][]string{
		{"profile", "add", "work", "--endpoint", "https://work.example/api"},
		{"profile", "use", "work"},
	} {
		if _, err := execute(t, "", args...); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := execute(t, "work-token\n", "login", "--token-stdin"); err != nil || strings.Contains(out, "work-token") {
		t.Fatalf("login: %q %v", out, err)
	}
	if _, err := execute(t, "personal-token\n", "--profile", "default", "login", "--token-stdin"); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, "", "logout", "--local-only"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ExactAuthE(adversarylabs.AuthKey("https://work.example/api", "work")); err != nil || ok {
		t.Fatalf("work logout: %v %v", ok, err)
	}
	if auth, ok, err := store.ExactAuthE(adversarylabs.AuthKey(adversarylabs.DefaultAPIURL, "default")); err != nil || !ok || auth.Token != "personal-token" {
		t.Fatalf("default profile damaged: %v %v", ok, err)
	}
	info, err := os.Stat(store.Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("credential permissions: %v", info.Mode())
	}
	if out, err := execute(t, "", "profile", "ls"); err != nil || strings.Contains(out, "personal-token") || !strings.Contains(out, "* work") {
		t.Fatalf("list: %q %v", out, err)
	}
}
func TestPasswordLoginAndRevocationFailurePreservesCredentials(t *testing.T) {
	store := isolate(t)
	fail := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/login":
			var input adversarylabs.PasswordLoginOptions
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			if input.EmailAddress != "user@example.com" || input.Password != "secret" || input.Team != "" {
				t.Errorf("wrong password payload: email=%q team=%q", input.EmailAddress, input.Team)
			}
			_, _ = w.Write([]byte(`{"token":"test-token","client_id":"client"}`))
		case "/v1/auth/revoke":
			if r.Header.Get("Authorization") != "Bearer test-token" {
				t.Error("missing scoped token")
			}
			if fail {
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"message":"test-token secret"}`))
				return
			}
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	args := []string{"--api-url", server.URL, "--profile", "work"}
	if out, err := execute(t, "secret\n", append(args, "login", "--email-address", "user@example.com", "--password-stdin")...); err != nil || strings.Contains(out, "test-token") {
		t.Fatalf("password login: %q %v", out, err)
	}
	if _, err := execute(t, "", append(args, "logout")...); err == nil || strings.Contains(err.Error(), "test-token") {
		t.Fatalf("revocation failure: %v", err)
	}
	key := adversarylabs.AuthKey(server.URL, "work")
	if _, ok, err := store.ExactAuthE(key); err != nil || !ok {
		t.Fatalf("credentials not preserved: %v %v", ok, err)
	}
	fail = false
	if _, err := execute(t, "", append(args, "logout")...); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ExactAuthE(key); err != nil || ok {
		t.Fatalf("credentials not removed: %v %v", ok, err)
	}
}
func TestEnvironmentAndFlagPrecedence(t *testing.T) {
	store := isolate(t)
	t.Setenv("DOOMER_PROFILE", "environment")
	t.Setenv("DOOMER_API_URL", "https://env.example/api")
	if _, err := execute(t, "env-token", "login", "--token-stdin"); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, "flag-token", "--profile", "flag", "--api-url", "https://flag.example/api", "login", "--token-stdin"); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct{ url, profile, token string }{{"https://env.example/api", "environment", "env-token"}, {"https://flag.example/api", "flag", "flag-token"}} {
		auth, ok, err := store.ExactAuthE(adversarylabs.AuthKey(entry.url, entry.profile))
		if err != nil || !ok || auth.Token != entry.token {
			t.Fatalf("wrong credential scope: %s %v", entry.profile, err)
		}
	}
}
func TestRejectsUnsafeEndpointsAndInvalidModes(t *testing.T) {
	isolate(t)
	for _, args := range [][]string{
		{"--api-url", "http://remote.example/api", "login", "--token-stdin"},
		{"--profile", "../outside", "login", "--token-stdin"},
		{"login", "--device", "--password-stdin", "--email-address", "user@example.com"},
		{"login", "--token-stdin", "--ci"},
		{"login", "--token-stdin"},
		{"run"},
	} {
		if _, err := execute(t, "", args...); err == nil {
			t.Fatalf("accepted invalid command: %v", args)
		}
	}
}

func TestExpiredCredentialsCanBeRemoved(t *testing.T) {
	store := isolate(t)
	key := adversarylabs.AuthKey(adversarylabs.DefaultAPIURL, "default")
	if err := store.SetAuth(key, adversarylabs.Auth{Token: "expired", ExpiresAt: "2020-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, "", "logout", "--local-only"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.StoredAuthE(key); err != nil || ok {
		t.Fatalf("expired token remains: %v %v", ok, err)
	}
}
func TestDeviceLogin(t *testing.T) {
	store := isolate(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/device/code":
			_, _ = w.Write([]byte(`{"device_code":"device","user_code":"ABCD","verification_uri":"https://doomer.ai/device","expires_in":60,"interval":1}`))
		case "/v1/auth/device/token":
			_, _ = w.Write([]byte(`{"token":"device-token"}`))
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	out, err := execute(t, "", "--api-url", server.URL, "login", "--device")
	if err != nil || !strings.Contains(out, "ABCD") || strings.Contains(out, "device-token") {
		t.Fatalf("device: %q %v", out, err)
	}
	if auth, ok, err := store.ExactAuthE(adversarylabs.AuthKey(server.URL, "default")); err != nil || !ok || auth.Token != "device-token" {
		t.Fatal("device token not saved")
	}
}

func TestLoginIgnoresLegacyEnvironmentAndStoresDoomerRegistry(t *testing.T) {
	store := isolate(t)
	t.Setenv("ADVERSARY_API_URL", "http://localhost:3000/api")
	t.Setenv("ADVERSARY_REGISTRY_HOST", "localhost:9999")
	t.Setenv("ADVERSARY_MODEL", "unused-model")
	t.Setenv("ADVERSARY_MODEL_PROVIDER", "unused-provider")
	t.Setenv("DOOMER_REGISTRY_HOST", " localhost:8787 ")
	if _, err := execute(t, "test-token", "login", "--token-stdin"); err != nil {
		t.Fatal(err)
	}
	auth, ok, err := store.ExactAuthE(adversarylabs.AuthKey(adversarylabs.DefaultAPIURL, "default"))
	if err != nil || !ok || auth.RegistryHost != "localhost:8787" {
		t.Fatalf("wrong endpoint or registry: found=%v registry=%q error=%v", ok, auth.RegistryHost, err)
	}
}

func TestAccountProfilesKeepPersonalLoginsSeparate(t *testing.T) {
	store := isolate(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if _, exists := payload["team"]; exists {
			t.Error("login should not select a project")
		}
		if r.URL.Path != "/v1/auth/login" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "token-" + payload["email_address"].(string), "client_id": "account"})
	}))
	defer server.Close()
	for _, name := range []string{"work", "personal"} {
		if _, err := execute(t, "", "profile", "add", name, "--endpoint", server.URL); err != nil {
			t.Fatal(err)
		}
		if _, err := execute(t, "secret", "--profile", name, "login", "--email-address", name+"@example.com", "--password-stdin"); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"work", "personal"} {
		auth, ok, err := store.ExactAuthE(adversarylabs.AuthKey(server.URL, name))
		if err != nil || !ok || auth.Token != "token-"+name+"@example.com" {
			t.Fatalf("wrong account for profile %s: %v", name, err)
		}
	}
	if _, err := execute(t, "", "--profile", "work", "logout", "--local-only"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ExactAuthE(adversarylabs.AuthKey(server.URL, "work")); err != nil || ok {
		t.Fatalf("work login not removed: %v", err)
	}
	if auth, ok, err := store.ExactAuthE(adversarylabs.AuthKey(server.URL, "personal")); err != nil || !ok || auth.Token != "token-personal@example.com" {
		t.Fatalf("other account was affected: %v", err)
	}
	if _, ok, err := store.ExactAuthE(adversarylabs.AuthKey(server.URL, "default")); err != nil || ok {
		t.Fatalf("account leaked into default profile: %v", err)
	}
}

func TestDeviceReviewApprovalRequiresExplicitBrowserScope(t *testing.T) {
	for _, tc := range []struct {
		name, scope, expectedError string
		declined                   bool
		existingAccount            string
		existingScope              string
		pendingOnce                bool
		replace                    bool
	}{
		{name: "approved", scope: "reviews:upload"},
		{name: "pending response is not denial", scope: "reviews:upload", pendingOnce: true},
		{name: "existing login", scope: "reviews:upload", existingAccount: "reviewer", existingScope: "registry:push"},
		{name: "read-only login", scope: "reviews:upload", existingAccount: "reviewer", existingScope: "registry:pull", expectedError: "existing CLI login cannot upload reviews"},
		{name: "explicit replacement", scope: "reviews:upload", existingAccount: "reviewer", existingScope: "registry:pull", replace: true},
		{name: "other account", scope: "reviews:upload", existingAccount: "other", expectedError: "browser account differs"},
		{name: "login only", scope: "registry:pull", expectedError: "did not confirm review upload approval"},
		{name: "declined", declined: true, expectedError: "browser authorization declined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := isolate(t)
			var polls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/auth/device/code":
					var opts adversarylabs.LoginOptions
					if err := json.NewDecoder(r.Body).Decode(&opts); err != nil || !opts.ReviewUploads {
						t.Errorf("missing dedicated review approval request: %v", err)
					}
					_ = json.NewEncoder(w).Encode(adversarylabs.DeviceLogin{
						DeviceCode: "device", UserCode: "ABCD-EFGH",
						VerificationURIComplete: "http://" + r.Host + "/cli/authorize?code=ABCD-EFGH",
						ExpiresIn:               60, Interval: 1,
					})
				case "/v1/auth/device/token":
					if polls.Add(1) == 1 && tc.pendingOnce {
						http.Error(w, `{"error":"authorization_pending"}`, http.StatusForbidden)
						return
					}
					if tc.declined {
						http.Error(w, `{"error":"access_denied"}`, http.StatusForbidden)
						return
					}
					_ = json.NewEncoder(w).Encode(adversarylabs.TokenResponse{Token: "fixture-token", Scope: tc.scope})
				case "/v1/auth/whoami":
					account := "reviewer"
					scope := tc.scope
					if r.Header.Get("Authorization") == "Bearer registry-token" {
						account = tc.existingAccount
						scope = tc.existingScope
					}
					_ = json.NewEncoder(w).Encode(adversarylabs.WhoamiResponse{ID: account, Scopes: strings.Fields(scope)})
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			key := adversarylabs.AuthKey(server.URL, "default")
			if tc.existingAccount != "" {
				if err := store.SetAuth(key, adversarylabs.Auth{Token: "registry-token"}); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"--api-url", server.URL, "login", "--device", "--review-uploads"}
			if tc.replace {
				args = append(args, "--replace")
			}
			out, err := execute(t, "", args...)
			if !strings.Contains(out, "/cli/authorize?code=ABCD-EFGH") || strings.Contains(out, "fixture-token") {
				t.Fatalf("incorrect browser handoff output: %s", out)
			}
			if tc.expectedError == "" && err != nil || tc.expectedError != "" && (err == nil || !strings.Contains(err.Error(), tc.expectedError)) {
				t.Fatalf("unexpected approval result: %v", err)
			}
			auth, saved, loadErr := store.ExactAuthE(key)
			if tc.existingAccount != "" && !tc.replace && auth.Token != "registry-token" {
				t.Fatal("existing registry login was replaced")
			}
			if tc.replace && auth.Token != "fixture-token" {
				t.Fatal("explicit replacement did not store the approved token")
			}
			if loadErr != nil || saved != (tc.expectedError == "" || tc.existingAccount != "") {
				t.Fatalf("credential saved=%v: %v", saved, loadErr)
			}
		})
	}
}

func TestReviewApprovalBrowserOrigin(t *testing.T) {
	const dev = "https://dev.example.test"
	for _, tc := range []struct {
		name, api, page, override string
		allowed                   bool
	}{
		{"same origin", "https://doomer.ai/api", "https://doomer.ai/cli/authorize?code=ABCD-EFGH", "", true},
		{"loopback with explicit dev origin", "http://localhost:3000/api", dev + "/cli/authorize?code=ABCD-EFGH", dev, true},
		{"no override", "http://localhost:3000/api", dev + "/cli/authorize?code=ABCD-EFGH", "", false},
		{"production cannot use dev override", "https://doomer.ai/api", dev + "/cli/authorize?code=ABCD-EFGH", dev, false},
		{"different browser origin", "http://localhost:3000/api", "https://other.test/cli/authorize?code=ABCD-EFGH", dev, false},
		{"different code", "http://localhost:3000/api", dev + "/cli/authorize?code=DIFF-CODE", dev, false},
		{"wrong path", "http://localhost:3000/api", dev + "/other?code=ABCD-EFGH", dev, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateReviewApprovalURL(tc.api, tc.page, "ABCD-EFGH", tc.override); (err == nil) != tc.allowed {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestLoginUsesPublicDeviceURLWithoutEnvironmentDetection(t *testing.T) {
	for _, variable := range []string{"no-ssh-markers", "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"} {
		t.Run(variable, func(t *testing.T) {
			store := isolate(t)
			if variable != "no-ssh-markers" {
				t.Setenv(variable, "ssh-session")
			}
			var starts, polls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/auth/device/code":
					starts++
					_, _ = w.Write([]byte(`{"device_code":"test-device","user_code":"ABCD-EFGH","verification_uri_complete":"https://dev.example.test/cli/authorize?code=ABCD-EFGH","expires_in":60,"interval":1}`))
				case "/v1/auth/device/token":
					polls++
					_, _ = w.Write([]byte(`{"token":"test-ssh-token"}`))
				default:
					t.Errorf("unexpected route: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			out, err := execute(t, "", "--api-url", server.URL, "login")
			if err != nil {
				t.Fatal(err)
			}
			if starts != 1 || polls != 1 || !strings.Contains(out, "https://dev.example.test/cli/authorize?code=ABCD-EFGH") || strings.Contains(out, "Opening browser") || strings.Contains(out, "test-ssh-token") {
				t.Fatalf("wrong default login flow: starts=%d polls=%d output=%q", starts, polls, out)
			}
			auth, ok, err := store.ExactAuthE(adversarylabs.AuthKey(server.URL, "default"))
			if err != nil || !ok || auth.Token != "test-ssh-token" {
				t.Fatal("device credential not saved for selected API/profile")
			}
		})
	}
}

func TestAutomaticDeviceLoginPreservesExplicitModes(t *testing.T) {
	isolate(t)
	if !useDeviceLogin(loginOptions{}, false) {
		t.Fatal("default login must work without SSH environment markers")
	}
	t.Setenv("SSH_CONNECTION", "ssh-session")
	for _, tc := range []struct {
		name           string
		opts           loginOptions
		explicit, want bool
	}{
		{"automatic", loginOptions{}, false, true},
		{"browser override", loginOptions{}, true, false},
		{"explicit device", loginOptions{device: true}, true, true},
		{"token", loginOptions{tokenStdin: true}, false, false},
		{"password", loginOptions{emailAddress: "user@example.test"}, false, false},
		{"password stdin", loginOptions{passwordStdin: true}, false, false},
		{"ci", loginOptions{ci: true}, false, false},
	} {
		if got := useDeviceLogin(tc.opts, tc.explicit); got != tc.want {
			t.Errorf("%s: got %t want %t", tc.name, got, tc.want)
		}
	}
}
