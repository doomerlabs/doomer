package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/doomerlabs/doomer/internal/livewatch"
	"github.com/pelletier/go-toml/v2"
)

const (
	codexPolicyLegacy   = "extra_policy"
	codexPolicyCurrent  = "policy"
	codexPolicyTemplate = "experimental_policy_template"
)

var codexVersionPattern = regexp.MustCompile(`^codex-cli (0\.[0-9]+\.[0-9]+(?:[-+][a-zA-Z0-9.+-]+)?)$`)

var detectedCodexVersion = readCodexCLIVersion

func readCodexCLIVersion(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var output bytes.Buffer
	cmd := exec.CommandContext(ctx, "codex", "--version")
	cmd.Stdout = &output
	if cmd.Run() == nil {
		if match := codexVersionPattern.FindStringSubmatch(strings.TrimSpace(output.String())); match != nil {
			return match[1]
		}
	}
	return ""
}

// The pinned 0.167.x and 0.168.0 releases accept supplemental instructions.
// Starting with 0.169.0 the local supplemental keys disappeared. The local
// policy replaces the catalog policy, inside Codex's fixed developer prompt.
func codexPolicyKey(version string) string {
	release, suffix, _ := strings.Cut(version, "-")
	if suffix != "" && version != "0.167.0-alpha.3.2" {
		return ""
	}
	parts := strings.Split(release, ".")
	if len(parts) != 3 {
		return ""
	}
	minor, _ := strconv.Atoi(parts[1])
	switch {
	case minor >= 165 && minor <= 168:
		return codexPolicyLegacy
	case minor >= 169 && minor <= 174:
		return codexPolicyCurrent
	default:
		return ""
	}
}

// These are local indicators. Cloud, MDM and session settings can still affect
// the running reviewer and require confirmation in the affected Codex session.
func codexManagedPolicy(profile string) (string, error) {
	if runtime.GOOS == "darwin" {
		home, _ := os.UserHomeDir()
		for _, root := range []string{"/Library/Managed Preferences", filepath.Join("/Library/Managed Preferences", filepath.Base(home))} {
			path := filepath.Join(root, "com.openai.codex.plist")
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				return path, nil
			}
		}
	}
	for _, pattern := range []string{"cloud-config-bundle-cache.json", "managed-config-*.json"} {
		paths, _ := filepath.Glob(filepath.Join(profile, pattern))
		for _, path := range paths {
			data, err := readDoctorCodexConfig(path)
			if err != nil || bytes.Contains(data, []byte("guardian_policy_config")) {
				return path, nil
			}
		}
	}
	paths := []string{
		filepath.Join(profile, "requirements.toml"),
		"/etc/codex/requirements.toml",
		"/etc/codex/managed_config.toml",
	}
	if runtime.GOOS == "windows" && os.Getenv("ProgramData") != "" {
		paths = append(paths, filepath.Join(os.Getenv("ProgramData"), "OpenAI", "Codex", "requirements.toml"))
	}
	for _, path := range paths {
		data, err := readDoctorCodexConfig(path)
		if err != nil {
			return "", fmt.Errorf("ask your Codex administrator to check requirements in %s", path)
		}
		var settings map[string]any
		if err := toml.Unmarshal(data, &settings); err != nil {
			return "", fmt.Errorf("ask your Codex administrator to repair malformed requirements in %s", path)
		}
		if raw := settings["guardian_policy_config"]; raw != nil {
			value, ok := raw.(string)
			if !ok || strings.TrimSpace(value) != "" {
				return path, nil
			}
		}
	}
	return "", nil
}

