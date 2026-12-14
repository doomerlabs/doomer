package doubles

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var sensitive = regexp.MustCompile("(?i)(authorization|cookie|credential|password|passwd|secret|token|signature|private[-_]?key|api[-_]?key|session[-_]?id|^key$|^code$)")
var client = &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func queryKey(raw string) (string, error) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return "", errors.New("invalid query")
	}
	for k := range q {
		if sensitive.MatchString(k) {
			return "", errors.New("sensitive query parameters cannot be recorded")
		}
	}
	return q.Encode(), nil
}

func containsSecret(v any) bool {
	switch obj := v.(type) {
	case map[string]any:
		for k, value := range obj {
			if sensitive.MatchString(k) || containsSecret(value) {
				return true
			}
		}
	case []any:
		for _, value := range obj {
			if containsSecret(value) {
				return true
			}
		}
	}
	return false
}
func safeFields(headers map[string]string, body json.RawMessage) error {
	for k, v := range headers {
		switch http.CanonicalHeaderKey(k) {
		case "Host", "Connection", "Content-Length", "Transfer-Encoding", "Trailer", "Upgrade", "Content-Encoding":
			return fmt.Errorf("unsupported transport header %q", k)
		}
		if sensitive.MatchString(k) || strings.ContainsAny(k+v, "\r\n") {
			return errors.New("sensitive or invalid header")
		}
	}
	if len(body) > 0 {
		var value any
		if err := json.Unmarshal(body, &value); err != nil {
			return errors.New("invalid JSON")
		}
		if containsSecret(value) {
			return errors.New("sensitive JSON field refused")
		}
	}
	return nil
}

func readBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("unreadable body: %w", err)
	}
	if len(body) > MaxBody {
		return nil, errors.New("body exceeds 4 MiB")
	}
	return body, nil
}

func snapshot(resp *http.Response, body []byte) (Response, error) {
	result, err := readSnapshot(resp, body, false)
	if err != nil {
		return result, err
	}
	return result, safeFields(result.Headers, result.Body)
}

func readSnapshot(resp *http.Response, body []byte, learn bool) (Response, error) {
	result := Response{Status: resp.StatusCode, Headers: map[string]string{}}
	for _, key := range []string{"Content-Type", "Cache-Control", "ETag", "Last-Modified", "Date", "Retry-After", "X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		if v := resp.Header.Get(key); v != "" {
			result.Headers[http.CanonicalHeaderKey(key)] = v
		}
	}
	if location := resp.Header.Get("Location"); location != "" && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		target, err := redirectURL(resp.Request.URL, location)
		if err != nil {
			return result, err
		}
		// Only the learner can replace sensitive redirect parameters with
		// generated values. Static capture and verification must reject them.
		if !learn {
			if _, err := queryKey(target.RawQuery); err != nil {
				return result, errors.New("sensitive redirect parameters cannot be recorded without --learn")
			}
		}
		result.Redirect = target.String()
		// Redirect HTML commonly repeats the full URL including private parameters.
		return result, nil
	}
	if len(body) > 0 {
		media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		switch {
		case !utf8.Valid(body) || resp.Header.Get("Content-Encoding") != "":
			return result, errors.New("binary or encoded response")
		case json.Valid(body):
			result.Body = body
		case strings.HasPrefix(media, "text/") && !sensitive.Match(body):
			s := string(body)
			result.Text = &s
		default:
			return result, errors.New("expected JSON or non-sensitive text")
		}
	}
	return result, validateResponses([]Response{result})
}

type Recorder struct {
	dir      string
	origins  origins
	dynamic  bool
	generate map[string]bool
	issued   fingerprints
	writes   bool
	out      io.Writer
	mu       sync.Mutex
	byKey    map[string]*Entry
	files    Files
	failed   bool
}

func NewRecorder(dir, origin string, appendMode, writes bool, out io.Writer) (*Recorder, error) {
	return NewHTTPRecorder(dir, RecorderOptions{Upstreams: []string{origin}, Append: appendMode, AllowWrites: writes}, out)
}

