package cmd

import (
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/doomerlabs/doomer/internal/version"
	"github.com/doomerlabs/doomer/pkg/adversarylabs"
	"github.com/doomerlabs/doomer/pkg/sourcesnapshot"
)

const cbomSchema = "https://cyclonedx.org/schema/bom-1.6.schema.json"

type pqcCBOMSource struct {
	commit, kind       string
	files              map[string]bool
	filtered           bool
	excludedByIncludes int
}

func newPQCCBOMSource(s sourcesnapshot.ScanSnapshot, filtered bool) *pqcCBOMSource {
	source := &pqcCBOMSource{
		commit: s.Manifest.HeadRef, kind: "commit", filtered: filtered,
		files: make(map[string]bool, len(s.Manifest.Target)), excludedByIncludes: s.ExcludedByIncludes,
	}
	if s.Head == "WORKTREE" {
		source.kind = "worktree"
	}
	for _, entry := range s.Manifest.Target {
		source.files[entry.Path] = true
	}
	return source
}

type cbomProperty struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type cbomOccurrence struct {
	Location string `json:"location"`
	Line     int    `json:"line"`
}

type cbomEvidence struct {
	Occurrences []cbomOccurrence `json:"occurrences"`
}

type cbomCrypto struct {
	AssetType string `json:"assetType"`
}

type cbomComponent struct {
	Type       string         `json:"type"`
	Name       string         `json:"name"`
	Version    string         `json:"version,omitempty"`
	Crypto     *cbomCrypto    `json:"cryptoProperties,omitempty"`
	Evidence   *cbomEvidence  `json:"evidence,omitempty"`
	Properties []cbomProperty `json:"properties,omitempty"`
}

type cbomTools struct {
	Components []cbomComponent `json:"components"`
}

type cbomMetadata struct {
	Tools      cbomTools      `json:"tools"`
	Properties []cbomProperty `json:"properties"`
}

type cbomComposition struct {
	Aggregate string `json:"aggregate"`
}

type pqcCBOM struct {
	Schema       string            `json:"$schema"`
	Format       string            `json:"bomFormat"`
	SpecVersion  string            `json:"specVersion"`
	Version      int               `json:"version"`
	Metadata     cbomMetadata      `json:"metadata"`
	Components   []cbomComponent   `json:"components"`
	Compositions []cbomComposition `json:"compositions"`
}

func cbomProp(name, value string) cbomProperty {
	return cbomProperty{Name: "doomer:" + name, Value: value}
}

func cbomCount(name string, count int) cbomProperty {
	return cbomProp(name, strconv.Itoa(count))
}

