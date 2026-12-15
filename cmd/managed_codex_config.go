package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/doomerlabs/doomer/internal/publock"
	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

type codexPolicyStatus struct {
	Action        string `json:"action"`
	ConfigPath    string `json:"config_path"`
	State         string `json:"state"`
	Activation    string `json:"activation"`
	Error         string `json:"error,omitempty"`
	Decision      string `json:"decision,omitempty"`
	DecisionError string `json:"decision_error,omitempty"`
}

func codexConfigPath() (string, error) {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		home = filepath.Join(userHome, ".codex")
	}
	return filepath.Abs(filepath.Join(home, "config.toml"))
}

func readCodexConfig(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	return data, err
}

func codexExtraPolicy(data []byte) (string, error) {
	var config struct {
		AutoReview struct {
			ExtraPolicy string `toml:"extra_policy"`
		} `toml:"auto_review"`
	}
	if err := toml.Unmarshal(data, &config); err != nil {
		return "", err
	}
	return config.AutoReview.ExtraPolicy, nil
}

func codexAutoReviewString(data []byte, key string) (string, error) {
	var config map[string]any
	if err := toml.Unmarshal(data, &config); err != nil {
		return "", err
	}
	section, ok := config["auto_review"].(map[string]any)
	if _, exists := config["auto_review"]; exists && !ok {
		return "", fmt.Errorf("Codex auto_review must be a table")
	}
	raw, exists := section[key]
	if !exists {
		return "", nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("Codex auto_review.%s must be a string", key)
	}
	return value, nil
}

func inspectCodexReviewPolicy(consent managedConsentEvidence) (*codexReviewPolicy, []byte, error) {
	p := proposedCodexReviewPolicy(consent)
	path, err := codexConfigPath()
	if err != nil {
		return nil, nil, err
	}
	p.ConfigPath = path
	data, err := readDoctorCodexConfig(path)
	if err != nil {
		return nil, nil, err
	}
	p.originalConfig = data
	p.CodexVersion = detectedCodexVersion(context.Background())
	p.PolicyKey = codexPolicyKey(p.CodexVersion)
	if p.PolicyKey != codexPolicyLegacy {
		return inspectCurrentCodexPolicy(p, data, consent), data, nil
	}
	policy, err := codexExtraPolicy(data)
	if err != nil {
		return nil, nil, fmt.Errorf("read Codex reviewer policy: %w", err)
	}
	p.configData = []byte(policy)
	p.State = "missing"
	if strings.Contains(policy, p.ExtraPolicy) {
		p.State = "configured"
		if mergeCodexExtraPolicy(policy, consent) != policy {
			p.State = "migration_required"
		}
	} else if strings.Contains(policy, "Doomer repository review authorization\n") {
		p.State = "migration_required"
	}
	if repair, err := codexReviewerTemplateRepair(path, data); err != nil {
		return nil, nil, err
	} else if repair != "" {
		if p.State == "configured" {
			p.State = "migration_required"
		}
		p.Changes = append(p.Changes, "Repair the Codex reviewer template's missing extra-policy slot, preserving its existing instructions and security policy. Track the compatibility override so later template changes are detected.")
	}
	return p, data, nil
}

