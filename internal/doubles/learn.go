package doubles

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Retain only fingerprints of issued values while recording. Source names
// are stable across runs but distinct for unrelated producers of "id".
type fingerprints map[[32]byte]string

func fingerprint(v string) [32]byte { return sha256.Sum256([]byte(v)) }

func transient(key string) bool {
	switch strings.ToLower(key) {
	case "state", "nonce", "request_id", "correlation_id":
		return true
	}
	return false
}
func identifier(key string) bool {
	key = strings.ToLower(key)
	return key == "id" || strings.HasSuffix(key, "_id") || key == "uuid" || strings.HasSuffix(key, "cursor")
}

var invalidName = regexp.MustCompile("[^a-zA-Z0-9_]")

func fieldName(key string) string {
	k := invalidName.ReplaceAllString(key, "_")
	if k == "" || k[0] >= '0' && k[0] <= '9' || k == "secret" {
		k = "field_" + k
	}
	if len(k) > 50 {
		k = k[:50]
	}
	return k
}
func rejectTemplate(v string) error {
	if strings.Contains(v, "{{") {
		return errors.New("literal template syntax in live traffic")
	}
	return nil
}

// Infer echoes within one exchange and links to previously issued handles.
// Never bind a raw secret for interpolation. Only synthetic issued values
// can appear in a later response in place of a sensitive field.
func (r *Recorder) learn(i Interaction, extraSecrets []string) (Interaction, fingerprints, error) {
	resp := i.Responses[0]
	outputs := map[string]bool{}
	generators := map[string]string{}
	secrets := map[string]bool{}
	for _, v := range extraSecrets {
		if v != "" {
			secrets[v] = true
		}
	}
	collect := transform(func(k, v string) (string, error) {
		if err := rejectTemplate(v); err != nil {
			return "", err
		}
		if v != "" {
			outputs[v] = true
			if sensitive.MatchString(k) || identifier(k) || r.generate[k] {
				if k != "token_type" || v != "Bearer" {
					generators[v] = k
				}
			}
		}
		return v, nil
	})
	if _, err := collect.response(resp, true); err != nil {
		return i, nil, err
	}
	for _, v := range i.Request.Headers {
		if err := rejectTemplate(v); err != nil {
			return i, nil, err
		}
	}
	// Collect sensitive inputs first so their aliases cannot become captures.
	mark := transform(func(k, v string) (string, error) {
		if v != "" && sensitive.MatchString(k) {
			secrets[v] = true
		}
		return v, rejectTemplate(v)
	})
	if _, err := mark.request(i.Request); err != nil {
		return i, nil, err
	}
	bound := map[string]string{}
	names := map[string]int{}
	unique := func(k string) string {
		name := fieldName(k)
		names[name]++
		if names[name] > 1 {
			return fmt.Sprintf("%s_%d", name, names[name])
		}
		return name
	}
	input := transform(func(k, v string) (string, error) {
		if v == "" && (sensitive.MatchString(k) || transient(k)) {
			return "", errors.New("empty sensitive field")
		}
		if name := r.issued[fingerprint(v)]; name != "" {
			bound[v] = name
			if strings.EqualFold(k, "code") {
				return placeholder("consume", name), nil
			}
			return placeholder("", name), nil
		}
		if secrets[v] {
			if k == "" {
				return "", errors.New("secret in path or unnamed field")
			}
			return "{{secret}}", nil
		}
		if k != "" && (transient(k) || len(v) >= 4 && outputs[v] && !sensitive.MatchString(k)) {
			if name := bound[v]; name != "" {
				return placeholder("", name), nil
			}
			name := unique(k)
			bound[v] = name
			return placeholder("capture", name), nil
		}
		return v, nil
	})
	req, err := input.request(i.Request)
	if err != nil {
		return i, nil, err
	}
	i.Request = req
	source := i.key()[:8]
	issued := fingerprints{}
	output := transform(func(k, v string) (string, error) {
		if k == "token_type" && v == "Bearer" {
			return v, nil
		}
		if v == "" {
			return v, nil
		}
		if name := bound[v]; name != "" {
			return placeholder("", name), nil
		}
		if secrets[v] {
			return "", errors.New("response echoes an unbound secret")
		}
		if field, ok := generators[v]; ok {
			name := unique(field) + "_" + source
			issued[fingerprint(v)] = name
			bound[v] = name
			return placeholder("generate", name), nil
		}
		return v, nil
	})
	result, err := output.response(resp, true)
	if err != nil {
		return i, nil, err
	}
	i.Responses = []Response{result}
	// Reject recognizable copies embedded in unstructured text, URLs or headers.
	// Bound the work even for deliberately large responses.
	for v, k := range generators {
		if sensitive.MatchString(k) {
			secrets[v] = true
		}
	}
	for v, k := range bound {
		if transient(k) {
			secrets[v] = true
		}
	}
	if err := checkRedaction(i, secrets); err != nil {
		return i, nil, err
	}
	if len(r.issued)+len(issued) > 100000 {
		return i, nil, errors.New("too many learned values; start a new recording")
	}
	return i, issued, nil
}

func checkRedaction(i Interaction, secrets map[string]bool) error {
	if len(secrets) == 0 {
		return nil
	}
	if len(secrets) > 128 {
		return errors.New("too many sensitive values")
	}
	data, err := json.Marshal(i)
	if err != nil {
		return err
	}
	for raw := range secrets {
		if len(raw) < 8 {
			continue
		}
		quoted, _ := json.Marshal(raw)
		if bytes.Contains(data, quoted[1:len(quoted)-1]) || bytes.Contains(data, []byte(url.QueryEscape(raw))) || bytes.Contains(data, []byte(url.PathEscape(raw))) {
			return errors.New("sensitive value embedded outside a supported template field")
		}
	}
	return nil
}

func parseForm(data []byte) (url.Values, error) {
	form, err := url.ParseQuery(string(data))
	if err != nil || len(form) == 0 {
		return nil, errors.New("expected nonempty URL-encoded form")
	}
	return form, nil
}
