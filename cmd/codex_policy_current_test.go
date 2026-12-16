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

	"github.com/doomerlabs/doomer/internal/doctor"
	"github.com/doomerlabs/doomer/internal/livewatch"
	"github.com/doomerlabs/doomer/internal/managed"
	watching "github.com/doomerlabs/doomer/internal/watch"
)

func currentCodexFixture(t *testing.T) (string, []byte) {
	t.Helper()
	previous := detectedCodexVersion
	detectedCodexVersion = func(context.Context) string { return "0.172.0" }
	t.Cleanup(func() { detectedCodexVersion = previous })
	profile := t.TempDir()
	t.Setenv("CODEX_HOME", profile)
	t.Setenv("HOME", t.TempDir())
	path, err := codexConfigPath()
	if err != nil || path != filepath.Join(profile, "config.toml") {
		t.Fatal(path, err)
	}
	return path, readCodexFixture(t, "full.toml")
}

func readCodexFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "codex-policy", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCurrentCodexPolicyFixtures(t *testing.T) {
	consent := managedConsentEvidence{Account: "fixture-account", Agent: "codex", Profile: "default", Service: "https://doomer.ai/api", Repository: "fixture-repo", CredentialDirectory: "/fixture-credentials"}
	for _, scenario := range []struct {
		name, state, reason                                 string
		full, legacy, custom, managed, malformed, ambiguous bool
	}{
		{name: "fresh requires full baseline", state: "blocked", reason: "full effective Auto-review policy"},
		{name: "fresh with existing full policy", state: "missing", full: true},
		{name: "Vandoor legacy config", state: "blocked", reason: "full effective Auto-review policy", legacy: true},
		{name: "migration with existing full policy", state: "migration_required", full: true, legacy: true},
		{name: "keep custom legacy policy text", state: "migration_required", full: true, legacy: true, custom: true},
		{name: "managed full policy", state: "blocked", reason: "administrator", full: true, managed: true},
		{name: "malformed TOML", state: "blocked", reason: "malformed", malformed: true},
		{name: "custom template", state: "blocked", reason: "custom instructions", full: true, ambiguous: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			path, full := currentCodexFixture(t)
			var original []byte
			if scenario.full {
				original = full
			}
			if scenario.legacy || scenario.ambiguous {
				template := "{{ tenant_policy_config }}\n{{ extra_policy }}\n"
				original, _ = patchCodexAutoReviewString(original, codexPolicyTemplate, template)
				if !scenario.ambiguous {
					original = markCodexReviewerTemplate(original, template)
				}
			}
			if scenario.legacy {
				legacy := consent
				legacy.CredentialDirectory = ""
				text := codexReviewPolicyText(legacy, false).ExtraPolicy
				if scenario.custom {
					text = "Keep custom legacy text.\n" + text
				}
				original, _ = patchCodexExtraPolicy(original, text)
			}
			if scenario.managed {
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), "requirements.toml"), readCodexFixture(t, "requirements.toml"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.malformed {
				original = readCodexFixture(t, "malformed.toml")
			}
			if original != nil {
				if err := os.WriteFile(path, original, 0640); err != nil {
					t.Fatal(err)
				}
			}
			proposal, _, err := inspectCodexReviewPolicy(consent)
			if err != nil || proposal.State != scenario.state || proposal.CodexVersion != "0.172.0" {
				t.Fatalf("unexpected policy state for %s: %v", scenario.name, err)
			}
			before, _ := os.ReadFile(path)
			if !bytes.Equal(before, original) {
				t.Fatal("inspection changed config")
			}
			err = installCodexReviewPolicy(consent)
			if scenario.state == "blocked" {
				after, _ := os.ReadFile(path)
				if err == nil || !strings.Contains(err.Error(), scenario.reason) || !bytes.Equal(after, original) {
					t.Fatalf("unsafe operation: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			after, _ := os.ReadFile(path)
			base, _ := codexAutoReviewString(full, codexPolicyCurrent)
			policy, err := codexAutoReviewString(after, codexPolicyCurrent)
			if err != nil || policy != base+proposal.ExtraPolicy || !bytes.Contains(after, []byte("# Keep this trailing comment.")) || !bytes.Contains(after, []byte("timeout_ms = 25000")) {
				t.Fatal("full policy or unrelated TOML changed", err)
			}
			if bytes.Contains(after, []byte(codexTemplateMarker)) || bytes.Contains(after, []byte(codexPolicyTemplate+" =")) || bytes.Contains(after, []byte(codexPolicyLegacy+" =")) != scenario.custom {
				t.Fatal("legacy settings not migrated correctly")
			}
			if scenario.custom {
				legacy, _ := codexExtraPolicy(after)
				if legacy != "Keep custom legacy text.\n" {
					t.Fatal("custom legacy policy changed")
				}
			}
			proposal, _, err = inspectCodexReviewPolicy(consent)
			if err != nil || proposal.State != "configured" {
				t.Fatal(proposal, err)
			}
			if err := installCodexReviewPolicy(consent); err != nil {
				t.Fatal(err)
			}
			repeat, _ := os.ReadFile(path)
			backups, _ := filepath.Glob(path + ".before-doomer-*")
			if len(backups) != 1 || !bytes.Equal(repeat, after) {
				t.Fatal("repeat update was not idempotent")
			}
			backup, _ := os.ReadFile(backups[0])
			if !bytes.Equal(backup, original) {
				t.Fatal("backup did not preserve exact previous bytes")
			}
		})
	}
}

func TestCodexQuickPolicyRequiresReviewedFullPolicy(t *testing.T) {
	path, full := currentCodexFixture(t)
	consent := managedConsentEvidence{Account: "fixture", Agent: "codex", Service: "https://example.test/api", Profile: "default", AllRepositories: true}
	base, _ := codexAutoReviewString(full, codexPolicyCurrent)
	legacy, err := patchCodexExtraPolicy(nil, proposedCodexReviewPolicy(consent).ExtraPolicy)
	if err != nil {
		t.Fatal(err)
	}
	template := "{{ tenant_policy_config }}\n{{ extra_policy }}\n"
	legacy, err = patchCodexAutoReviewString(legacy, codexPolicyTemplate, template)
	if err != nil {
		t.Fatal(err)
	}
	legacy = markCodexReviewerTemplate(legacy, template)
	if err := os.WriteFile(path, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"0.175.0", "0.176.0", "0.177.3"} {
		detectedCodexVersion = func(context.Context) string { return version }
		proposal, _, err := inspectCodexReviewPolicy(consent)
		if err != nil || proposal.PolicyKey != codexPolicyCurrent || proposal.State != "blocked" || len(proposal.Changes) != 0 ||
			!strings.Contains(proposal.Action, "ignores the legacy extra_policy") || !strings.Contains(proposal.Action, "guardian_extra_policy") {
			t.Fatalf("expected legacy settings warning on %s: %+v %v", version, proposal, err)
		}
		if err := applyReviewedCodexPolicy(t.Context(), proposal, consent); err == nil {
			t.Fatal("replaced the default policy")
		}
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, legacy) {
		t.Fatal("changed the legacy profile without a full local policy")
	}
	if codexPolicyKey("0.178.0") != "" || codexPolicyKey("0.177.0-alpha.1") != "" {
		t.Fatal("unverified Codex versions must fail closed")
	}
	// A review of an earlier command scope must not silently approve a new one.
	command := codexCurrentPolicyText(proposedCodexReviewPolicy(consent).ExtraPolicy, mustExecutable(), path)
	previous := strings.Replace(command, codexRegistrationInstructions, "", 1)
	if previous == command || strings.Contains(previous, "watch add") {
		t.Fatal("expected one request-scoped registration instruction in the current scope")
	}
	data, err := patchCodexAutoReviewString(legacy, codexPolicyCurrent, base+previous)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	proposal, _, err := inspectCodexReviewPolicy(consent)
	if err != nil || proposal.State != "migration_required" || proposal.Activation != "unverified" || !strings.Contains(proposal.ExtraPolicy, "watch hypotheses") {
		t.Fatal(proposal, err)
	}
	store := managed.Store{Root: t.TempDir()}
	old := *proposal
	old.ExtraPolicy = previous
	if codexReviewPolicyProposalDigest(store, &old) == codexReviewPolicyProposalDigest(store, proposal) {
		t.Fatal("a prior approval must not authorize the new registration scope")
	}
	if err := declineCodexReviewPolicy(store, &old); err != nil {
		t.Fatal(err)
	}
	if declined, err := codexReviewPolicyDeclined(store, proposal); err != nil || !declined {
		t.Fatal("lost previous explicit refusal", err)
	}
	if before, _ := os.ReadFile(path); !bytes.Equal(before, data) {
		t.Fatal("inspection or decline changed policy")
	}
	if got, err := codexAutoReviewString(proposal.updatedConfig, codexPolicyCurrent); err != nil || got != base+command {
		t.Fatal("proposal must preserve all baseline rules and replace only known scope", err)
	}
}

func TestCodexRegistrationScopeMigration(t *testing.T) {
	path, full := currentCodexFixture(t)
	detectedCodexVersion = func(context.Context) string { return "0.177.3" }
	consent := managedConsentEvidence{Account: "fixture", Agent: "codex", Service: "https://example.test/api", Profile: "default", CredentialDirectory: t.TempDir(), Repository: "checkout"}
	block := proposedCodexReviewPolicy(consent).ExtraPolicy
	header := codexCommandScopeHeader(block, mustExecutable(), path)
	current := codexCurrentPolicyText(block, mustExecutable(), path)
	for _, rule := range []string{"watch add DIRECTORY --control KEY", "one approved checkout", "active key from this turn's Doomer hook", "without --control", "watch hypotheses"} {
		if !strings.Contains(current, rule) {
			t.Fatalf("missing registration or assessment constraint %q", rule)
		}
	}
	state := agentHookState{CredentialDirs: map[string]string{consent.Service: consent.CredentialDirectory}}
	const custom = "Keep this rule.\n"
	for _, previous := range []string{header + codexCommandScopeInstructions, header + codexAssessmentInstructions + codexCommandScopeInstructions} {
		data, err := patchCodexAutoReviewString(full, codexPolicyCurrent, previous+custom)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		proposal, _, err := inspectCodexReviewPolicy(consent)
		if err != nil || proposal.State != "migration_required" {
			t.Fatal(proposal, err)
		}
		if err := applyReviewedCodexPolicy(t.Context(), proposal, consent); err != nil {
			t.Fatal(err)
		}
		updated, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := codexAutoReviewString(updated, codexPolicyCurrent); err != nil || got != custom+current {
			t.Fatal("migration must replace only the old scope and keep custom rules", err)
		}
		if p, _, err := inspectCodexReviewPolicy(consent); err != nil || p.State != "configured" {
			t.Fatal("repeated inspection proposed another migration", err)
		}
	}
	edited := strings.Replace(current, "one approved checkout", "only this checkout", 1)
	if got := stripNodeCodexPolicies(current+custom+edited, state, nil); got != custom+edited {
		t.Fatal("uninstall must remove only the unmodified registration scope")
	}
}

func TestCurrentCodexPolicyPreservesManagedSupplementAndCustomTemplate(t *testing.T) {
	path, data := currentCodexFixture(t)
	detectedCodexVersion = func(context.Context) string { return "0.177.3" }
	template := "user-owned {{ extra_policy }}"
	// Marker text inside a multiline string must never confer ownership.
	data = append(data, []byte("description = '''\n"+codexTemplateMarker+codexTemplateDigest(template)+"\n'''\n")...)
	custom, err := patchCodexAutoReviewString(data, codexPolicyTemplate, template)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := codexReviewPolicyConfig(path, custom, managedConsentEvidence{}); err == nil || !strings.Contains(err.Error(), "custom instructions") {
		t.Fatal("accepted embedded marker", err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "requirements.toml"), []byte("guardian_extra_policy = 'additional restrictions'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := codexReviewPolicyConfig(path, data, managedConsentEvidence{}); err == nil || !strings.Contains(err.Error(), "guardian_extra_policy") {
		t.Fatal("ignored managed supplement", err)
	}
}

func TestCurrentCodexPolicyDistinguishesDefaultHomeFromProjectOverride(t *testing.T) {
	path, full := currentCodexFixture(t)
	home, err := filepath.EvalSymlinks(os.Getenv("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Chdir(home)
	other := filepath.Join(home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(other), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, full, 0600); err != nil {
		t.Fatal(err)
	}
	if got := codexPolicyOverride(path, true); got != "" {
		t.Fatal("default profile unexpectedly blocked an independent profile", got)
	}
	trusted := "[projects.'" + home + "']\ntrust_level = 'trusted'\n"
	if err := os.WriteFile(path, []byte(trusted), 0600); err != nil {
		t.Fatal(err)
	}
	if got := codexPolicyOverride(path, true); got != other {
		t.Fatal("missed a trusted project override", got)
	}
	if err := os.WriteFile(path, full, 0600); err != nil {
		t.Fatal(err)
	}
	reviewGit(t, home, "init")
	if got := codexPolicyOverride(path, true); got != other {
		t.Fatal("missed a repository policy", got)
	}
}

func TestCurrentCodexDoctorApprovalEvidence(t *testing.T) {
	path, catalog, _ := defaultPolicyFixture(t)
	manager := t.TempDir()
	t.Setenv("CODEX_THREAD_ID", "fixture-thread")
	t.Setenv("DOOMER_HOME", manager)
	t.Setenv("DOOMER_TOKEN", "")
	t.Setenv("DOOMER_API_URL", "")
	t.Setenv("DOOMER_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	reviewGit(t, repo, "init")
	root, err := livewatch.Root(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	executable := mustExecutable()
	owner := "--owner=doomer-node"
	command, err := npmHookCommand(npmSetupOptions{home: manager, executable: executable}, "codex", owner)
	if err != nil {
		t.Fatal(err)
	}
	if err := installNPMHookFile(filepath.Join(filepath.Dir(path), "hooks.json"), "codex", owner, command); err != nil {
		t.Fatal(err)
	}
	api := "https://doomer.ai/api"
	if err := watching.Write(filepath.Join(manager, "state.json"), map[string]any{
		"api": api, "executable": executable,
		"identities": map[string]string{api: "doomer_anon_" + strings.Repeat("a", 43)},
		"grants":     []agentUploadGrant{{Scope: "global", API: api, ApprovedAt: time.Now()}},
	}); err != nil {
		t.Fatal(err)
	}
	raw := []byte("[auto_review]\nextra_policy = 'private fixture'\nexperimental_policy_template = ''\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	read := func(args ...string) map[string]any {
		t.Helper()
		out, err := execute(t, "", append([]string{"doctor", "--no-upload", "--repo", repo, "--json"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "control-key-fixture") || strings.Contains(out, "private fixture") {
			t.Fatal("doctor leaked input")
		}
		var report struct{ Codex map[string]any }
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatal(err)
		}
		return report.Codex
	}
	status := read()
	if status["hook_installed"] != true || status["hook_run"] != "unverified" || status["session_test_prompt"] != doctor.SessionPrompt ||
		status["policy_key"] != codexPolicyCurrent || status["legacy_policy_ignored"] != true {
		t.Fatal(status)
	}
	recordCodexDoctorReceipt(t.Context(), manager, root, hookIdentity{Session: "fixture-thread", Turn: "fixture-turn"}, false, false)
	if next := read()["next"].(string); !strings.Contains(next, "replace all default rules") || !strings.Contains(next, "Rerun setup") {
		t.Fatal("legacy-only detector did not explain the verified copy", next)
	}
	desktop := filepath.Join(filepath.Dir(path), "models_cache.codex_work_desktop.json")
	resetFixture(t, desktop, strings.Replace(resetContents(t, catalog), "Keep the host", "Different", 1))
	if next := read()["next"].(string); strings.Contains(next, "Rerun setup") || !strings.Contains(next, "matching verified reviewer rules") {
		t.Fatal("Doctor offered setup with conflicting reviewer catalogs", next)
	}
	events := filepath.Join(t.TempDir(), "events.jsonl")
	if err := watching.Write(events, map[string]any{"method": "item/autoApprovalReview/completed", "params": map[string]any{
		"threadId": "fixture-thread", "review": map[string]string{"status": "denied", "rationale": "private fixture"},
		"action": map[string]string{"type": "command", "cwd": root, "command": "/bin/bash -lc " + watching.Quote(watching.Quote(executable)+" watch findings respond --control control-key-fixture <<'EOF'\nprivate fixture\nEOF")},
	}}); err != nil {
		t.Fatal(err)
	}
	status = read("--codex-events", events)
	if status["hook_run"] != "verified" || status["watcher"] != "startup_recorded" || status["review"] != "unverified" ||
		status["approval_layer"] != "codex_auto_review" || status["upload_consent"] != "matches_saved_scope" {
		t.Fatal(status)
	}
	t.Setenv("CODEX_THREAD_ID", "a-different-thread")
	status = read("--codex-events", events)
	if status["approval_layer"] != "unverified" || status["hook_run"] != "unverified" {
		t.Fatal(status)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(raw, after) {
		t.Fatal("Doctor changed Codex config")
	}
}

func TestCurrentCodexPolicyRemovesSupersededScopeWithCurrentPolicyPresent(t *testing.T) {
	path, full := currentCodexFixture(t)
	consent := managedConsentEvidence{Account: "fixture", Service: "https://doomer.ai/api", Profile: "default", Agent: "codex", Repository: "checkout"}
	base, err := codexAutoReviewString(full, codexPolicyCurrent)
	if err != nil {
		t.Fatal(err)
	}
	wide := consent
	wide.Repository, wide.AllRepositories = "", true
	old := proposedCodexReviewPolicy(wide).ExtraPolicy
	current := codexCurrentPolicyText(proposedCodexReviewPolicy(consent).ExtraPolicy, mustExecutable(), path)
	data, err := patchCodexAutoReviewString(full, codexPolicyCurrent, base+old+current+"Keep policy footer.\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	proposal, _, err := inspectCodexReviewPolicy(consent)
	if err != nil || proposal.State != "migration_required" {
		t.Fatal("stale all-repositories scope was not flagged", err)
	}
	if err := applyReviewedCodexPolicy(t.Context(), proposal, consent); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := codexAutoReviewString(out, codexPolicyCurrent)
	if err != nil || policy != base+current+"Keep policy footer.\n" {
		t.Fatal("migration failed to remove only the superseded scope", err)
	}
}

func TestCodexDoctorChecksVersionAppropriateLocalPolicy(t *testing.T) {
	const legacy = "extra_policy = 'fixture authorization'\n"
	const current = "policy = 'full policy with fixture authorization'\n"
	for _, tc := range []struct {
		name, version, config, want, requirements, browser string
	}{
		{name: "legacy", version: "0.167.1", config: legacy, want: "recorded"},
		{name: "legacy only on current Codex", version: "0.172.0", config: legacy, want: "missing"},
		{name: "stale legacy with custom policy", version: "0.172.0", config: legacy + "policy = 'custom policy'\n", want: "missing"},
		{name: "current only", version: "0.172.0", config: current, want: "recorded"},
		{name: "unused key has wrong type", version: "0.172.0", config: "extra_policy = true\n" + current, want: "recorded"},
		{name: "active key has wrong type", version: "0.172.0", config: legacy + "policy = true\n", want: "unknown"},
		{name: "failed version probe with saved rules", config: legacy + current, want: "version_detection_failed", browser: "unknown"},
		{name: "unsupported version with saved rules", version: "0.1.0", config: legacy + current, want: "local_unverified", browser: "unknown"},
		{name: "unknown version without saved rules", config: "policy = 'custom policy'\n", want: "unknown"},
		{name: "managed replaces local policy", version: "0.172.0", config: current, want: "managed", requirements: "requirements.toml", browser: "unknown"},
		{name: "invalid requirements preserve local evidence", config: current, want: "saved_requirements_unreadable", requirements: "malformed.toml", browser: "unknown"},
		{name: "unreadable requirements without local evidence", config: "policy = 'custom policy'\n", want: "requirements_unreadable", requirements: "malformed.toml", browser: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _ := currentCodexFixture(t)
			detectedCodexVersion = func(context.Context) string {
				t.Fatal("reading recorded permissions launched Codex")
				return ""
			}
			data := []byte("[auto_review]\n" + tc.config)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if tc.requirements != "" {
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), "requirements.toml"), readCodexFixture(t, tc.requirements), 0600); err != nil {
					t.Fatal(err)
				}
			}
			state := agentHookState{CodexPolicies: []nodeCodexPolicy{{ConfigPath: path, ExtraPolicy: "fixture authorization"}}}
			got := ""
			if tc.requirements == "" {
				got = doctorAutoCodexLocalPermission(data, path, state, tc.version)
			} else {
				// The requirements are in CODEX_HOME. The separate fixture home tests
				// that the diagnostic honors that profile instead of HOME/.codex.
				got = doctorAutoCodexReviewerPermission(t.Context(), os.Getenv("HOME"), state)
			}
			if got != "setup_agent_permissions_"+tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
			wantBrowser := tc.browser
			if wantBrowser == "" {
				wantBrowser = tc.want
			}
			checks := []string{got}
			if browser := doctorAutoBrowserChecks(checks); browser[0] != "setup_agent_permissions_"+wantBrowser || checks[0] != got {
				t.Fatalf("unexpected browser checks %v or changed local checks %v", browser, checks)
			}
		})
	}
}