type RecorderOptions struct {
	Upstreams                  []string
	Append, AllowWrites, Learn bool
	Generate                   []string
}

func NewHTTPRecorder(dir string, opts RecorderOptions, out io.Writer) (*Recorder, error) {
	var routes origins
	for _, raw := range opts.Upstreams {
		if err := Origin(raw); err != nil {
			return nil, err
		}
		routes = append(routes, strings.TrimRight(raw, "/"))
	}
	if len(routes) == 0 {
		return nil, errors.New("at least one upstream required")
	}
	if err := routes.validate(); err != nil {
		return nil, err
	}
	r := &Recorder{dir: dir, origins: routes, dynamic: opts.Learn, issued: fingerprints{}, generate: map[string]bool{}, writes: opts.AllowWrites, out: out, byKey: map[string]*Entry{}, files: Files{}}
	for _, k := range opts.Generate {
		if !opts.Learn || k == "" {
			return nil, errors.New("--generate requires --learn and a nonempty field name")
		}
		r.generate[k] = true
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		if !os.IsExist(err) || !opts.Append {
			return nil, fmt.Errorf("cannot create double (use --append for existing recordings): %w", err)
		}
		files, err := readDir(dir)
		if err != nil {
			return nil, err
		}
		if len(files) == 0 {
			return r, nil
		}
		entries, err := Parse(files)
		if err != nil {
			return nil, err
		}
		r.files = files
		for _, e := range entries {
			if !slices.Equal(e.routes(), r.origins) || e.Dynamic != opts.Learn {
				return nil, errors.New("upstream order or learning mode differs from saved recordings")
			}
			r.byKey[e.key()] = &e
		}
	} else if err := os.Mkdir(filepath.Join(dir, "recordings"), 0700); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Recorder) capture(origin string, req Request, res Response, secrets []string) (string, error) {
	i := Interaction{Version: Version, Upstream: origin, RecordedAt: time.Now().UTC().Format(time.RFC3339), Request: req, Responses: []Response{res}, Dynamic: r.dynamic}
	if len(r.origins) > 1 {
		i.Origins = r.origins
	}
	var issued fingerprints
	if r.dynamic {
		var err error
		i, issued, err = r.learn(i, secrets)
		if err != nil {
			return "", err
		}
	}
	id, err := r.persist(i)
	if err == nil {
		maps.Copy(r.issued, issued)
	}
	return id, err
}

func (r *Recorder) persist(i Interaction) (string, error) {
	key := i.key()
	id := strings.ToLower(i.Request.Method) + "-" + key[:16]
	entry := Entry{ID: id, File: "recordings/" + id + ".json", Interaction: i}
	res := i.Responses[0]
	var original *string
	if prev := r.byKey[key]; prev != nil {
		entry = *prev
		value := r.files[prev.File]
		original = &value
		last := prev.Responses[len(prev.Responses)-1]
		if _, diff := compare(last, res, prev.Compare); len(diff) == 0 && res.Status < 400 {
			return prev.ID, nil
		}
	}
	if original != nil {
		entry.Responses = append(slices.Clone(entry.Responses), res)
	}
	data, err := encode(entry.Interaction)
	if err != nil {
		return "", err
	}
	if err := entry.validate(); err != nil {
		return "", err
	}
	total := len(data)
	for file, b := range r.files {
		if file != entry.File {
			total += len(b)
		}
	}
	if total > MaxBundle {
		return "", errors.New("double exceeds 16 MiB")
	}
	if err := save(filepath.Join(r.dir, entry.File), data, original); err != nil {
		return "", err
	}
	r.files[entry.File] = string(data)
	r.byKey[key] = &entry
	return entry.ID, nil
}

