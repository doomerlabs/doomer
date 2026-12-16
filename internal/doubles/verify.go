package doubles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

func tree(raw json.RawMessage) any {
	var value any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	_ = d.Decode(&value)
	return value
}

func matchesType(value any, rule string) bool {
	switch rule {
	case "present", "ignore", "exact":
		return true
	case "datetime":
		s, ok := value.(string)
		_, err := time.Parse(time.RFC3339Nano, s)
		return ok && err == nil
	case "integer":
		switch n := value.(type) {
		case json.Number:
			_, err := n.Int64()
			return err == nil
		case string:
			_, err := strconv.ParseInt(n, 10, 64)
			return err == nil
		}
	}
	return false
}
func (rules Rules) validate() error {
	for _, rule := range rules.Headers {
		if rule != "integer" && rule != "datetime" && rule != "present" && rule != "ignore" && rule != "exact" {
			return fmt.Errorf("unknown header rule %s", rule)
		}
	}
	for pointer, rule := range rules.Body {
		if !strings.HasPrefix(pointer, "/") {
			return fmt.Errorf("expected JSON pointer %q", pointer)
		}
		if rule != "integer" && rule != "datetime" && rule != "present" && rule != "ignore" && rule != "exact" {
			return fmt.Errorf("unknown body rule %s", rule)
		}
	}
	return nil
}

func equalAllowed(rule string, a, b any) bool {
	if rule == "ignore" || rule == "present" {
		return true
	}
	if rule == "" || rule == "exact" {
		return reflect.DeepEqual(a, b)
	}
	return reflect.TypeOf(a) == reflect.TypeOf(b) && matchesType(a, rule) && matchesType(b, rule)
}

// Keep observed volatile values in the baseline so unrelated updates yield focused diffs.
func mergeBody(path string, before, after any, rules map[string]string, diff *[]string) any {
	if rule := rules[path]; rule != "" {
		if equalAllowed(rule, before, after) {
			return before
		}
		*diff = append(*diff, "body"+path)
		return after
	}
	switch next := after.(type) {
	case map[string]any:
		if old, ok := before.(map[string]any); ok {
			for key := range old {
				p := path + "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(key)
				if value, exists := next[key]; exists {
					next[key] = mergeBody(p, old[key], value, rules, diff)
				} else if rules[p] == "ignore" {
					next[key] = old[key]
				} else {
					*diff = append(*diff, "-body"+p)
				}
			}
			for key := range next {
				if _, exists := old[key]; exists {
					continue
				}
				p := path + "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(key)
				if rules[p] == "ignore" {
					delete(next, key)
				} else {
					*diff = append(*diff, "+body"+p)
				}
			}
			return next
		}
	case []any:
		if old, ok := before.([]any); ok {
			if len(old) != len(next) {
				*diff = append(*diff, "body"+path+" length")
			}
			for n := 0; n < min(len(old), len(next)); n++ {
				next[n] = mergeBody(path+"/"+strconv.Itoa(n), old[n], next[n], rules, diff)
			}
			return next
		}
	}
	if !reflect.DeepEqual(before, after) {
		*diff = append(*diff, "body"+path)
	}
	return after
}

func compare(before, after Response, rules *Rules) (Response, []string) {
	if rules == nil {
		rules = &Rules{}
	}
	diff := []string{}
	if before.Redirect != after.Redirect {
		diff = append(diff, "redirect")
	}
	if before.Status != after.Status {
		diff = append(diff, fmt.Sprintf("status %d -> %d", before.Status, after.Status))
	}
	headers := map[string]string{}
	for _, k := range []string{"Date", "ETag", "Last-Modified", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		headers[http.CanonicalHeaderKey(k)] = "present"
	}
	for k, rule := range rules.Headers {
		headers[http.CanonicalHeaderKey(k)] = rule
	}
	merged := map[string]string{}
	old := map[string]string{}
	for k, v := range before.Headers {
		old[http.CanonicalHeaderKey(k)] = v
	}
	for key, v := range after.Headers {
		k := http.CanonicalHeaderKey(key)
		prev, exists := old[k]
		delete(old, k)
		if headers[k] == "ignore" && !exists {
			continue
		}
		if exists && equalAllowed(headers[k], prev, v) {
			merged[k] = prev
			continue
		}
		diff = append(diff, "header "+k)
		merged[k] = v
	}
	for k, value := range old {
		if headers[k] == "ignore" {
			merged[k] = value
		} else {
			diff = append(diff, "-header "+k)
		}
	}
	after.Headers = merged
	after.Delay = before.Delay
	after.Disconnect = before.Disconnect
	if (before.Body == nil) != (after.Body == nil) || !reflect.DeepEqual(before.Text, after.Text) {
		diff = append(diff, "body")
	} else if after.Body != nil {
		body := mergeBody("", tree(before.Body), tree(after.Body), rules.Body, &diff)
		after.Body, _ = json.Marshal(body)
	}
	sort.Strings(diff)
	return after, diff
}

