package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	quick "github.com/doomerlabs/doomer/internal/scan"
	watching "github.com/doomerlabs/doomer/internal/watch"
	"github.com/doomerlabs/doomer/pkg/adversarylabs"
	"github.com/spf13/cobra"
)

func scanRepository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	reviewGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "signer.go"), []byte("package signer\nfunc sign() { rsa.SignPSS() }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reviewGit(t, dir, "add", ".")
	reviewGit(t, dir, "commit", "-m", "base")
	return dir
}

func scanJSON(t *testing.T, output string) scanReport {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(output), "\n")
	var result outputEnvelope[scanReport]
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &result); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	return result.Data
}

func TestScanSkippedPathsOutput(t *testing.T) {
	report := scanReport{Skipped: map[string]string{"asset.png": "binary"}}
	for _, tc := range []struct {
		name        string
		opts        scanOptions
		wantSkipped bool
	}{
		{name: "default text"},
		{name: "verbose text", opts: scanOptions{verbose: true}, wantSkipped: true},
		{name: "json", opts: scanOptions{format: "json"}, wantSkipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			command := &cobra.Command{}
			command.SetOut(&out)
			if err := finishScan(command, tc.opts, report, nil); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String(), "asset.png") != tc.wantSkipped {
				t.Fatalf("unexpected output: %s", out.String())
			}
		})
	}
}