func writePQCCBOM(out io.Writer, report scanReport, source pqcCBOMSource) error {
	screened, screeningComplete := 0, report.Status == "unchanged"
	assessment := "unavailable"
	if report.Screening != nil {
		screened = report.Screening.Files
		screeningComplete = report.Screening.Complete && screened == report.Files
		switch {
		case validatePQCDecisions(*report.Screening) == nil:
			assessment = "subq"
		case report.Status == "screened":
			assessment = "screen-only"
		}
	}

	components, leads := cbomInventory(report, source, assessment == "subq")
	properties := []cbomProperty{
		cbomProp("scan:scope", report.Scope),
		cbomProp("scan:category", "pqc"),
		cbomProp("scan:status", report.Status),
		cbomProp("scan:assessment", assessment),
		cbomProp("scan:screening-complete", strconv.FormatBool(screeningComplete)),
		cbomCount("scan:eligible-files", report.Files),
		cbomCount("scan:screened-files", screened),
		cbomProp("source:kind", source.kind),
		cbomProp("source:tree-sha256", report.TreeSHA),
		cbomProp("exclusions:policy", "Git-ignored untracked content, .doomerignore, unsupported file types, binary and oversized files, and SaaS PQC rule exclusions"),
		cbomProp("exclusions:path-filter-active", strconv.FormatBool(source.filtered)),
		cbomCount("exclusions:outside-include", source.excludedByIncludes),
	}
	if source.commit != "" {
		properties = append(properties, cbomProp("source:commit", source.commit))
	}
	counts := map[string]int{}
	for _, reason := range report.Skipped {
		category := "other"
		switch reason {
		case sourcesnapshot.SkipDoomerIgnore:
			category = "doomerignore"
		case sourcesnapshot.SkipGitIgnore:
			category = "git-ignore"
		case sourcesnapshot.SkipBinary:
			category = "binary"
		case sourcesnapshot.SkipSize:
			category = "oversized"
		}
		counts[category]++
	}
	for _, category := range slices.Sorted(maps.Keys(counts)) {
		properties = append(properties, cbomCount("exclusions:"+category, counts[category]))
	}
	properties = append(properties, leads...)
	bom := pqcCBOM{
		Schema: cbomSchema, Format: "CycloneDX", SpecVersion: "1.6", Version: 1,
		Metadata: cbomMetadata{
			Tools:      cbomTools{Components: []cbomComponent{{Type: "application", Name: "Doomer", Version: version.Version}}},
			Properties: properties,
		},
		Components: components,
		// A PQC rule scan inventories observed public-key signals. Even a
		// fully screened tree gives no completeness guarantee for all crypto.
		Compositions: []cbomComposition{{Aggregate: "incomplete"}},
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(bom)
}

type cbomAsset struct {
	name, usage string
}

type cbomAssetKey struct {
	cbomAsset
	outcome string
}

type cbomLeadKey struct {
	path, rule, signal string
	line               int
}

func cbomInventory(report scanReport, source pqcCBOMSource, assessed bool) ([]cbomComponent, []cbomProperty) {
	components := []cbomComponent{}
	if report.Screening == nil {
		return components, nil
	}

	groups := map[cbomLeadKey]string{}
	for _, explanation := range report.Explanations {
		lead := explanation.Lead
		groups[cbomLeadKey{lead.Path, lead.Rule, lead.Signal, lead.Line}] = explanation.Group
	}

	assets := map[cbomAssetKey]map[cbomOccurrence]bool{}
	unidentified := map[string]int{}
	locations := map[cbomProperty]bool{}
	for i, candidate := range report.Screening.Candidates {
		outcome := "unassessed"
		if assessed {
			outcome = report.Screening.Assessment.Decisions[i].Outcome
		}
		if outcome == "false_positive" {
			continue
		}
		occurrence, located := cbomLocation(source, candidate)
		asset := cbomAssetForSignal(candidate.Signal)
		if asset.name == "" {
			unidentified[outcome]++
			if located {
				locations[cbomProp("lead:"+outcome+":location", occurrence.Location+":"+strconv.Itoa(occurrence.Line))] = true
			}
			continue
		}
		group := groups[cbomLeadKey{candidate.Path, candidate.RuleID, candidate.Signal, candidate.Line}]
		if usage := cbomUsageForGroup(group); usage != "" {
			asset.usage = usage
		}
		if asset.usage == "" {
			asset.usage = "unknown"
		}
		key := cbomAssetKey{asset, outcome}
		if assets[key] == nil {
			assets[key] = map[cbomOccurrence]bool{}
		}
		if located {
			assets[key][occurrence] = true
		}
	}
	keys := slices.Collect(maps.Keys(assets))
	slices.SortFunc(keys, func(a, b cbomAssetKey) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.usage, b.usage), cmp.Compare(a.outcome, b.outcome))
	})
	for _, key := range keys {
		component := cbomComponent{
			Type: "cryptographic-asset", Name: key.name, Crypto: &cbomCrypto{AssetType: "algorithm"},
			Properties: []cbomProperty{cbomProp("crypto:assessment", key.outcome), cbomProp("crypto:usage", key.usage)},
		}
		if occurrences := slices.Collect(maps.Keys(assets[key])); len(occurrences) > 0 {
			slices.SortFunc(occurrences, func(a, b cbomOccurrence) int {
				return cmp.Or(cmp.Compare(a.Location, b.Location), cmp.Compare(a.Line, b.Line))
			})
			component.Evidence = &cbomEvidence{Occurrences: occurrences}
		}
		components = append(components, component)
	}

	var leads []cbomProperty
	for _, outcome := range slices.Sorted(maps.Keys(unidentified)) {
		leads = append(leads, cbomCount("lead:"+outcome+":unidentified", unidentified[outcome]))
	}
	anchors := slices.Collect(maps.Keys(locations))
	slices.SortFunc(anchors, func(a, b cbomProperty) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Value, b.Value))
	})
	return components, append(leads, anchors...)
}

func cbomLocation(source pqcCBOMSource, candidate adversarylabs.ScanCandidate) (cbomOccurrence, bool) {
	name := candidate.Path
	if candidate.Side != "head" || candidate.Line <= 0 || !source.files[name] ||
		!utf8.ValidString(name) || name == "." || path.Clean(name) != name || path.IsAbs(name) ||
		name == ".." || strings.HasPrefix(name, "../") || strings.Contains(name, "\\") ||
		strings.ContainsFunc(name, unicode.IsControl) {
		return cbomOccurrence{}, false
	}
	return cbomOccurrence{Location: name, Line: candidate.Line}, true
}

