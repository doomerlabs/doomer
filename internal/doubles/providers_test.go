package doubles

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func startProvider(t *testing.T, recipe string) (*Service, string) {
	t.Helper()
	entries, err := Parse(Files{"recordings/test.yaml": "version: doomer.test/v1\n" + recipe})
	if err != nil {
		t.Fatal(err)
	}
	service := NewService("test", entries, Faults{FailureCode: 503}, 0, io.Discard)
	cleanup, err := Prepare(t.Context(), service)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	server := httptest.NewServer(service)
	t.Cleanup(server.Close)
	return service, server.URL
}

func TestInterruptedGitTransferAndCleanClone(t *testing.T) {
	s, origin := startProvider(t, "kind: git\nsizeMiB: 1\ncommits: 3")
	clone := func(path string) ([]byte, error) {
		return exec.CommandContext(t.Context(), "git", "clone", "--depth=2", origin, path).CombinedOutput()
	}
	s.mu.Lock()
	s.faults.CutAfter = 32768
	s.mu.Unlock()
	if _, err := clone(filepath.Join(t.TempDir(), "failed")); err == nil {
		t.Fatal("incomplete clone succeeded")
	}
	s.mu.Lock()
	s.faults.CutAfter = 0
	s.mu.Unlock()
	dir := filepath.Join(t.TempDir(), "ok")
	if out, err := clone(dir); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "rev-list", "--count", "HEAD").Output(); err != nil || strings.TrimSpace(string(out)) != "2" {
		t.Fatalf("%v %s", err, out)
	}
}

func TestGoogleCodeIsBoundToCallbackAndSingleUse(t *testing.T) {
	callback := "http://127.0.0.1:3100/auth/callback/google"
	_, origin := startProvider(t, "kind: google-login\nredirectURI: "+callback)
	auth := origin + "/o/oauth2/v2/auth?redirect_uri=" + url.QueryEscape(callback) + "&state=abc&response_type=code"
	res, err := client.PostForm(auth, url.Values{"email": {"person@example.test"}, "state": {"abc"}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	next, err := res.Location()
	if err != nil || !strings.HasPrefix(next.String(), callback+"?") || next.Query().Get("state") != "abc" {
		t.Fatalf("bad redirect %v %v", next, err)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {next.Query().Get("code")}, "redirect_uri": {callback}}
	res, err = client.PostForm(origin+"/token", form)
	if err != nil {
		t.Fatal(err)
	}
	var token map[string]string
	err = json.NewDecoder(res.Body).Decode(&token)
	res.Body.Close()
	if err != nil || token["access_token"] == "" {
		t.Fatal("missing token")
	}
	res, err = client.PostForm(origin+"/token", form)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 400 {
		t.Fatal("code reused")
	}
	req, _ := http.NewRequest("GET", origin+"/v1/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+token["access_token"])
	res, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var user map[string]any
	if json.NewDecoder(res.Body).Decode(&user) != nil || user["email"] != "person@example.test" || user["email_verified"] != true {
		t.Fatal(user)
	}
}