func TestScanQuickScreensOnlyOnSaaSWithSelectedScope(t *testing.T) {
	store := isolate(t)
	dir := scanRepository(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/repositories" {
			fmt.Fprint(w, `{"repository_id":"repo","snapshot_id":"snapshot","complete":true}`)
			return
		}
		if r.URL.Path != "/v1/reviews/workspace/scan" {
			t.Errorf("screen-only called %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"version":1,"categories":["pqc"],"snapshot_screening":true}`)
			return
		}
		var input struct {
			Scope, Diff string
			Categories  []string
			adversarylabs.WorkspaceScanSource
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		if len(input.Categories) != 1 || input.Categories[0] != "pqc" {
			t.Errorf("missing SaaS category filter: %+v", input.Categories)
		}
		path, line := "signer.go", 2
		if input.Scope == "diff" {
			path, line = "keys.py", 1
			if strings.Contains(input.Diff, "signer.go") {
				t.Error("sent excluded or unchanged file in dirty diff")
			}
		}
		if input.Scope == "tree" && (input.Diff != "" || input.RepositoryID != "repo" || input.SnapshotID != "snapshot" || input.BaseSnapshotID != "snapshot") {
			t.Errorf("tree screening did not use uploaded snapshots: %+v", input)
		}
		if input.Scope == "diff" && (!strings.Contains(input.Diff, path) || input.SnapshotID != "") {
			t.Error("missing selected diff or unexpected snapshot upload")
		}
		json.NewEncoder(w).Encode(adversarylabs.ScanScreening{Complete: true, Files: 1, Candidates: []adversarylabs.ScanCandidate{
			{Path: path, Line: line, Anchor: line, Side: "head", RuleID: "pqc-live", Category: "pqc"},
		}})
	}))
	defer server.Close()
	if err := store.SetAuth(adversarylabs.AuthKey(server.URL, "local"), adversarylabs.Auth{Token: "doomer-test-key"}); err != nil {
		t.Fatal(err)
	}
	run := func(extras ...string) scanReport {
		t.Helper()
		args := []string{"--api-url", server.URL, "--profile", "local", "scan", "quick", dir, "--category", "pqc", "--screen-only", "--format", "json"}
		out, err := execute(t, "", append(args, extras...)...)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return scanJSON(t, out)
	}
	tree := run()
	if tree.Scope != "tree" || tree.Status != "screened" || len(tree.Screening.Candidates) != 1 ||
		tree.Screening.Candidates[0].Line != 2 || tree.Screening.Candidates[0].Path != "signer.go" {
		t.Fatalf("unexpected clean scan: %+v", tree)
	}
	if err := os.WriteFile(filepath.Join(dir, "keys.py"), []byte("key = ec.generate_private_key()\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dirty := run("--include", "**/*.py")
	if dirty.Scope != "diff" || dirty.Head != "WORKTREE" || len(dirty.Screening.Candidates) != 1 ||
		dirty.Screening.Candidates[0].Path != "keys.py" {
		t.Fatalf("unexpected dirty scan: %+v", dirty)
	}
	pinned := run("--scope", "tree", "--head", "HEAD")
	if pinned.Head == "WORKTREE" || len(pinned.Screening.Candidates) != 1 || pinned.Screening.Candidates[0].Path != "signer.go" {
		t.Fatalf("explicit ref used dirty worktree: %+v", pinned)
	}
}

func TestScanPQCTextGroupsMatches(t *testing.T) {
	report := scanReport{Scope: "diff", Screening: &adversarylabs.ScanScreening{
		Files: 5, Complete: true, Assessment: &adversarylabs.ScanAssessment{
			Method: "subq", Decisions: []adversarylabs.ScanDecision{
				{Path: "import.go", Line: 4, Signal: "crypto/rsa", Outcome: "uncertain"},
				{Path: "first.ts", Line: 7, Signal: "RS256", Outcome: "classical_only"},
				{Path: "second.ts", Line: 9, Signal: "RS256", Outcome: "classical_only"},
				{Path: "tls.go", Line: 3, Side: "base", Signal: "CurvePreferences", Outcome: "classical_only", Severity: "warning"},
				{Path: "regex.ts", Line: 2, Signal: "RSA", Outcome: "false_positive"},
				{Path: "hybrid.go", Line: 8, Signal: "X25519MLKEM768", Outcome: "hybrid_or_pqc"},
			},
		},
	}}
	var out bytes.Buffer
	writePQCDecisions(&out, report)
	want := `PQC quick scan · changed lines · 5 files screened
3 classical-only · 1 to check
Other matches · hybrid/PQC 1 · false positives 1

Classical-only crypto
  RS256  first.ts:7
  RS256  second.ts:9
  CurvePreferences  tls.go:3 (before change) [warning]

Needs more context
  crypto/rsa  import.go:4
`
	if out.String() != want {
		t.Fatalf("unexpected PQC output:\n%s", out.String())
	}
}

func TestPQCTextSummarizesGroupedLocations(t *testing.T) {
	var report scanReport
	for i := 1; i <= 7; i++ {
		report.Explanations = append(report.Explanations, quick.PQCExplanation{
			Lead:  quick.PQCLead{ID: i, Path: "auth.go", Line: i, Side: "head", Outcome: "classical_only"},
			Group: "jwt", Evidence: "Signs an access token.", Risk: "A signature could be forged.",
		})
	}
	report.Explanations = append(report.Explanations, quick.PQCExplanation{
		Lead:  quick.PQCLead{ID: 8, Path: "keys.go", Line: 12, Side: "base", Severity: "warning"},
		Group: "private_keys", Evidence: "Loads an RSA private key.", Risk: "Depends on the key's consumer.",
	})
	report.Groups = quick.GroupPQCExplanations(report.Explanations)
	var out bytes.Buffer
	writePQCExplanationGroups(&out, report)
	for _, want := range []string{"JWT signing and verification · 7 locations", "Private-key handling · 1 location", "keys.go:12 (before change) [warning]"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("grouped output missing %q:\n%s", want, out.String())
		}
	}
	for line := 1; line <= 7; line++ {
		if location := fmt.Sprintf("auth.go:%d", line); strings.Count(out.String(), location) != 1 {
			t.Fatalf("expected one listing for %s:\n%s", location, out.String())
		}
	}
	if strings.Contains(out.String(), "--verbose") {
		t.Fatalf("grouped output should list all locations directly:\n%s", out.String())
	}
}

func TestScanNextSelectsOneGroupAndReturnsCursor(t *testing.T) {
	explanations := []quick.PQCExplanation{
		{Lead: quick.PQCLead{ID: 1, Path: "auth.go", Line: 2, Side: "head"}, Group: "jwt", Evidence: "Signs an access token."},
		{Lead: quick.PQCLead{ID: 2, Path: "keys.go", Line: 4, Side: "head"}, Group: "private_keys", Evidence: "Loads an RSA private key."},
	}
	data, err := json.Marshal(savedPQCReport{Explanations: explanations, Groups: quick.GroupPQCExplanations(explanations)})
	if err != nil {
		t.Fatal(err)
	}
	saved := adversarylabs.SavedWorkspaceScan{Version: 1, SnapshotID: "snapshot", Report: data}
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	first, err := scanGroupAfter("saved-id", "", saved, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeScanGroupPage(cmd, "json", first); err != nil {
		t.Fatalf("expected just the first group and its cursor: %v %s", err, out.String())
	}
	var envelope struct{ Data scanGroupPage }
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil || envelope.Data.NextAfter != "jwt" || envelope.Data.Group == nil || envelope.Data.Group.ID != "jwt" || len(envelope.Data.Explanations) != 1 {
		t.Fatalf("expected one JWT group with its cursor: %v %s", err, out.String())
	}
	out.Reset()
	last, err := scanGroupAfter("saved-id", "jwt", saved, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeScanGroupPage(cmd, "prompt", last); err != nil || !strings.Contains(out.String(), "Review the Doomer post-quantum") || !strings.Contains(out.String(), "keys.go") || strings.Contains(out.String(), "auth.go") || strings.Contains(out.String(), "next_after") {
		t.Fatalf("expected just the last group: %v %s", err, out.String())
	}
	if _, err := scanGroupAfter("saved-id", "missing", saved, nil); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("unknown cursor should fail: %v", err)
	}
}

func TestScanNextSkipsSeenFindingsAfterRescan(t *testing.T) {
	isolate(t)
	checkout := t.TempDir()
	const api, profile = "https://scan.example/api", "default"
	makeSaved := func(explanations []quick.PQCExplanation) adversarylabs.SavedWorkspaceScan {
		body, err := json.Marshal(savedPQCReport{Explanations: explanations, Groups: quick.GroupPQCExplanations(explanations)})
		if err != nil {
			t.Fatal(err)
		}
		return adversarylabs.SavedWorkspaceScan{Version: 1, Report: body}
	}
	lead := func(id, line int, group, path string) quick.PQCExplanation {
		return quick.PQCExplanation{Group: group, Lead: quick.PQCLead{ID: id, Line: line, Path: path, Side: "head", Rule: "classical", Signal: "RS256"}}
	}
	old := makeSaved([]quick.PQCExplanation{lead(1, 5, "jwt", "fixed.go"), lead(2, 3, "jwt", "tokens.go"), lead(3, 9, "private_keys", "keys.go")})
	if err := withScanProgress(api, profile, checkout, func(file string) error {
		return watching.Write(file, scanProgress{ScanID: "old", After: "jwt"})
	}); err != nil {
		t.Fatal(err)
	}
	rescan := scanReport{SavedScanID: "updated", Explanations: []quick.PQCExplanation{lead(1, 8, "jwt", "tokens.go"), lead(2, 9, "private_keys", "keys.go")}}
	loadOld := func(id string) (adversarylabs.SavedWorkspaceScan, error) {
		if id != "old" {
			t.Fatalf("unexpected prior scan %q", id)
		}
		return old, nil
	}
	if err := rememberScanProgress(api, profile, checkout, rescan, loadOld); err != nil {
		t.Fatal(err)
	}
	var progress scanProgress
	if err := withScanProgress(api, profile, checkout, func(file string) error { return watching.Read(file, &progress) }); err != nil {
		t.Fatal(err)
	}
	page, err := scanGroupAfter(progress.ScanID, "", makeSaved(rescan.Explanations), progress.Seen)
	if err != nil || page.Group == nil || page.Group.ID != "private_keys" || progress.After != "" {
		t.Fatalf("rescan repeated the seen JWT group: %+v, %v", page, err)
	}
	progress.markSeen(page.seenCounts)
	page, err = scanGroupAfter(progress.ScanID, "", makeSaved(rescan.Explanations), progress.Seen)
	if err != nil || page.Group != nil {
		t.Fatalf("seen findings should exhaust the saved scan: %+v, %v", page, err)
	}
	// A second hit with the same rule and algorithm in the same file is still new.
	rescan.Explanations = append(rescan.Explanations, lead(3, 22, "jwt", "tokens.go"))
	page, err = scanGroupAfter("new-location", "", makeSaved(rescan.Explanations), progress.Seen)
	if err != nil || page.Group == nil || page.Group.ID != "jwt" || len(page.Explanations) != 1 || page.Explanations[0].Lead.Line != 22 {
		t.Fatalf("expected only the new JWT location: %+v, %v", page, err)
	}
}

func TestScanQuickPQCAssessmentUsesSaaSWithoutProvider(t *testing.T) {
	store := isolate(t)
	dir := scanRepository(t)
	var omitAssessment atomic.Bool
	var forcedScreens, cacheReads, cacheWrites atomic.Int32
	var entries atomic.Pointer[map[string]adversarylabs.ScanExplanation]
	savedID := strings.Repeat("a", 64)
	var savedReport atomic.Pointer[json.RawMessage]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/repositories":
			fmt.Fprint(w, `{"repository_id":"repo","snapshot_id":"snapshot","complete":true}`)
		case "/v1/reviews/workspace/scan/explanations":
			var request struct {
				adversarylabs.WorkspaceScanSource
				Fingerprint string
				Entries     map[string]adversarylabs.ScanExplanation
				Report      json.RawMessage
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.SnapshotID != "snapshot" || len(request.Fingerprint) != 64 {
				t.Errorf("unexpected explanation cache request: %+v (%v)", request, err)
			}
			if request.Entries != nil {
				cacheWrites.Add(1)
				entries.Store(&request.Entries)
				var report savedPQCReport
				if err := json.Unmarshal(request.Report, &report); err != nil || len(report.Groups) != 1 || len(report.Explanations) != 1 {
					t.Errorf("invalid saved scan payload: %v", err)
				}
				savedReport.Store(&request.Report)
				json.NewEncoder(w).Encode(adversarylabs.ScanExplanationCache{Saved: true, ScanID: savedID})
				return
			}
			cacheReads.Add(1)
			if current := entries.Load(); current != nil {
				json.NewEncoder(w).Encode(adversarylabs.ScanExplanationCache{Entries: *current, Exact: true, ScanID: savedID})
				return
			}
			fmt.Fprint(w, `{"entries":{}}`)
		case "/v1/reviews/workspace/scan/saved":
			if r.Method != http.MethodGet || r.URL.Query().Get("scan_id") != savedID || savedReport.Load() == nil {
				t.Error("expected the URI of the saved report")
				w.WriteHeader(http.StatusNotFound)
				return
			}
			json.NewEncoder(w).Encode(adversarylabs.SavedWorkspaceScan{Version: 1, SnapshotID: "snapshot", Report: *savedReport.Load()})
		case "/v1/reviews/workspace/scan":
			if r.Method == http.MethodGet {
				fmt.Fprint(w, `{"version":1,"categories":["pqc"],"snapshot_screening":true,"pqc_assessment":"subq","pqc_result_cache":true,"pqc_saved_groups":true}`)
				return
			}
			var request struct {
				adversarylabs.WorkspaceScanSource
				Scope, Diff, Assessment string
				Categories              []string
				Force                   bool
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if request.Scope != "tree" || request.Diff != "" || request.SnapshotID != "snapshot" || request.Assessment != "subq" ||
				len(request.Categories) != 1 || request.Categories[0] != "pqc" {
				t.Errorf("unexpected PQC request: %+v", request)
			}
			if request.Force {
				forcedScreens.Add(1)
			}
			partial := omitAssessment.Load()
			result := adversarylabs.ScanScreening{Complete: true, Files: 1, Candidates: []adversarylabs.ScanCandidate{
				{Path: "signer.go", Side: "head", Line: 2, Anchor: 2, Category: "pqc", RuleID: "pqc-classical-public-key", Signal: "RSA", Check: "Suggest migration."},
			}}
			if !partial {
				result.Assessment = &adversarylabs.ScanAssessment{Method: "subq", Decisions: []adversarylabs.ScanDecision{
					{Path: "signer.go", Side: "head", Line: 2, RuleID: "pqc-classical-public-key", Signal: "RSA", Outcome: "classical_only", Severity: "info"},
				}}
			}
			json.NewEncoder(w).Encode(result)
		default:
			t.Errorf("unexpected PQC endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	if err := store.SetAuth(adversarylabs.AuthKey(server.URL, "local"), adversarylabs.Auth{Token: "doomer-test-key"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("DOOMER_SCAN_API_KEY", "")
	args := []string{"--api-url", server.URL, "--profile", "local", "scan", "quick", dir, "--category", "pqc"}
	out, err := execute(t, "", args...)
	if err != nil || !strings.Contains(out, "Classical-only crypto\n  RSA  signer.go:2") {
		t.Fatalf("unexpected PQC output: %v %s", err, out)
	}
	out, err = execute(t, "", append(args, "--format", "prompt")...)
	if err != nil || !strings.Contains(out, "Review the Doomer post-quantum") ||
		!strings.Contains(out, `"outcome": "classical_only"`) || !strings.Contains(out, `"path": "signer.go"`) ||
		strings.Contains(out, "Suggest migration") || strings.Contains(out, "rsa.SignPSS()") {
		t.Fatalf("unexpected exported prompt: %v %s", err, out)
	}
	cbomArgs := append(slices.Clone(args), "--scope", "tree", "--head", "WORKTREE", "--format", "cyclonedx")
	var cbomOut, cbomErr bytes.Buffer
	runCBOM := func() error {
		cbomOut.Reset()
		cbomErr.Reset()
		root := NewRootCommand()
		root.SetOut(&cbomOut)
		root.SetErr(&cbomErr)
		root.SetArgs(cbomArgs)
		return root.Execute()
	}
	if err := runCBOM(); err != nil {
		t.Fatalf("CBOM scan: %v", err)
	}
	var bom pqcCBOM
	if err := json.Unmarshal(cbomOut.Bytes(), &bom); err != nil {
		t.Fatalf("stdout must contain only the BOM: %v", err)
	}
	if !slices.Contains(bom.Metadata.Properties, cbomProp("source:commit", reviewGit(t, dir, "rev-parse", "HEAD"))) ||
		!slices.Contains(bom.Metadata.Properties, cbomProp("source:kind", "worktree")) ||
		!slices.Contains(bom.Metadata.Properties, cbomProp("scan:screening-complete", "true")) ||
		len(bom.Components) != 1 || bom.Components[0].Name != "RSA" ||
		bom.Components[0].Evidence == nil || !slices.Equal(bom.Components[0].Evidence.Occurrences, []cbomOccurrence{{"signer.go", 2}}) ||
		!strings.Contains(cbomErr.String(), "waiting for Doomer") || strings.Contains(cbomOut.String(), "rsa.SignPSS") {
		t.Fatalf("unexpected CBOM: %s", cbomOut.String())
	}
	omitAssessment.Store(true)
	if err := runCBOM(); err == nil || !strings.Contains(err.Error(), "complete SubQ PQC assessment") {
		t.Fatalf("expected incomplete assessment error, got %v", err)
	}
	if err := json.Unmarshal(cbomOut.Bytes(), &bom); err != nil ||
		!slices.Contains(bom.Metadata.Properties, cbomProp("scan:status", "incomplete")) ||
		len(bom.Components) != 1 || !slices.Contains(bom.Components[0].Properties, cbomProp("crypto:assessment", "unassessed")) {
		t.Fatalf("expected partial CBOM with the original lead: %v %s", err, cbomOut.String())
	}
	omitAssessment.Store(false)
	var truncateAnswer atomic.Bool
	var modelCalls atomic.Int32
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelCalls.Add(1)
		var input struct {
			Tools    []any
			Stream   bool
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		if !input.Stream || len(input.Tools) != 0 || len(input.Messages) != 2 || !strings.Contains(input.Messages[0].Content, "recommend a fix or migration") ||
			!strings.Contains(input.Messages[1].Content, "rsa.SignPSS()") || !strings.Contains(input.Messages[1].Content, "classical_only") ||
			strings.Contains(input.Messages[1].Content, "Suggest migration") {
			t.Errorf("unexpected explanation request: %+v", input)
		}
		finish, content := "stop", `{"explanations":[{"id":1,"group":"other_signatures","evidence":"The signer calls RSA-PSS.","risk":"A break of RSA could allow a forged signature."}]}`
		if truncateAnswer.Load() {
			finish, content = "length", ""
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: "+`{"choices":[{"finish_reason":%q,"delta":{"role":"assistant","content":%q}}]}`+"\n\ndata: [DONE]\n\n", finish, content)
	}))
	defer modelServer.Close()
	t.Setenv("DOOMER_SCAN_BASE_URL", modelServer.URL+"/v1")
	t.Setenv("DOOMER_SCAN_API_KEY", "fixture-key")
	out, err = execute(t, "", append(args, "--explain", "--provider", "openai-compatible", "--model", "fixture")...)
	if err != nil || !strings.Contains(out, "Run doomer scan next from this checkout") || strings.Contains(out, savedID) ||
		!strings.Contains(out, "Other application signatures · 1 location") || !strings.Contains(out, "Risk here: A break of RSA could allow a forged signature.") {
		t.Fatalf("unexpected risk explanation: %v %s", err, out)
	}
	out, err = execute(t, "", append(args, "--explain", "--provider", "openai-compatible", "--model", "fixture", "--format", "json")...)
	if err != nil {
		t.Fatalf("unexpected JSON error: %v %s", err, out)
	}
	if report := scanJSON(t, out); report.SavedScanID != savedID || len(report.Groups) != 1 || report.Groups[0].LeadIDs[0] != 1 || len(report.Explanations) != 1 || len(report.Screening.Assessment.Decisions) != 1 {
		t.Fatalf("group membership or original evidence missing: %s", out)
	}
	if modelCalls.Load() != 1 || cacheReads.Load() != 2 || cacheWrites.Load() != 1 {
		t.Fatal("second scan should reuse saved explanations without calling the model or writing the exact result again")
	}
	t.Setenv("DOOMER_SCAN_API_KEY", "")
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nested)
	nextArgs := []string{"--api-url", server.URL, "--profile", "local", "scan", "next"}
	out, err = execute(t, "", nextArgs...)
	if err != nil || !strings.Contains(out, "group 1 of 1") || !strings.Contains(out, "signer.go:2") || modelCalls.Load() != 1 {
		t.Fatalf("expected the saved group without a model: %v %s", err, out)
	}
	out, err = execute(t, "", nextArgs...)
	if err != nil || !strings.Contains(out, "No more groups") {
		t.Fatalf("expected end of saved scan: %v %s", err, out)
	}
	t.Chdir(scanRepository(t))
	if out, err = execute(t, "", nextArgs...); err == nil || !strings.Contains(err.Error(), "no saved PQC scan for this checkout") {
		t.Fatalf("a different checkout must not inherit the saved scan: %v %s", err, out)
	}
	t.Setenv("DOOMER_SCAN_API_KEY", "fixture-key")
	out, err = execute(t, "", append(args, "--explain", "--provider", "openai-compatible", "--model", "fixture", "--force")...)
	if err != nil || forcedScreens.Load() != 1 || modelCalls.Load() != 2 || cacheReads.Load() != 2 || cacheWrites.Load() != 2 {
		t.Fatalf("force must refresh both screening and explanations: %v %s", err, out)
	}
	truncateAnswer.Store(true)
	out, err = execute(t, "", append(args, "--explain", "--provider", "openai-compatible", "--model", "fixture", "--format", "prompt", "--force")...)
	if err == nil || !strings.Contains(err.Error(), "0 of 1 leads explained") || !strings.Contains(err.Error(), "finish_reason=length") ||
		!strings.Contains(out, `"explanation_incomplete": true`) || !strings.Contains(out, `"outcome": "classical_only"`) || cacheWrites.Load() != 2 {
		t.Fatalf("incomplete explanation should preserve the SubQ prompt: %v %s", err, out)
	}
	omitAssessment.Store(true)
	out, err = execute(t, "", append(args, "--format", "json")...)
	if err == nil || !strings.Contains(err.Error(), "complete SubQ") || scanJSON(t, out).Status != "incomplete" {
		t.Fatalf("missing assessment accepted: %v %s", err, out)
	}
}

func TestScanQuickCallsReadOnlyModelAndSubmitsAnchoredHypotheses(t *testing.T) {
	store := isolate(t)
	dir := scanRepository(t)
	var submitted adversarylabs.WorkspaceSubmission
	var modelCalls, uploads atomic.Int32
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer fake-provider-key" {
			t.Error("missing model API route or separate credentials")
		}
		var body struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if modelCalls.Add(1) == 1 {
			fmt.Fprint(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"t1","type":"function","function":{"name":"read_source","arguments":"{\"side\":\"head\",\"path\":\"signer.go\",\"start\":2,\"end\":2}"}}]}}]}`)
			return
		}
		if last := body.Messages[len(body.Messages)-1]; last.Role != "tool" || !strings.Contains(last.Content, "2 func sign() { rsa.SignPSS() }") {
			t.Errorf("missing captured evidence in tool reply: %+v", last)
		}
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"areas\":[{\"id\":1,\"status\":\"concern\",\"hypothesis\":\"The release signer uses classical RSA.\",\"check\":\"Check whether verifiers support ML-DSA.\"}]}"}}]}`)
	}))
	defer modelServer.Close()
	doomerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer doomer-test-key" {
			t.Error("provider credential crossed into Doomer upload")
		}
		switch r.URL.Path {
		case "/v1/reviews/workspace/scan":
			if r.Method == http.MethodGet {
				if r.URL.Query().Get("catalog") != "quick" {
					t.Error("expected SaaS Quick categories")
				}
				fmt.Fprint(w, `{"version":1,"categories":["authorization"],"snapshot_screening":true}`)
			} else {
				fmt.Fprint(w, `{"complete":true,"files_screened":1,"candidates":[{"path":"signer.go","side":"head","line":2,"anchor_line":2,"rule_id":"live-quick-rule","category":"authorization","signal":"rsa.SignPSS","check":"Verify the signature algorithm."}]}`)
			}
		case "/v1/repositories":
			uploads.Add(1)
			fmt.Fprint(w, `{"repository_id":"repo","snapshot_id":"snapshot","complete":true}`)
		case "/v1/reviews/workspace":
			if err := json.NewDecoder(r.Body).Decode(&submitted); err != nil {
				t.Error(err)
			}
			json.NewEncoder(w).Encode(map[string]any{"scan": submitted.Scan, "id": "scan-test", "status": "completed", "look_closer_enabled": true, "full_review": map[string]bool{"enabled": false}, "early_assessment": map[string]any{"status": "ready", "leads": []any{}}})
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer doomerServer.Close()
	if err := store.SetAuth(adversarylabs.AuthKey(doomerServer.URL, "local"), adversarylabs.Auth{Token: "doomer-test-key"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOOMER_SCAN_BASE_URL", modelServer.URL+"/v1")
	t.Setenv("DOOMER_SCAN_API_KEY", "fake-provider-key")
	out, err := execute(t, "", "--api-url", doomerServer.URL, "--profile", "local", "scan", "quick", dir, "--category", "authorization",
		"--provider", "openai-compatible", "--model", "fixture", "--format", "json")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	report := scanJSON(t, out)
	if report.Status != "complete" || len(report.Screening.Candidates) != 1 || report.Screening.Candidates[0].RuleID != "live-quick-rule" || submitted.Scan == nil || submitted.Scan.Scope != "tree" || !submitted.AgentAssessmentComplete ||
		len(submitted.Hypotheses) != 1 || submitted.Hypotheses[0].Line != 2 || submitted.Hypotheses[0].Path != "signer.go" ||
		strings.Contains(submitted.Hypotheses[0].Hypothesis, "added") || modelCalls.Load() != 2 || uploads.Load() != 2 || submitted.SnapshotID != "snapshot" || submitted.Diff != "" {
		t.Fatalf("wrong Quick exchange: %+v", submitted)
	}
}

func TestScanDeepSendsNamedAdversaryAndRejectsUnacknowledgedScan(t *testing.T) {
	store := isolate(t)
	dir := scanRepository(t)
	var uploads atomic.Int32
	var submitted adversarylabs.WorkspaceSubmission
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/reviews/workspace/scan":
			fmt.Fprint(w, `{"version":1,"adversaries":["library/security/post-quantum-readiness"]}`)
		case "/v1/repositories":
			uploads.Add(1)
			fmt.Fprint(w, `{"repository_id":"repo","snapshot_id":"snapshot","complete":true}`)
		case "/v1/reviews/workspace":
			if err := json.NewDecoder(r.Body).Decode(&submitted); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `{"id":"scan-test","status":"completed","look_closer_enabled":false,"full_review":{"enabled":true}}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	if err := store.SetAuth(adversarylabs.AuthKey(server.URL, "local"), adversarylabs.Auth{Token: "doomer-test-key"}); err != nil {
		t.Fatal(err)
	}
	base := []string{"--api-url", server.URL, "--profile", "local", "scan", "deep", dir, "--format", "json", "--adversary"}
	if _, err := execute(t, "", append(append([]string{}, base...), "security/missing")...); err == nil || uploads.Load() != 0 {
		t.Fatalf("unknown package reached upload: %v", err)
	}
	out, err := execute(t, "", append(base, "security/post-quantum-readiness")...)
	if err == nil || !strings.Contains(err.Error(), "did not confirm") || scanJSON(t, out).Status != "incomplete" {
		t.Fatalf("missing protocol acknowledgement accepted: %v %s", err, out)
	}
	if submitted.Scan == nil || submitted.Scan.Scope != "tree" || len(submitted.Scan.Adversaries) != 1 ||
		submitted.Scan.Adversaries[0] != "library/security/post-quantum-readiness" || *submitted.LookCloser || !*submitted.FullReview {
		t.Fatalf("wrong Deep request: %+v", submitted)
	}
}
