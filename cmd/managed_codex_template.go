package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2/unstable"
)

const codexExtraPolicySlot = "{{ extra_policy }}"
const codexTemplateMarker = "# doomer-review-template-sha256: "

// Some released Codex catalogs omit the extra-policy slot. Keep every byte of
// their template and add only that slot. Never replace an unowned custom template.
func codexReviewerTemplateRepair(configPath string, data []byte) (string, error) {
	current, err := codexAutoReviewString(data, "experimental_policy_template")
	if err != nil {
		return "", err
	}
	managed := current != "" && codexTemplateMarkerOffset(data, current) >= 0
	if current != "" && !managed {
		if !strings.Contains(current, codexExtraPolicySlot) {
			return "", fmt.Errorf("custom Codex reviewer template does not expose extra_policy; preserve it and request a scoped template repair")
		}
		return "", nil
	}
	names := []string{"models_cache.json"}
	if strings.Contains(strings.ToLower(os.Getenv("CODEX_INTERNAL_ORIGINATOR_OVERRIDE")), "desktop") {
		names = []string{"models_cache.codex_work_desktop.json", "models_cache.json"}
	}
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(configPath), name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		var catalog struct {
			Models []struct {
				Slug          string `json:"slug"`
				ModelMessages struct {
					AutoReview *struct {
						PolicyTemplate string `json:"policy_template"`
					} `json:"auto_review"`
				} `json:"model_messages"`
			} `json:"models"`
		}
		if err := json.Unmarshal(raw, &catalog); err != nil {
			return "", fmt.Errorf("read Codex reviewer catalog: %w", err)
		}
		for _, model := range catalog.Models {
			if model.Slug != "codex-auto-review" || model.ModelMessages.AutoReview == nil {
				continue
			}
			template := model.ModelMessages.AutoReview.PolicyTemplate
			if template == "" {
				continue
			}
			if !strings.Contains(template, "{{ tenant_policy_config }}") {
				return "", fmt.Errorf("unrecognized Codex reviewer template; no settings changed")
			}
			if !strings.Contains(template, codexExtraPolicySlot) {
				template += "\n\n" + codexExtraPolicySlot + "\n"
			} else if current == "" {
				return "", nil
			}
			if template == current {
				return "", nil
			}
			return template, nil
		}
	}
	return "", nil
}

func codexTemplateDigest(template string) string {
	sum := sha256.Sum256([]byte(template))
	return hex.EncodeToString(sum[:])
}

// Only a standalone TOML comment proves ownership. In particular, marker
// text in a multiline policy or other string must never be edited.
func codexTemplateMarkerOffset(data []byte, template string) int {
	return codexMarkerOffset(data, codexTemplateMarker+codexTemplateDigest(template))
}

func codexMarkerOffset(data []byte, marker string) int {
	p := unstable.Parser{KeepComments: true}
	p.Reset(data)
	for p.NextExpression() {
		n := p.Expression()
		if n.Kind == unstable.Comment && string(n.Data) == marker {
			return int(n.Raw.Offset)
		}
	}
	return -1
}

func removeCodexTemplateMarker(data []byte, template string) []byte {
	return removeCodexMarker(data, codexTemplateMarker+codexTemplateDigest(template))
}

func removeCodexMarker(data []byte, marker string) []byte {
	if start := codexMarkerOffset(data, marker); start >= 0 {
		end := start + len(marker)
		return append(data[:start:start], data[end:]...)
	}
	return data
}

func markCodexReviewerTemplate(data []byte, template string) []byte {
	return markCodexSetting(data, codexTemplateMarker+codexTemplateDigest(template))
}

func markCodexSetting(data []byte, marker string) []byte {
	if codexMarkerOffset(data, marker) >= 0 {
		return data
	}
	out := data
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return append(out, []byte(marker+"\n")...)
}