// Only replace complete, recognized policies for this same integration. Unknown
// edits, other accounts and other services remain byte-for-byte intact.
func stripSupersededCodexPolicy(existing string, consent managedConsentEvidence, migrating bool, keep string) string {
	const heading = "Doomer repository review authorization\n"
	for offset := 0; offset < len(existing); {
		i := strings.Index(existing[offset:], heading)
		if i < 0 {
			break
		}
		i += offset
		if keep != "" && strings.HasPrefix(existing[i:], keep) {
			offset = i + len(keep)
			continue
		}
		lines := strings.SplitN(existing[i:], "\n", 4)
		if len(lines) < 4 {
			break
		}
		var old struct {
			Account, Repository, Service, Profile, Agent string
			CredentialDirectory                          string `json:"credential_directory,omitempty"`
			AllRepositories                              bool   `json:"all_repositories"`
		}
		if err := json.Unmarshal([]byte(lines[2]), &old); err == nil && old.Account == consent.Account && old.Service == consent.Service && old.Profile == consent.Profile && (old.CredentialDirectory == consent.CredentialDirectory || migrating && old.CredentialDirectory == "") &&
			((old.AllRepositories == consent.AllRepositories && old.Repository == consent.Repository && (old.Agent == consent.Agent || migrating && old.Agent == "") && (migrating || strings.HasPrefix(existing[i:], codexReviewPolicyText(consent, false).ExtraPolicy))) ||
				(consent.AllRepositories && !old.AllRepositories && old.Repository != "" && (old.Agent == "" || old.Agent == consent.Agent)) ||
				(!consent.AllRepositories && old.AllRepositories && old.Agent == "codex")) {
			oldConsent := managedConsentEvidence{CredentialDirectory: old.CredentialDirectory, Account: old.Account, Repository: old.Repository, Service: old.Service, Profile: old.Profile, Agent: old.Agent, AllRepositories: old.AllRepositories}
			legacy := proposedCodexReviewPolicy(oldConsent).ExtraPolicy
			if recognizedCodexPolicyLength(existing[i:], legacy) == 0 {
				legacy = codexReviewPolicyText(oldConsent, false).ExtraPolicy
			}
			if n := recognizedCodexPolicyLength(existing[i:], legacy); n != 0 {
				existing = existing[:i] + existing[i+n:]
				offset = i
				continue
			}
		}
		offset = i + len(heading)
	}
	return existing
}

func mergeCodexExtraPolicy(existing string, consent managedConsentEvidence) string {
	return appendCodexPolicy(stripSupersededCodexPolicy(existing, consent, false, ""), proposedCodexReviewPolicy(consent).ExtraPolicy)
}

func appendCodexPolicy(existing, p string) string {
	if strings.Contains(existing, p) {
		return existing
	}
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		existing += "\n"
	}
	return existing + p
}

// Patch only the string token, keeping comments, formatting and other settings.
// Unusual table encodings are rejected instead of rewriting the whole config.
func patchCodexExtraPolicy(data []byte, policy string) ([]byte, error) {
	return patchCodexAutoReviewString(data, "extra_policy", policy)
}

func patchCodexAutoReviewString(data []byte, keyName, policy string) ([]byte, error) {
	return editCodexAutoReviewString(data, keyName, policy, false)
}

func editCodexAutoReviewString(data []byte, keyName, policy string, remove bool) ([]byte, error) {
	encoded, err := toml.Marshal(map[string]string{keyName: policy})
	if err != nil {
		return nil, err
	}
	value := bytes.TrimSpace(bytes.SplitN(encoded, []byte("="), 2)[1])
	var parser unstable.Parser
	parser.Reset(data)
	var table []string
	insert := -1
	for parser.NextExpression() {
		n := parser.Expression()
		if n.Kind != unstable.Table && n.Kind != unstable.ArrayTable && n.Kind != unstable.KeyValue {
			continue
		}
		var key []string
		keyStart := -1
		it := n.Key()
		for it.Next() {
			if keyStart < 0 {
				keyStart = int(it.Node().Raw.Offset)
			}
			key = append(key, string(it.Node().Data))
		}
		if n.Kind == unstable.Table || n.Kind == unstable.ArrayTable {
			table = key
			if n.Kind == unstable.Table && len(key) == 1 && key[0] == "auto_review" {
				pos := int(n.Child().Raw.Offset)
				end := bytes.IndexByte(data[pos:], '\n')
				insert = len(data)
				if end >= 0 {
					insert = pos + end + 1
				}
			}
			continue
		}
		full := append(append([]string{}, table...), key...)
		if len(full) == 2 && full[0] == "auto_review" && full[1] == keyName {
			v := n.Value()
			if v.Kind != unstable.String {
				return nil, fmt.Errorf("Codex auto_review.%s must be a string", keyName)
			}
			start, end := int(v.Raw.Offset), int(v.Raw.Offset+v.Raw.Length)
			if remove {
				start = keyStart
				value = nil
			}
			out := append(append(append([]byte{}, data[:start]...), value...), data[end:]...)
			if got, err := codexAutoReviewString(out, keyName); err != nil || got != policy {
				return nil, fmt.Errorf("unsupported Codex config layout; edit auto_review.%s in the active config", keyName)
			}
			return out, nil
		}
	}
	if err := parser.Error(); err != nil {
		return nil, err
	}
	if remove {
		return nil, fmt.Errorf("unsupported Codex config layout; edit auto_review.%s in the active config", keyName)
	}
	var out []byte
	if insert >= 0 {
		out = append(out, data[:insert]...)
		if len(out) > 0 && out[len(out)-1] != '\n' {
			out = append(out, '\n')
		}
		out = append(out, encoded...)
		out = append(out, data[insert:]...)
	} else {
		out = append(out, data...)
		out = append(out, []byte("\n[auto_review]\n")...)
		out = append(out, encoded...)
	}
	if got, err := codexAutoReviewString(out, keyName); err != nil || got != policy {
		return nil, fmt.Errorf("unsupported Codex config layout; no settings changed")
	}
	return out, nil
}

