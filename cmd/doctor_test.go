package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func doctorRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	return dir
}
func TestDoctorLocalReportSurvivesBrokenSettings(t *testing.T) {
	store := isolate(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(store.Path), "settings.yaml"), []byte("[broken:"), 0600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "report.json")
	out, err := execute(t, "", "--api-url", "invalid", "doctor", "--repo", doctorRepo(t), "--no-upload", "--output", output, "--tag", "case=123")
	if err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	info, err := os.Stat(output)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("permissions: %v %v", info, err)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	var report map[string]any
	if json.Unmarshal(data, &report) != nil || report["tags"].(map[string]any)["case"] != "123" {
		t.Fatal(string(data))
	}
	if _, err = execute(t, "", "doctor", "--repo", doctorRepo(t), "--no-upload", "--output", output); err == nil {
		t.Fatal("overwrote existing file")
	}
}
func TestDoctorUploadsAndRetainsLocalReportOnFailure(t *testing.T) {
	isolate(t)
	repo := doctorRepo(t)
	var received bool
	succeed := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = true
		if r.URL.Path != "/v1/doctor/reports" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer doomer_anon_") {
			t.Errorf("unexpected upload: %s", r.URL.Path)
		}
		var report map[string]any
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil || report["schema"] != float64(1) {
			t.Errorf("report: %v", err)
		}
		if succeed {
			_, _ = w.Write([]byte(`{"id":"support-report-123"}`))
			return
		}
		http.Error(w, `{"error":"test failure"}`, http.StatusBadRequest)
	}))
	defer server.Close()
	output := filepath.Join(t.TempDir(), "report.json")
	out, err := execute(t, "", "--api-url", server.URL, "doctor", "--upload", "--repo", repo, "--output", output)
	if err == nil || !received || !strings.Contains(out, "Report saved") {
		t.Fatalf("%s: %v (received %v)", out, err, received)
	}
	if _, err = os.Stat(output); err != nil {
		t.Fatal(err)
	}
	succeed = true
	out, err = execute(t, "", "--api-url", server.URL, "doctor", "--upload", "--repo", repo, "--output", filepath.Join(t.TempDir(), "success.json"))
	if err != nil || !strings.Contains(out, "Uploaded private support report support-report-123") {
		t.Fatalf("%s: %v", out, err)
	}
}

func TestDoctorBypassesMissingCheckoutRuntime(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	original := launcherExecutable
	launcherExecutable = func() (string, error) { return filepath.Join(home, ".local/bin/doomer"), nil }
	t.Cleanup(func() { launcherExecutable = original })
	repo := doctorRepo(t)
	putPin(t, repo, "2026.11.3.7")
	var out bytes.Buffer
	handled, err := DispatchCLI(context.Background(), []string{"doctor", "--repo", repo, "--no-upload"}, nil, &out, &out)
	if handled || err != nil {
		t.Fatalf("doctor dispatched to broken runtime: %v %v", handled, err)
	}
}

func TestDoctorShowsActiveClaudeProfileHooks(t *testing.T) {
	isolate(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	profile := filepath.Join(home, "claude-profile")
	t.Setenv("CLAUDE_CONFIG_DIR", profile)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CODEX_THREAD_ID", "fixture-codex-thread")
	t.Setenv("CLAUDECODE", "")
	if err := os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"), []byte("[auto_review]\npolicy = 'fixture full policy'\nextra_policy = 'fixture supplement'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "report.json")
	out, err := execute(t, "", "doctor", "--repo", doctorRepo(t), "--no-upload", "--output", output)
	if err != nil {
		t.Fatal(out, err)
	}
	if !strings.Contains(out, "claude hooks: missing; activation: unverified") || !strings.Contains(out, "doomer hooks install --agent claude") || !strings.Contains(out, "$HOME/claude-profile/settings.json") ||
		strings.Contains(out, "Check the Doomer hook and its trust in the affected agent profile") || strings.Contains(out, "Verify the hook and watcher in the affected session") ||
		strings.Count(out, "Run the Doomer installer for Codex with this CODEX_HOME.") != 1 {
		t.Fatal(out)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Codex struct {
			HookInstalled  bool     `json:"hook_installed"`
			ConfigReadable bool     `json:"config_readable"`
			LegacyKeys     []string `json:"legacy_policy_keys"`
		} `json:"codex"`
	}
	if err := json.Unmarshal(data, &report); err != nil || report.Codex.HookInstalled || !report.Codex.ConfigReadable || len(report.Codex.LegacyKeys) != 1 || report.Codex.LegacyKeys[0] != codexPolicyLegacy {
		t.Fatalf("unexpected Codex diagnostics: %+v, %v", report.Codex, err)
	}
}

func TestDoctorCodexReportKeepsGuidanceOutsideCodex(t *testing.T) {
	for _, tc := range []struct{ name, claude, codex string }{
		{name: "standalone terminal"},
		{name: "Claude inside Codex environment", claude: "1", codex: "inherited-thread"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("CODEX_HOME", t.TempDir())
			t.Setenv("CLAUDECODE", tc.claude)
			t.Setenv("CODEX_THREAD_ID", tc.codex)
			out, err := execute(t, "", "doctor", "--repo", doctorRepo(t), "--no-upload", "--output", filepath.Join(t.TempDir(), "report.json"))
			if err != nil || !strings.Contains(out, "Check the Doomer hook and its trust in the affected agent profile") {
				t.Fatalf("hook guidance: %v\n%s", err, out)
			}
		})
	}
}

func TestDoctorCodexReportKeepsCheckoutGuidance(t *testing.T) {
	isolate(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CODEX_THREAD_ID", "fixture-codex-thread")
	t.Setenv("CLAUDECODE", "")
	out, err := execute(t, "", "doctor", "--repo", t.TempDir(), "--no-upload", "--output", filepath.Join(t.TempDir(), "report.json"))
	if err != nil || !strings.Contains(out, "Run Doctor from the affected checkout to inspect its review activity.") {
		t.Fatalf("checkout guidance: %v\n%s", err, out)
	}
}

func TestDoctorIsLocalByDefaultAndCanSendExactPreview(t *testing.T) {
	isolate(t)
	var payload []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		payload, err = io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(`{"id":"preview-id"}`))
	}))
	defer server.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "report.json")
	out, err := execute(t, "", "--api-url", server.URL, "doctor", "--repo", dir, "--output", path, "--description", "Review missing", "--email", "me@example.com")
	if err != nil || payload != nil || !strings.Contains(out, "Could not identify a Git checkout") {
		t.Fatalf("%s: %v", out, err)
	}
	preview, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out, err = execute(t, "", "--api-url", server.URL, "doctor", "--upload", "--report", path)
	if err != nil || !bytes.Equal(preview, payload) || !strings.Contains(out, "preview-id") {
		t.Fatalf("%s: %v; payload changed: %v", out, err, !bytes.Equal(preview, payload))
	}
}
