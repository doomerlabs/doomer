package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureDefault = "Default rules\nKeep the host restrictions.\n"

func defaultPolicyFixture(t *testing.T) (string, string, string) {
	t.Helper()
	isolate(t)
	path, _ := currentCodexFixture(t)
	t.Chdir(t.TempDir())
	detectedCodexVersion = func(context.Context) string { return "0.177.3" }
	original := codexDefaultPolicyDigest
	codexDefaultPolicyDigest = codexTemplateDigest(fixtureDefault)
	t.Cleanup(func() { codexDefaultPolicyDigest = original })
	catalog := filepath.Join(filepath.Dir(path), "models_cache.json")
	data, err := json.Marshal(map[string]any{"client_version": "0.177.3", "models": []any{
		map[string]any{"slug": "codex-auto-review", "model_messages": map[string]any{"auto_review": map[string]string{"policy": fixtureDefault, "policy_template": "unused template"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	resetFixture(t, catalog, string(data))
	return path, catalog, string(data)
}

func TestCodexDefaultMergeRequiresCurrentReviewedProposal(t *testing.T) {
	path, catalog, data := defaultPolicyFixture(t)
	manager := t.TempDir()
	t.Setenv("DOOMER_TOKEN", "doomer_anon_"+strings.Repeat("a", 43))
	api := "https://doomer.ai/api"
	state, err := json.Marshal(agentHookState{API: api, Grants: []agentUploadGrant{{Scope: "global", API: api, ApprovedAt: time.Now()}}})
	if err != nil {
		t.Fatal(err)
	}
	resetFixture(t, filepath.Join(manager, "state.json"), string(state))
	inspect := func() codexReviewPolicy {
		out, err := execute(t, "", "watch", "codex-policy", "--manager-home", manager)
		var report npmCodexPolicyReport
		if err != nil || json.Unmarshal([]byte(out), &report) != nil || len(report.Policies) != 1 {
			t.Fatal(err, out)
		}
		return report.Policies[0]
	}
	proposal := inspect()
	if proposal.State != "missing" || proposal.DefaultPolicySHA256 != codexDefaultPolicyDigest || npmCodexProposal(proposal) == "" || !strings.Contains(proposal.Changes[0], "automatic updates") {
		t.Fatal("no explicit proposal for the verified copy", proposal)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("inspection created a policy", err)
	}
	resetFixture(t, catalog, strings.Replace(data, "Keep the host", "Remove the host", 1))
	if _, err := execute(t, "", proposal.InstallCommand[1:]...); err == nil {
		t.Fatal("applied a stale proposal")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("rejected proposal wrote a policy")
	}
	resetFixture(t, catalog, data)
	if out, err := execute(t, "", proposal.InstallCommand[1:]...); err != nil {
		t.Fatal(out, err)
	}
	installed := resetContents(t, path)
	full, err := codexAutoReviewString([]byte(installed), codexPolicyCurrent)
	if err != nil || full != fixtureDefault+proposal.ExtraPolicy || !strings.Contains(full, "watch hypotheses") {
		t.Fatal("lost default or scope", err)
	}
	if got := inspect(); got.State != "configured" || len(got.InstallCommand) != 0 || got.Activation != "unverified" {
		t.Fatal("unexpected post-install state", got)
	}
	plan := resetPlan{}
	plan.discoverAgent("Codex", filepath.Dir(path))
	plan.run(t.Context())
	if after := resetContents(t, path); strings.Contains(after, codexDefaultMarker) || strings.Contains(after, "policy =") {
		t.Fatal("reset left pinned policy", after)
	}
}

func TestCodexDefaultMigratesOnlyOwnedLegacySettings(t *testing.T) {
	path, catalog, data := defaultPolicyFixture(t)
	desktop := filepath.Join(filepath.Dir(path), "models_cache.codex_work_desktop.json")
	if err := os.Rename(catalog, desktop); err != nil {
		t.Fatal(err)
	}
	evidence := managedConsentEvidence{Agent: "codex", Account: "account", Profile: "default", Service: "https://example.test/api", CredentialDirectory: "/creds", AllRepositories: true}
	legacy := "Keep my unrelated legacy rule.\n"
	template := "{{ tenant_policy_config }}\n{{ extra_policy }}\n"
	before, err := patchCodexExtraPolicy([]byte("# keep\nmodel = 'test'\n"), legacy+proposedCodexReviewPolicy(evidence).ExtraPolicy)
	if err != nil {
		t.Fatal(err)
	}
	before, err = patchCodexAutoReviewString(before, codexPolicyTemplate, template)
	if err != nil {
		t.Fatal(err)
	}
	before = markCodexReviewerTemplate(before, template)
	resetFixture(t, path, string(before))
	proposal, _, err := inspectCodexReviewPolicy(evidence)
	if err != nil || proposal.State != "migration_required" {
		t.Fatal(err, proposal)
	}
	resetFixture(t, desktop, strings.Replace(data, "0.177.3", "0.176.0", 1))
	if err := applyReviewedCodexPolicy(t.Context(), proposal, evidence); err == nil || resetContents(t, path) != string(before) {
		t.Fatal("failed to recheck catalog under lock")
	}
	resetFixture(t, desktop, data)
	if err := applyReviewedCodexPolicy(t.Context(), proposal, evidence); err != nil {
		t.Fatal(err)
	}
	installed := []byte(resetContents(t, path))
	got, err := codexExtraPolicy(installed)
	if err != nil || got != legacy || bytes.Contains(installed, []byte(codexPolicyTemplate)) || !bytes.Contains(installed, []byte("# keep")) {
		t.Fatal("changed an unrelated setting or left a stale template", err)
	}
	backups, _ := filepath.Glob(path + ".before-doomer-*")
	if len(backups) != 1 || resetContents(t, backups[0]) != string(before) {
		t.Fatal("missing exact backup")
	}
	manager := t.TempDir()
	state, err := json.Marshal(agentHookState{CredentialDirs: map[string]string{evidence.Service: evidence.CredentialDirectory}})
	if err != nil {
		t.Fatal(err)
	}
	resetFixture(t, filepath.Join(manager, "state.json"), string(state))
	for _, edit := range []string{"", "Keep my new restriction.\n"} {
		original, err := patchCodexAutoReviewString(installed, codexPolicyCurrent, fixtureDefault+proposal.ExtraPolicy+edit)
		if err != nil {
			t.Fatal(err)
		}
		resetFixture(t, path, string(original))
		if out, err := execute(t, "", "watch", "codex-policy", "--remove", "--manager-home", manager); err != nil {
			t.Fatal(out, err)
		}
		after := resetContents(t, path)
		policy, err := codexAutoReviewString([]byte(after), codexPolicyCurrent)
		want := ""
		if edit != "" {
			want = fixtureDefault + edit
		}
		if err != nil || policy != want || strings.Contains(after, codexDefaultMarker) {
			t.Fatal("unexpected policy after uninstall", policy, err)
		}
	}
}

func TestCodexDefaultRejectsUnverifiedCatalogs(t *testing.T) {
	path, catalog, data := defaultPolicyFixture(t)
	for _, tc := range []struct{ name, contents string }{
		{"invalid", "{"},
		{"different version", strings.Replace(data, "0.177.3", "0.177.2", 1)},
		{"different reviewer", strings.Replace(data, "codex-auto-review", "other", 1)},
		{"changed policy", strings.Replace(data, "Default", "custom", 1)},
		{"template only", strings.Replace(data, "\"policy\"", "\"unknown\"", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetFixture(t, catalog, tc.contents)
			if p, _, err := inspectCodexReviewPolicy(managedConsentEvidence{}); err != nil || p.State != "blocked" || len(p.updatedConfig) > 0 {
				t.Fatal(p, err)
			}
		})
	}
	resetFixture(t, catalog, data)
	resetFixture(t, path, "model_catalog_json = 'other.json'\n")
	if p, _, err := inspectCodexReviewPolicy(managedConsentEvidence{}); err != nil || p.State != "blocked" {
		t.Fatal("ignored custom catalog", err)
	}
	resetFixture(t, path, "")
	named := filepath.Join(filepath.Dir(path), "work.config.toml")
	resetFixture(t, named, "model_catalog_json = 'work.json'\n")
	if p, _, err := inspectCodexReviewPolicy(managedConsentEvidence{}); err != nil || p.State != "blocked" {
		t.Fatal("ignored named catalog override", err)
	}
	resetFixture(t, named, "")
	desktop := filepath.Join(filepath.Dir(path), "models_cache.codex_work_desktop.json")
	resetFixture(t, desktop, strings.Replace(data, "0.177.3", "0.176.0", 1))
	if p, _, err := inspectCodexReviewPolicy(managedConsentEvidence{}); err != nil || p.State != "missing" {
		t.Fatal("identical rules from an older supported client blocked a current catalog", err)
	}
	resetFixture(t, desktop, strings.Replace(data, "Default", "other", 1))
	if p, _, err := inspectCodexReviewPolicy(managedConsentEvidence{}); err != nil || p.State != "blocked" {
		t.Fatal("conflicting desktop catalog", err)
	}
}

func TestCodexDefaultDoesNotCreateUnreadableConfig(t *testing.T) {
	path, _, _ := defaultPolicyFixture(t)
	resetFixture(t, path, "#"+strings.Repeat("a", maxCodexConfigBytes-2)+"\n")
	p, _, err := inspectCodexReviewPolicy(managedConsentEvidence{})
	if err != nil || p.State != "blocked" || !strings.Contains(p.Action, "4 MiB") {
		t.Fatal("oversized config would block reinspection or uninstall", err)
	}
}