func cbomUsageForGroup(group string) string {
	switch group {
	case "jwt":
		return "JWT signatures"
	case "artifact_signatures":
		return "artifact signatures"
	case "other_signatures":
		return "signatures"
	case "tls":
		return "TLS"
	case "ssh":
		return "SSH"
	case "key_exchange":
		return "key establishment"
	case "encryption":
		return "public-key encryption or key wrapping"
	case "private_keys":
		return "private-key handling"
	default:
		return ""
	}
}

// Only fixed values leave the CBOM writer. SaaS matches can include arbitrary
// source text and are never copied into component names or properties.
func cbomAssetForSignal(signal string) cbomAsset {
	normalized := strings.ToLower(signal)
	switch normalized {
	case "rsa", "rsakey", "crypto/rsa", "evp_pkey_rsa", "withrsa":
		return cbomAsset{"RSA", ""}
	case "rsa_generate_key", "rsa_generate_key_ex", "genrsa":
		return cbomAsset{"RSA", "key generation"}
	case "rsa_sign", "rsa_verify":
		return cbomAsset{"RSA", "signatures"}
	case "rsa-oaep", "rsa-oaep-256":
		return cbomAsset{strings.ToUpper(normalized), "public-key encryption or key wrapping"}
	case "evp_pkey_rsa_pss", "withrsaandmgf1":
		return cbomAsset{"RSA-PSS", "signatures"}
	case "rs256", "rs384", "rs512", "ps256", "ps384", "ps512", "es256", "es256k", "es384", "es512":
		return cbomAsset{strings.ToUpper(normalized), "JOSE signatures"}
	case "ecdsa", "ecdsakey", "crypto/ecdsa", "withecdsa", "ecdsa::":
		return cbomAsset{"ECDSA", "signatures"}
	case "dsa", "withdsa", "evp_pkey_dsa":
		return cbomAsset{"DSA", "signatures"}
	case "eddsa":
		return cbomAsset{"EdDSA", "signatures"}
	case "ed25519", "ed25519_dalek", "evp_pkey_ed25519":
		return cbomAsset{"Ed25519", "signatures"}
	case "ed448", "evp_pkey_ed448":
		return cbomAsset{"Ed448", "signatures"}
	case "ssh-rsa":
		return cbomAsset{"RSA", "SSH signatures"}
	case "ssh-ed25519":
		return cbomAsset{"Ed25519", "SSH signatures"}
	case "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521":
		return cbomAsset{"ECDSA", "SSH signatures"}
	case "ecdh", "ecdh_compute_key", "crypto/ecdh", "createecdh":
		return cbomAsset{"ECDH", "key establishment"}
	case "ecdh.p256", "curvep256", "secp256r1":
		return cbomAsset{"P-256", "key establishment"}
	case "ecdh.p384", "curvep384", "secp384r1":
		return cbomAsset{"P-384", "key establishment"}
	case "ecdh.p521", "curvep521", "secp521r1":
		return cbomAsset{"P-521", "key establishment"}
	case "ecdh-es":
		return cbomAsset{"ECDH-ES", "JOSE key establishment"}
	case "diffiehellman", "dh_generate_key", "creatediffiehellman", "evp_pkey_dh":
		return cbomAsset{"Diffie-Hellman", "key establishment"}
	case "x25519", "x25519_dalek", "evp_pkey_x25519", "curve25519-sha256":
		return cbomAsset{"X25519", "key establishment"}
	case "x448", "evp_pkey_x448":
		return cbomAsset{"X448", "key establishment"}
	case "x25519mlkem768", "mlkem768x25519-sha256":
		return cbomAsset{"X25519MLKEM768", "hybrid key establishment"}
	case "secp256r1mlkem768":
		return cbomAsset{"SecP256r1MLKEM768", "hybrid key establishment"}
	case "secp384r1mlkem1024":
		return cbomAsset{"SecP384r1MLKEM1024", "hybrid key establishment"}
	case "sntrup761x25519-sha512", "sntrup761x25519-sha512@openssh.com":
		return cbomAsset{"sntrup761x25519-sha512", "SSH hybrid key establishment"}
	default:
		return cbomAsset{}
	}
}