func inspectCurrentCodexPolicy(p *codexReviewPolicy, data []byte, consent managedConsentEvidence) *codexReviewPolicy {
	block := func(action string) *codexReviewPolicy {
		p.State, p.Action = "blocked", action
		return p
	}
	if p.PolicyKey == "" {
		return block("Put the supported Codex CLI for this profile on PATH, then run the installer again to verify its policy setting.")
	}
	policy, policyErr := codexAutoReviewString(data, codexPolicyCurrent)
	legacy, legacyErr := codexAutoReviewString(data, codexPolicyLegacy)
	template, templateErr := codexAutoReviewString(data, codexPolicyTemplate)
	p.configData = []byte(legacy) // Preserve earlier explicit decisions.
	if policyErr != nil || legacyErr != nil || templateErr != nil {
		return block("Repair malformed or mistyped Auto-review settings in " + p.ConfigPath + " and rerun the installer.")
	}
	if path, err := codexManagedPolicy(filepath.Dir(p.ConfigPath)); err != nil {
		return block(err.Error())
	} else if path != "" {
		return block("Ask your Codex administrator to review the scoped Doomer authorization in the managed guardian_policy_config at " + path + ".")
	}
	if override := codexPolicyOverride(p.ConfigPath); override != "" {
		return block("Check the policy source in Codex /debug-config. Reconcile the Auto-review override in " + override + " before updating this profile.")
	}
	ownedTemplate := template != "" && bytes.Contains(data, []byte(codexTemplateMarker+codexTemplateDigest(template)+"\n"))
	if template != "" && !ownedTemplate {
		return block("Ask the owner of experimental_policy_template in " + p.ConfigPath + " to reconcile the custom instructions with the active full Auto-review policy.")
	}

	// Existing known Doomer text cannot count as a security baseline.
	base := stripNodeCodexPolicies(policy, agentHookState{CredentialDirs: map[string]string{consent.Service: consent.CredentialDirectory}}, nil)
	base = stripSupersededCodexPolicy(base, consent, true, "")
	if strings.TrimSpace(base) == "" || strings.HasPrefix(strings.TrimSpace(base), "Doomer repository review authorization\n") {
		return block("Provide the full effective Auto-review policy for this Codex release in auto_review.policy in " + p.ConfigPath + ", or ask your Codex administrator to configure the scoped authorization.")
	}
	executable, err := os.Executable()
	if err != nil || !filepath.IsAbs(executable) {
		return block("Run the Doomer installer with its verified native executable.")
	}
	p.ExtraPolicy = codexCurrentPolicyText(p.ExtraPolicy, executable, p.ConfigPath)
	remaining := stripSupersededCodexPolicy(legacy, consent, true, "")
	merged := appendCodexPolicy(stripSupersededCodexPolicy(policy, consent, true, p.ExtraPolicy), p.ExtraPolicy)
	out := data
	if merged != policy {
		out, err = patchCodexAutoReviewString(out, codexPolicyCurrent, merged)
	}
	if err == nil && remaining != legacy {
		out, err = editCodexAutoReviewString(out, codexPolicyLegacy, remaining, remaining == "")
	}
	if err == nil && ownedTemplate {
		out, err = editCodexAutoReviewString(out, codexPolicyTemplate, "", true)
	}
	if err != nil {
		return block("Use explicit Auto-review string settings in " + p.ConfigPath + " and rerun the installer.")
	}
	p.Changes[0] = "Append the scope shown to the existing full auto_review.policy in this profile. Preserve existing policy instructions and unrelated settings, and back up config.toml. Use Codex /debug-config to confirm this is the effective policy source and no managed Guardian policy overrides it before approving."
	if remaining != legacy {
		p.Changes = append(p.Changes, "Remove recognized legacy Doomer authorization for this scope from auto_review.extra_policy.")
	}
	if ownedTemplate {
		p.Changes = append(p.Changes, "Remove the legacy Doomer-owned experimental_policy_template override.")
	}
	p.updatedConfig = out
	p.State = "missing"
	if bytes.Equal(data, out) {
		p.State = "configured"
	} else if remaining != legacy || ownedTemplate || strings.Contains(policy, "Doomer repository review authorization\n") {
		p.State = "migration_required"
	}
	return p
}

// A named or checkout configuration can shadow the home policy. The installer
// has no session flags from which to infer which override the user selected.
func codexPolicyOverride(config string) string {
	paths, _ := filepath.Glob(filepath.Join(filepath.Dir(config), "*.config.toml"))
	if directory, err := os.Getwd(); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		root, _ := livewatch.Root(ctx, directory)
		cancel()
		for {
			path := filepath.Join(directory, ".codex", "config.toml")
			if path != config {
				paths = append(paths, path)
			}
			parent := filepath.Dir(directory)
			if parent == directory || directory == root || root == "" {
				break
			}
			directory = parent
		}
	}
	for _, path := range paths {
		data, err := readDoctorCodexConfig(path)
		if err != nil {
			return path
		}
		for _, key := range []string{codexPolicyCurrent, codexPolicyLegacy, codexPolicyTemplate} {
			value, err := codexAutoReviewString(data, key)
			if err != nil || value != "" {
				return path
			}
		}
	}
	return ""
}