func (r *Recorder) ServeHTTP(w http.ResponseWriter, in *http.Request) {
	r.record(w, in, r.origins[0], listenerPort(in))
}
func (r *Recorder) record(w http.ResponseWriter, in *http.Request, origin string, port int) {
	fail := func(status int, reason string) {
		r.mu.Lock()
		r.failed = true
		fmt.Fprintln(r.out, "Recording failed:", reason)
		r.mu.Unlock()
		http.Error(w, reason, status)
	}
	if !validMethod(in.Method) || (!r.writes && in.Method != "GET" && in.Method != "HEAD") {
		fail(405, "method blocked (writes require --allow-writes)")
		return
	}
	captured := Request{Method: in.Method, Path: in.URL.EscapedPath(), Query: in.URL.RawQuery}
	if !strings.HasPrefix(captured.Path, "/") || in.URL.IsAbs() || in.URL.Opaque != "" {
		fail(400, "expected a local request path")
		return
	}
	if _, err := url.ParseQuery(captured.Query); err != nil {
		fail(400, "invalid query")
		return
	}
	if _, err := queryKey(captured.Query); !r.dynamic && err != nil {
		fail(400, err.Error())
		return
	}
	data, err := readBody(in.Body)
	if err != nil {
		fail(413, err.Error())
		return
	}
	if len(data) > 0 {
		media, _, _ := mime.ParseMediaType(in.Header.Get("Content-Type"))
		if media == "application/x-www-form-urlencoded" {
			captured.Form, err = parseForm(data)
			if err != nil {
				fail(400, err.Error())
				return
			}
			if _, err := queryKey(string(data)); !r.dynamic && err != nil {
				fail(400, "sensitive form refused")
				return
			}
		} else {
			if !json.Valid(data) || (!r.dynamic && safeFields(nil, data) != nil) {
				fail(400, "expected JSON or URL-encoded form without sensitive fields")
				return
			}
			captured.Body = data
		}
	}
	auth := in.Header.Get("Authorization")
	scheme, credential, _ := strings.Cut(auth, " ")
	if r.dynamic && strings.EqualFold(scheme, "Bearer") {
		if credential == "" {
			fail(400, "empty bearer credential")
			return
		}
		captured.Bearer = credential
	}
	req, err := http.NewRequestWithContext(in.Context(), in.Method, origin+in.URL.RequestURI(), bytes.NewReader(data))
	if err != nil {
		fail(400, "invalid request")
		return
	}
	// The destination is fixed by the operator. Authentication only travels to that origin.
	for _, key := range []string{"Authorization", "Accept", "Content-Type", "X-GitHub-Api-Version", "User-Agent", "X-Api-Key"} {
		if v := in.Header.Get(key); v != "" {
			req.Header.Set(key, v)
		}
	}
	for _, key := range []string{"Accept", "Content-Type", "X-GitHub-Api-Version"} {
		if key == "Content-Type" && len(data) == 0 {
			continue
		}
		if v := req.Header.Get(key); v != "" {
			if captured.Headers == nil {
				captured.Headers = map[string]string{}
			}
			captured.Headers[key] = v
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		fail(502, "upstream request failed")
		return
	}
	defer resp.Body.Close()
	body, err := readBody(resp.Body)
	if err != nil {
		fail(502, err.Error())
		return
	}
	result, err := readSnapshot(resp, body, r.dynamic)
	if err != nil {
		fail(502, "cannot record response: "+err.Error())
		return
	}
	if result.Redirect != "" {
		local, err := r.origins.localRedirect(result.Redirect, port)
		if err != nil {
			fail(502, err.Error())
			return
		}
		resp.Header.Set("Location", local)
	}
	r.mu.Lock()
	id, err := r.capture(origin, captured, result, []string{credential, in.Header.Get("X-Api-Key")})
	if err == nil {
		fmt.Fprintf(r.out, "%d %s %s\n", resp.StatusCode, in.Method, id)
	}
	r.mu.Unlock()
	if err != nil {
		fail(500, err.Error())
		return
	}
	for key, values := range resp.Header {
		switch key {
		case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
			continue
		}
		w.Header()[key] = values
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (r *Recorder) Result() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed {
		return errors.New("one or more requests failed to record; inspect saved interactions")
	}
	return nil
}
