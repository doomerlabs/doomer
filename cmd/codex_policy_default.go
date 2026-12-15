package cmd

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// SHA-256 of codex-rs/prompts/templates/guardian/policy.md in openai/codex,
// rust-v0.177.3 (also v0.169.0, v0.175.0 and v0.176.0). A profile cache
// supplies the bytes, never the authority to replace the reviewer's policy.
var codexDefaultPolicyDigest = "e6b0cf0a2e1c4cabc0a37ac2a0bc424ddd7c89e85d049e32d281a8db6e8d3ce6"

const codexDefaultMarker = "# doomer-review-default-sha256: "

func customCodexCatalog(data []byte) bool {
	var cfg struct {
		Catalog  any `toml:"model_catalog_json"`
		Profiles map[string]struct {
			Catalog any `toml:"model_catalog_json"`
		} `toml:"profiles"`
	}
	if toml.Unmarshal(data, &cfg) != nil || cfg.Catalog != nil {
		return true
	}
	for _, profile := range cfg.Profiles {
		if profile.Catalog != nil {
			return true
		}
	}
	return false
}

// Both CLI and desktop can use the same home. If the catalogs disagree,
// there is no safe way to select a default for the whole profile.
func verifiedCodexDefault(config, version string) string {
	var policy string
	current := false
	for _, name := range []string{"models_cache.json", "models_cache.codex_work_desktop.json"} {
		data, err := readDoctorCodexConfig(filepath.Join(filepath.Dir(config), name))
		if err != nil {
			return ""
		}
		if data == nil {
			continue
		}
		var catalog struct {
			Version string `json:"client_version"`
			Models  []struct {
				Slug     string `json:"slug"`
				Messages struct {
					Review struct {
						Policy string `json:"policy"`
					} `json:"auto_review"`
				} `json:"model_messages"`
			} `json:"models"`
		}
		if json.Unmarshal(data, &catalog) != nil || codexPolicyKey(catalog.Version) != codexPolicyCurrent {
			return ""
		}
		current = current || catalog.Version == version
		found := false
		for _, model := range catalog.Models {
			if model.Slug != "codex-auto-review" {
				continue
			}
			policy = model.Messages.Review.Policy
			if found || codexTemplateDigest(policy) != codexDefaultPolicyDigest {
				return ""
			}
			found = true
		}
		if !found {
			return ""
		}
	}
	if !current {
		return ""
	}
	return policy
}

// Return to Codex's evolving defaults only when the last Doomer scope is
// gone and the remaining text is exactly the copy we installed.
func writeRemainingCodexPolicy(data []byte, key, remaining string) ([]byte, error) {
	if key == codexPolicyCurrent {
		marker := codexDefaultMarker + codexDefaultPolicyDigest
		if !strings.Contains(remaining, "Doomer repository review authorization\n") && codexMarkerOffset(data, marker) >= 0 {
			data = removeCodexMarker(data, marker)
			if codexTemplateDigest(remaining) == codexDefaultPolicyDigest {
				remaining = ""
			}
		}
	}
	return editCodexAutoReviewString(data, key, remaining, remaining == "")
}