type VerifyOptions struct {
	Upstream, Token      string
	Refresh, AllowWrites bool
	Report               func(digest, status string) error
}

// A deadline can race with a more specific transport or body read error.
// Keep both causes discoverable without duplicating an existing cancellation.
func verificationError(ctx context.Context, err error) error {
	if cause := ctx.Err(); cause != nil && !errors.Is(err, cause) {
		return errors.Join(err, cause)
	}
	return err
}

func readVerificationBody(ctx context.Context, body io.Reader) ([]byte, error) {
	b, err := readBody(body)
	return b, verificationError(ctx, err)
}

func (o VerifyOptions) fetch(ctx context.Context, e Entry) (Response, error) {
	r := e.Request
	if e.Dynamic {
		return Response{}, errors.New("dynamic interactions require a fresh recording; refusing to send templates upstream")
	}
	if e.Upstream == "" || strings.TrimSuffix(e.Upstream, "/") != strings.TrimSuffix(o.Upstream, "/") {
		return Response{}, errors.New("specify --upstream matching this recording's origin")
	}
	if r.Method != "GET" && r.Method != "HEAD" && !o.AllowWrites {
		return Response{}, errors.New("replaying writes requires --allow-writes")
	}
	if len(e.Responses) != 1 {
		return Response{}, errors.New("select a single-response recording to verify; sequences require manual review")
	}
	target := strings.TrimSuffix(o.Upstream, "/") + r.Path
	if r.Query != "" {
		target += "?" + r.Query
	}
	body := []byte(r.Body)
	if r.Form != nil {
		body = []byte(r.Form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, target, bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	if r.Form != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if o.Token != "" {
		req.Header.Set("Authorization", "Bearer "+o.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return Response{}, fmt.Errorf("upstream request failed: %w", verificationError(ctx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != e.Responses[0].Status && (resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 429 || resp.StatusCode >= 500) {
		return Response{}, fmt.Errorf("upstream returned %d; check credentials or availability before refreshing", resp.StatusCode)
	}
	b, err := readVerificationBody(ctx, resp.Body)
	if err != nil {
		return Response{}, err
	}
	return snapshot(resp, b)
}

func Verify(ctx context.Context, dir, id string, o VerifyOptions, out io.Writer) error {
	if err := Origin(o.Upstream); err != nil {
		return err
	}
	files, entries, err := Read(dir)
	if err != nil {
		return err
	}
	found := false
	complete := true
	var failures []error
	var updates []Entry
	for _, e := range entries {
		if id != "" && e.ID != id {
			continue
		}
		found = true
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := o.fetch(ctx, e)
		if err != nil {
			complete = false
			failures = append(failures, fmt.Errorf("%s: %w", e.ID, err))
			continue
		}
		merged, diff := compare(e.Responses[0], res, e.Compare)
		if len(diff) == 0 {
			fmt.Fprintln(out, e.ID, "matched")
			continue
		}
		fmt.Fprintln(out, e.ID, strings.Join(diff, ", "))
		if !o.Refresh {
			failures = append(failures, fmt.Errorf("%s: upstream changed", e.ID))
			continue
		}
		e.Responses[0] = merged
		e.RecordedAt = time.Now().UTC().Format(time.RFC3339)
		updates = append(updates, e)
	}
	if !found {
		return fmt.Errorf("unknown interaction %q", id)
	}
	if complete && o.Report != nil && id == "" && !o.Refresh && ctx.Err() == nil {
		status := "matched"
		if len(failures) > 0 {
			status = "drift"
		}
		if err := o.Report(files.Digest(), status); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	pending := make(Files)
	for k, v := range files {
		pending[k] = v
	}
	for _, e := range updates {
		data, err := encode(e.Interaction)
		if err != nil {
			return err
		}
		pending[e.File] = string(data)
	}
	if _, err := Parse(pending); err != nil {
		return err
	}
	for _, e := range updates {
		original := files[e.File]
		if err := save(filepath.Join(dir, e.File), []byte(pending[e.File]), &original); err != nil {
			return err
		}
		fmt.Fprintln(out, e.ID, "refreshed")
	}
	return nil
}
