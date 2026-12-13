package doubles

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
)

type issuedValue struct {
	name   string
	source string
	batch  uint64
}

// Each match gets private bindings. A later request must present the exact
// synthetic value returned to its caller, never "the last" value for a name.
type bindings struct {
	values  map[string]string
	refs    map[string]string
	consume []string
	scope   string
}

func (b *bindings) match(pattern, actual string) bool {
	op, name := expression(pattern)
	switch op {
	case "literal":
		return pattern == actual
	case "secret":
		return actual != ""
	case "ref", "consume":
		if op == "consume" {
			b.consume = append(b.consume, actual)
		}
		if previous, ok := b.refs[name]; ok && previous != actual {
			return false
		}
		b.refs[name] = actual
		return true
	case "capture":
		if old, ok := b.values[name]; ok {
			return old == actual
		}
		b.values[name] = actual
		return actual != ""
	}
	return false
}

// Resolve after the whole request matches. JSON objects and query parameters
// have no defined order, so a reference can be visited before its capture.
func (b *bindings) resolve(issued map[string]issuedValue) bool {
	// Values produced together must come from the same response instance.
	batches := map[string]uint64{}
	var scope []string
	for name, v := range b.refs {
		if local, ok := b.values[name]; ok {
			if local != v {
				return false
			}
			continue
		}
		item, ok := issued[v]
		if !ok || item.name != name {
			return false
		}
		if batch, ok := batches[item.source]; ok && item.batch != batch {
			return false
		}
		batches[item.source] = item.batch
		b.values[name] = v
		scope = append(scope, v)
	}
	for _, v := range b.consume {
		if _, ok := issued[v]; !ok {
			return false
		}
	}
	sort.Strings(scope)
	b.scope = strings.Join(scope, ":")
	return true
}

func (b *bindings) params(expected, actual url.Values) bool {
	if len(expected) != len(actual) {
		return false
	}
	for k, vs := range expected {
		if len(vs) != len(actual[k]) {
			return false
		}
		for idx, v := range vs {
			if !b.match(v, actual[k][idx]) {
				return false
			}
		}
	}
	return true
}

func (b *bindings) json(expected, actual any) bool {
	switch e := expected.(type) {
	case map[string]any:
		a, ok := actual.(map[string]any)
		if !ok || len(a) != len(e) {
			return false
		}
		for k, v := range e {
			child, ok := a[k]
			if !ok || !b.json(v, child) {
				return false
			}
		}
		return true
	case []any:
		a, ok := actual.([]any)
		if !ok || len(a) != len(e) {
			return false
		}
		for i, v := range e {
			if !b.json(v, a[i]) {
				return false
			}
		}
		return true
	case string:
		s, ok := actual.(string)
		return ok && b.match(e, s)
	default:
		return reflect.DeepEqual(expected, actual)
	}
}

func (s *Service) matches(e *Entry, req *http.Request, body []byte, query url.Values) (*bindings, bool) {
	r := e.Request
	if req.Method != r.Method {
		return nil, false
	}
	for key, value := range r.Headers {
		if key == "Content-Type" && r.Form != nil {
			continue
		}
		if req.Header.Get(key) != value {
			return nil, false
		}
	}
	b := &bindings{values: map[string]string{}, refs: map[string]string{}}
	q, _ := url.ParseQuery(r.Query)
	var form url.Values
	if r.Form != nil {
		kind, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
		if kind != "application/x-www-form-urlencoded" {
			return nil, false
		}
		var err error
		form, err = parseForm(body)
		if err != nil {
			return nil, false
		}
	}
	if !e.Dynamic {
		return b, req.URL.EscapedPath() == r.Path && (r.IgnoreQuery || q.Encode() == query.Encode()) &&
			(r.Form == nil || r.Form.Encode() == form.Encode()) &&
			(len(r.Body) == 0 || json.Valid(body) && canonical(body) == canonical(r.Body))
	}
	parts := strings.Split(req.URL.EscapedPath(), "/")
	expected := strings.Split(r.Path, "/")
	if len(parts) != len(expected) {
		return nil, false
	}
	for i, p := range expected {
		if p == parts[i] && !strings.Contains(p, "{{") {
			continue
		}
		v, err := url.PathUnescape(parts[i])
		if err != nil || !b.match(p, v) {
			return nil, false
		}
	}
	if r.IgnoreQuery {
		if _, err := queryKey(req.URL.RawQuery); err != nil {
			return nil, false
		}
	} else if !b.params(q, query) {
		return nil, false
	}
	if !b.params(r.Form, form) {
		return nil, false
	}
	scheme, token, present := strings.Cut(req.Header.Get("Authorization"), " ")
	bearer := present && strings.EqualFold(scheme, "Bearer")
	if bearer != (r.Bearer != "") || bearer && !b.match(r.Bearer, token) {
		return nil, false
	}
	if r.Form == nil && r.Body == nil && len(body) != 0 {
		return nil, false
	}
	if r.Body != nil && (!json.Valid(body) || !b.json(tree(r.Body), tree(body))) {
		return nil, false
	}
	return b, b.resolve(s.issued)
}

func (s *Service) render(e *Entry, b *bindings, resp Response, port int) (Response, error) {
	pending := map[string]string{}
	if e.Dynamic {
		generate := transform(func(_, v string) (string, error) {
			op, name := expression(v)
			if op == "generate" {
				if _, ok := b.values[name]; ok {
					return "", errors.New("duplicate generated value")
				}
				// Test identifiers are reproducible for a fixed seed and request order.
				// Keep this counter separate from fault sampling.
				serial := s.serial + uint64(len(pending))
				sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s:%d", s.seed, s.name, name, serial)))
				value := fmt.Sprintf("test_%x", sum[:16])
				b.values[name] = value
				pending[value] = name
			}
			return v, nil
		})
		if _, err := generate.response(resp, true); err != nil {
			return Response{}, err
		}
		remaining := MaxBody
		resolve := transform(func(_, v string) (string, error) {
			op, name := expression(v)
			if op == "literal" {
				return v, nil
			}
			value, ok := b.values[name]
			if !ok {
				return "", errors.New("unbound response variable")
			}
			remaining -= len(value)
			if remaining < 0 {
				return "", errors.New("expanded response exceeds limit")
			}
			return value, nil
		})
		var err error
		resp, err = resolve.response(resp, false)
		if err != nil {
			return Response{}, err
		}
	}
	if resp.Redirect != "" {
		local, err := e.routes().localRedirect(resp.Redirect, port)
		if err != nil {
			return Response{}, err
		}
		resp.Redirect = local
	}
	if len(s.issued)+len(pending) > 100000 {
		return Response{}, errors.New("too many issued values; reset the double")
	}
	for _, key := range b.consume {
		delete(s.issued, key)
	}
	for key, name := range pending {
		s.issued[key] = issuedValue{name: name, source: e.ID, batch: s.serial}
	}
	s.serial += uint64(len(pending))
	return resp, nil
}
