package cmd

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// Remove only full, recognized blocks tied to credential stores recorded by this
// manager. No account request is needed, and other installation scopes survive.
func stripNodeCodexPolicies(policy string, state agentHookState, preserve []string) string {
	const heading = "Doomer repository review authorization\n"
	for offset := 0; offset < len(policy); {
		at := strings.Index(policy[offset:], heading)
		if at < 0 {
			break
		}
		at += offset
		lines := strings.SplitN(policy[at:], "\n", 4)
		if len(lines) < 4 {
			break
		}
		var scope struct {
			CredentialDirectory string `json:"credential_directory"`
			Account             string `json:"account"`
			Repository          string `json:"repository"`
			Service             string `json:"service"`
			Profile             string `json:"profile"`
			Agent               string `json:"agent"`
			AllRepositories     bool   `json:"all_repositories"`
		}
		if json.Unmarshal([]byte(lines[2]), &scope) == nil && scope.CredentialDirectory != "" &&
			state.CredentialDirs[scope.Service] == scope.CredentialDirectory && (scope.Agent == "codex" || scope.Agent == "") && !containsString(preserve, scope.Service) {
			consent := managedConsentEvidence{CredentialDirectory: scope.CredentialDirectory, Account: scope.Account, Repository: scope.Repository, Service: scope.Service, Profile: scope.Profile, Agent: scope.Agent, AllRepositories: scope.AllRepositories}
			removed := false
			for _, explicit := range []bool{true, false} {
				block := codexReviewPolicyText(consent, explicit).ExtraPolicy
				if n := recognizedCodexPolicyLength(policy[at:], block); n != 0 {
					policy = policy[:at] + policy[at+n:]
					removed = true
					break
				}
			}
			if removed {
				offset = at
				continue
			}
		}
		offset = at + len(heading)
	}
	return policy
}

func containsString(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func removeNodeCodexPolicies(c *cobra.Command, state agentHookState, preserve []string) error {
	path, err := codexConfigPath()
	if err != nil {
		return err
	}
	changed, preserved := false, false
	err = updateCodexConfig(path, func(data []byte) ([]byte, error) {
		out := data
		for _, key := range []string{codexPolicyLegacy, codexPolicyCurrent} {
			policy, err := codexAutoReviewString(out, key)
			if err != nil {
				return nil, fmt.Errorf("repair or manually remove Doomer policy from %s", path)
			}
			stripped := stripNodeCodexPolicies(policy, state, preserve)
			for _, saved := range state.CodexPolicies {
				if saved.ConfigPath == path && saved.ExtraPolicy != "" {
					owned := agentHookState{CredentialDirs: state.CredentialDirs}
					recognized := stripNodeCodexPolicies(saved.ExtraPolicy, owned, preserve)
					if recognized == "" || (len(preserve) == 0 && strings.HasPrefix(saved.ExtraPolicy, "Doomer repository review authorization\n")) {
						stripped = strings.ReplaceAll(stripped, saved.ExtraPolicy, "")
					}
				}
			}
			preserved = preserved || strings.Contains(stripped, "Doomer repository review authorization\n")
			if stripped != policy {
				out, err = editCodexAutoReviewString(out, key, stripped, stripped == "")
				if err != nil {
					return nil, err
				}
				changed = true
			}
		}
		return out, nil
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(c.OutOrStdout()).Encode(map[string]any{"removed": true, "changed": changed, "config_path": path, "preserved_policy": preserved})
}
