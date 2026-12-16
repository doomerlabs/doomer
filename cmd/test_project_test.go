package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScenarioChild(t *testing.T) {
	if os.Getenv("DOOMER_SCENARIO_CHILD") != "1" {
		t.Skip("subprocess helper")
	}
	url := os.Getenv("EXAMPLE_API")
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		t.Fatal("missing binding")
	}
	if err := os.WriteFile("origin", []byte(url), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range strings.Fields(os.Getenv("DOOMER_TEST_PATHS")) {
		resp, err := http.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if path == "/repo" && resp.StatusCode != 429 {
			t.Fatal(resp.StatusCode)
		}
	}
}

func TestProjectScenario(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, paths  string
		ok           bool
		hits, misses uint64
	}{
		{"hit", "/repo", true, 1, 0}, {"unused", "", false, 0, 0}, {"unexpected", "/repo /unknown", false, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("EXAMPLE_API", "https://example.invalid")
			t.Setenv("DOOMER_SCENARIO_CHILD", "1")
			t.Setenv("DOOMER_TEST_PATHS", tc.paths)
			root := ".doomer/doubles"
			dir := filepath.Join(root, "github", "recordings")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "repo.yaml"), []byte("version: doomer.test/v1\nrequest: {method: GET, path: /repo}\nresponses: [{status: 200}]\n"), 0600); err != nil {
				t.Fatal(err)
			}
			project := "services:\n  api: {double: github, env: EXAMPLE_API}\nscenarios:\n  limited:\n    services: [api]\n    faults:\n      api: {failureRate: 1, failureCode: 429, latency: 1ms}\n"
			if err := os.WriteFile(".doomer/test.yaml", []byte(project), 0600); err != nil {
				t.Fatal(err)
			}
			c := testRun(&root)
			c.SilenceUsage = true
			c.SetOut(io.Discard)
			c.SetArgs([]string{"--scenario", "limited", "--report", "result.json", "--", exe, "-test.run=^TestScenarioChild$"})
			err := c.Execute()
			if (err == nil) != tc.ok {
				t.Fatalf("run error %v", err)
			}
			data, err := os.ReadFile("result.json")
			if err != nil {
				t.Fatal(err)
			}
			var report testReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			if len(report.Services) != 1 || report.Passed != tc.ok || report.Services[0].Hits != tc.hits || report.Services[0].Misses != tc.misses {
				t.Fatal(report)
			}
			origin, err := os.ReadFile("origin")
			if err != nil {
				t.Fatal(err)
			}
			client := http.Client{Timeout: time.Second}
			if r, err := client.Get(string(origin)); err == nil {
				r.Body.Close()
				t.Fatal("listener still running")
			}
		})
	}
}

func TestInvalidProject(t *testing.T) {
	for _, source := range []string{
		"services: {api: {double: github, env: BAD-KEY}}",
		"services: {api: {double: github, env: KEY, unknown: true}}",
		"services: {api: {double: github, env: KEY}, other: {double: git, env: KEY}}",
		"services: {api: {double: github, env: KEY}}\n---\n{}",
	} {
		path := filepath.Join(t.TempDir(), "project.yaml")
		if err := os.WriteFile(path, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadScenario(path, ""); err == nil {
			t.Fatal(source)
		}
	}
}

func TestVerificationReceipt(t *testing.T) {
	t.Chdir(t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header()["Date"] = nil; w.WriteHeader(204) }))
	defer srv.Close()
	root := "doubles"
	if err := os.MkdirAll("doubles/api/recordings", 0700); err != nil {
		t.Fatal(err)
	}
	verify := func(file string) error {
		c := testVerify(&root, false)
		c.SilenceUsage = true
		c.SetArgs([]string{"api", "--upstream", srv.URL, "--report", file})
		return c.Execute()
	}
	for _, tc := range []struct{ code, status string }{{"204", "matched"}, {"200", "drift"}} {
		data := "version: doomer.test/v1\nupstream: " + srv.URL + "\nrequest: {method: GET, path: /repo}\nresponses: [{status: " + tc.code + "}]\n"
		if err := os.WriteFile("doubles/api/recordings/request.yaml", []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := verify(tc.status); (err == nil) != (tc.status == "matched") {
			t.Fatalf("unexpected verify result %v", err)
		}
		raw, err := os.ReadFile(tc.status)
		var result map[string]string
		if err != nil || json.Unmarshal(raw, &result) != nil || result["status"] != tc.status || len(result["sha256"]) != 64 || strings.Contains(string(raw), srv.URL) {
			t.Fatal(err, string(raw))
		}
	}
	srv.Close()
	if verify("failed") == nil {
		t.Fatal("expected transport failure")
	}
	if _, err := os.Stat("failed"); !os.IsNotExist(err) {
		t.Fatal("transport failure produced verification")
	}
}
