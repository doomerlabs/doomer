package cmd

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	quick "github.com/doomerlabs/doomer/internal/scan"
	"github.com/doomerlabs/doomer/internal/version"
	"github.com/doomerlabs/doomer/pkg/adversarylabs"
	"github.com/doomerlabs/doomer/pkg/sourcesnapshot"
)

func TestPQCCBOMPreservesUncertaintyWithoutExportingRawEvidence(t *testing.T) {
	const secret = "secret-fixture-payload"
	candidates := []adversarylabs.ScanCandidate{
		{Path: "auth.go", Side: "head", Line: 4, Signal: "RS256", Check: secret},
		{Path: "auth.go", Side: "head", Line: 9, Signal: "RS256", Failure: secret},
		{Path: "auth.go", Side: "head", Line: 11, Signal: "Ed25519"},
		{Path: "auth.go", Side: "head", Line: 14, Signal: "-----BEGIN PRIVATE KEY-----" + secret},
		{Path: "handshake.go", Side: "head", Line: 8, Signal: "X25519MLKEM768"},
		{Path: "/outside/" + secret, Side: "head", Line: 1, Signal: "DSA"},
		{Path: "auth.go", Side: "head", Line: 2, Signal: "ECDSA"},
	}
	var decisions []adversarylabs.ScanDecision
	for i, outcome := range []string{"classical_only", "classical_only", "uncertain", "uncertain", "hybrid_or_pqc", "uncertain", "false_positive"} {
		c := candidates[i]
		decisions = append(decisions, adversarylabs.ScanDecision{Path: c.Path, Side: c.Side, Line: c.Line, Signal: c.Signal, Outcome: outcome})
	}
	report := scanReport{
		Scope: "tree", Status: "incomplete", Files: 3, Error: secret,
		Screening: &adversarylabs.ScanScreening{
			Files: 2, Candidates: candidates,
			Assessment: &adversarylabs.ScanAssessment{Method: "subq", Decisions: decisions},
		},
		Skipped: map[string]string{secret: sourcesnapshot.SkipDoomerIgnore},
		Explanations: []quick.PQCExplanation{{
			Lead:  quick.PQCLead{Path: "auth.go", Line: 11, Side: "head", Signal: "Ed25519"},
			Group: "private_keys", Evidence: secret, Risk: secret, Limits: secret,
		}},
	}
	source := pqcCBOMSource{
		commit: strings.Repeat("a", 40), kind: "worktree", filtered: true, excludedByIncludes: 2,
		files: map[string]bool{"auth.go": true, "handshake.go": true},
	}
	var out bytes.Buffer
	if err := writePQCCBOM(&out, report, source); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), secret) || strings.Contains(out.String(), "BEGIN PRIVATE KEY") {
		t.Fatalf("raw scan data leaked in CBOM: %s", &out)
	}
	var bom pqcCBOM
	if err := json.Unmarshal(out.Bytes(), &bom); err != nil {
		t.Fatal(err)
	}
	if bom.Format != "CycloneDX" || bom.SpecVersion != "1.6" || bom.Schema != cbomSchema ||
		bom.Metadata.Tools.Components[0].Version != version.Version ||
		!slices.Equal(bom.Compositions, []cbomComposition{{"incomplete"}}) {
		t.Fatalf("invalid CBOM metadata or composition: %s", &out)
	}
	for _, want := range []cbomProperty{
		cbomProp("scan:screening-complete", "false"), cbomCount("scan:screened-files", 2),
		cbomCount("exclusions:doomerignore", 1), cbomCount("exclusions:outside-include", 2),
		cbomProp("lead:uncertain:location", "auth.go:14"),
	} {
		if !slices.Contains(bom.Metadata.Properties, want) {
			t.Errorf("metadata is missing %+v", want)
		}
	}

	if len(bom.Components) != 4 {
		t.Fatalf("unexpected assets: %s", &out)
	}
	byName := map[string]cbomComponent{}
	for _, component := range bom.Components {
		byName[component.Name] = component
	}
	jwt := byName["RS256"]
	if jwt.Evidence == nil || !slices.Equal(jwt.Evidence.Occurrences, []cbomOccurrence{{"auth.go", 4}, {"auth.go", 9}}) ||
		!slices.Contains(jwt.Properties, cbomProp("crypto:usage", "JOSE signatures")) ||
		!slices.Contains(byName["X25519MLKEM768"].Properties, cbomProp("crypto:assessment", "hybrid_or_pqc")) ||
		!slices.Contains(byName["Ed25519"].Properties, cbomProp("crypto:assessment", "uncertain")) ||
		!slices.Contains(byName["Ed25519"].Properties, cbomProp("crypto:usage", "private-key handling")) ||
		byName["DSA"].Evidence != nil {
		t.Fatalf("asset usage, assessment, or locations are incorrect: %s", &out)
	}
}

func TestCycloneDXFormatRequiresWholeTreePQCQuick(t *testing.T) {
	for _, args := range [][]string{
		{"quick"}, {"quick", "--category", "pqc", "--category", "authorization"},
		{"quick", "--category", "pqc", "--scope", "diff"},
		{"quick", "--category", "pqc", "--base", "HEAD"},
		{"quick", "--category", "pqc", "--list-categories"},
		{"deep"}, {"next"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			command := append([]string{"scan", "--format", "cyclonedx"}, args...)
			if out, err := execute(t, "", command...); err == nil || !strings.Contains(err.Error(), "--format") || out != "" {
				t.Fatalf("expected format validation, got %v and %q", err, out)
			}
		})
	}
}
