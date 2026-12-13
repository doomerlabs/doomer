package doubles

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// A template occupies a single decoded value. No expression language, raw
// string interpolation, file access or evaluation of client-provided values.
var variable = regexp.MustCompile(`^\{\{(?:(capture|generate|consume)\.)?([a-zA-Z_][a-zA-Z0-9_]{0,95})\}\}$`)

func expression(value string) (op, name string) {
	if value == "{{secret}}" {
		return "secret", ""
	}
	m := variable.FindStringSubmatch(value)
	if m == nil {
		return "literal", ""
	}
	if m[1] == "" {
		return "ref", m[2]
	}
	return m[1], m[2]
}
func placeholder(op, name string) string {
	if op != "" {
		op += "."
	}
	return "{{" + op + name + "}}"
}

type transform func(key, value string) (string, error)

func (f transform) params(values url.Values) (url.Values, error) {
	if values == nil {
		return nil, nil
	}
	out := url.Values{}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if len(values[key]) == 0 {
			return nil, errors.New("empty parameter list")
		}
		for _, v := range values[key] {
			next, err := f(key, v)
			if err != nil {
				return nil, err
			}
			out.Add(key, next)
		}
	}
	return out, nil
}

func (f transform) query(raw string, readable bool) (string, error) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "", errors.New("invalid query")
	}
	q, err = f.params(q)
	if err != nil {
		return "", err
	}
	result := q.Encode()
	if readable {
		result = strings.NewReplacer("%7B%7B", "{{", "%7D%7D", "}}").Replace(result)
	}
	return result, nil
}

func (f transform) json(body json.RawMessage) (json.RawMessage, error) {
	if body == nil {
		return nil, nil
	}
	if !json.Valid(body) {
		return nil, errors.New("invalid JSON")
	}
	var visit func(string, any) (any, error)
	visit = func(key string, current any) (any, error) {
		switch v := current.(type) {
		case string:
			return f(key, v)
		case map[string]any:
			if sensitive.MatchString(key) {
				return nil, errors.New("nested sensitive field refused")
			}
			keys := make([]string, 0, len(v))
			for k := range v {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				child, err := visit(k, v[k])
				if err != nil {
					return nil, err
				}
				v[k] = child
			}
		case []any:
			for i, x := range v {
				child, err := visit(key, x)
				if err != nil {
					return nil, err
				}
				v[i] = child
			}
		default:
			if sensitive.MatchString(key) {
				return nil, errors.New("unsupported sensitive value")
			}
		}
		return current, nil
	}
	v, err := visit("", tree(body))
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// The original body and maps are never modified. A loaded interaction is
// shared by all callers and rendered separately for each response.
func (f transform) request(r Request) (Request, error) {
	var err error
	parts := strings.Split(r.Path, "/")
	for i, p := range parts {
		if p == "" {
			continue
		}
		v, err := url.PathUnescape(p)
		if err != nil {
			return r, err
		}
		next, err := f("", v)
		if err != nil {
			return r, err
		}
		if next != v {
			parts[i] = next
		}
	}
	r.Path = strings.Join(parts, "/")
	if r.Query, err = f.query(r.Query, true); err != nil {
		return r, err
	}
	if r.Form, err = f.params(r.Form); err != nil {
		return r, err
	}
	if r.Body, err = f.json(r.Body); err != nil {
		return r, err
	}
	if r.Bearer != "" {
		r.Bearer, err = f("authorization", r.Bearer)
	}
	return r, err
}

func (f transform) response(r Response, readable bool) (Response, error) {
	var err error
	if r.Redirect != "" {
		base, query, _ := strings.Cut(r.Redirect, "?")
		q, err := f.query(query, readable)
		if err != nil {
			return r, err
		}
		r.Redirect = base
		if q != "" {
			r.Redirect += "?" + q
		}
	}
	r.Body, err = f.json(r.Body)
	return r, err
}

func (i Interaction) validateTemplates() error {
	inputs := map[string]bool{}
	var generated, references map[string]bool
	check := func(response bool) transform {
		return func(key, v string) (string, error) {
			op, name := expression(v)
			if i.Dynamic && strings.Contains(v, "{{") && op == "literal" {
				return "", errors.New("expected a whole-value template")
			}
			if !i.Dynamic {
				op, name = "literal", ""
			}
			if name != "" {
				if !response {
					inputs[name] = true
				} else if op == "generate" {
					if generated[name] || inputs[name] {
						return "", errors.New("duplicate template definition")
					}
					generated[name] = true
				} else {
					references[name] = true
				}
			}
			if response && slices.Contains([]string{"capture", "consume", "secret"}, op) || !response && op == "generate" {
				return "", fmt.Errorf("invalid %s template here", op)
			}
			if name == "secret" {
				return "", errors.New("reserved variable name")
			}
			if sensitive.MatchString(key) || i.Dynamic && !response && transient(key) {
				// token_type is protocol metadata, never an actual credential.
				if i.Dynamic && key == "token_type" && v == "Bearer" {
					return v, nil
				}
				if op == "literal" || (op == "capture" && !transient(key)) {
					return "", errors.New("sensitive literal refused")
				}
			}
			return v, nil
		}
	}
	if _, err := check(false).request(i.Request); err != nil {
		return err
	}
	for _, resp := range i.Responses {
		generated, references = map[string]bool{}, map[string]bool{}
		if resp.Redirect != "" {
			if resp.Status < 300 || resp.Status >= 400 || strings.Contains(strings.SplitN(resp.Redirect, "?", 2)[0], "{{") {
				return errors.New("invalid redirect")
			}
			if _, err := i.routes().localRedirect(resp.Redirect, 4101); err != nil {
				return err
			}
		}
		if _, err := check(true).response(resp, true); err != nil {
			return err
		}
		for name := range references {
			if !inputs[name] && !generated[name] {
				return fmt.Errorf("unbound response variable %s", name)
			}
		}
	}
	return nil
}

// Cross-file references are checked only after parsing the complete bundle.
// An override may intentionally disable a producer (for example a 503).
func validateReferences(entries []Entry) error {
	producers := map[string]bool{}
	needed := map[string]string{}
	for _, e := range entries {
		if !e.Dynamic {
			continue
		}
		captures := map[string]bool{}
		refs := map[string]bool{}
		input := transform(func(_, v string) (string, error) {
			op, name := expression(v)
			switch op {
			case "capture":
				captures[name] = true
			case "ref", "consume":
				refs[name] = true
			}
			return v, nil
		})
		if _, err := input.request(e.Request); err != nil {
			return err
		}
		for name := range refs {
			if !captures[name] {
				needed[name] = e.File
			}
		}
		output := transform(func(_, v string) (string, error) {
			if op, name := expression(v); op == "generate" {
				producers[name] = true
			}
			return v, nil
		})
		for _, r := range e.Responses {
			if _, err := output.response(r, true); err != nil {
				return err
			}
		}
	}
	for name, file := range needed {
		if !producers[name] {
			return fmt.Errorf("%s: no recording generates %s", file, name)
		}
	}
	return nil
}