func installCodexReviewPolicy(consent managedConsentEvidence) error {
	path, err := codexConfigPath()
	if err != nil {
		return err
	}
	return updateCodexConfig(path, func(data []byte) ([]byte, error) {
		return codexReviewPolicyConfig(path, data, consent)
	})
}

func applyReviewedCodexPolicy(ctx context.Context, proposal *codexReviewPolicy, consent managedConsentEvidence) error {
	return updateCodexConfig(proposal.ConfigPath, func(data []byte) ([]byte, error) {
		if !bytes.Equal(data, proposal.originalConfig) || detectedCodexVersion(ctx) != proposal.CodexVersion {
			return nil, fmt.Errorf("Codex version or config changed; review the new proposal")
		}
		out, err := codexReviewPolicyConfig(proposal.ConfigPath, data, consent)
		if err == nil && proposal.PolicyKey == codexPolicyCurrent && !bytes.Equal(out, proposal.updatedConfig) {
			return nil, fmt.Errorf("Codex policy changed; review the new proposal")
		}
		return out, err
	})
}

func codexReviewPolicyConfig(path string, data []byte, consent managedConsentEvidence) ([]byte, error) {
	version := detectedCodexVersion(context.Background())
	key := codexPolicyKey(version)
	if key != codexPolicyLegacy {
		p := proposedCodexReviewPolicy(consent)
		p.ConfigPath, p.PolicyKey, p.CodexVersion = path, key, version
		p = inspectCurrentCodexPolicy(p, data, consent)
		if p.State == "blocked" {
			return nil, fmt.Errorf("%s", p.Action)
		}
		return p.updatedConfig, nil
	}
	policy, err := codexExtraPolicy(data)
	if err != nil {
		return nil, err
	}
	merged := mergeCodexExtraPolicy(policy, consent)
	out, err := patchCodexExtraPolicy(data, merged)
	if err != nil {
		return nil, err
	}
	if repair, err := codexReviewerTemplateRepair(path, data); err != nil {
		return nil, err
	} else if repair != "" {
		if current, _ := codexAutoReviewString(data, codexPolicyTemplate); current != "" {
			out = removeCodexTemplateMarker(out, current)
		}
		out, err = patchCodexAutoReviewString(out, "experimental_policy_template", repair)
		if err != nil {
			return nil, err
		}
		out = markCodexReviewerTemplate(out, repair)
	}
	return out, nil
}

func updateCodexConfig(path string, update func([]byte) ([]byte, error)) error {
	lock, err := publock.Acquire(filepath.Dir(path), "doomer-codex-policy")
	if err != nil {
		return err
	}
	defer lock.Close()
	data, err := readDoctorCodexConfig(path)
	if err != nil {
		return err
	}
	out, err := update(data)
	if err != nil {
		return err
	}
	if bytes.Equal(out, data) {
		return nil
	}
	mode := os.FileMode(0600)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Codex config must be a regular file")
		}
		mode = info.Mode().Perm()
		if err := os.WriteFile(path+".before-doomer-"+time.Now().UTC().Format("20060102T150405.000000000"), data, 0600); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".doomer-policy-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(out); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	current, err := readCodexConfig(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, current) {
		return fmt.Errorf("Codex config changed during migration; retry")
	}
	return os.Rename(f.Name(), path)
}
