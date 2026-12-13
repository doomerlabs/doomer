package doubles

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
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
	if err != nil || len(body) > MaxBody {
		return nil, errors.New("unreadable body or body exceeds 4 MiB")
	}
	return body, nil
}

func snapshot(resp *http.Response, body []byte) (Response, error) {
	result := Response{Status: resp.StatusCode, Headers: map[string]string{}}
	for _, key := range []string{"Content-Type", "Cache-Control", "ETag", "Last-Modified", "Date", "Retry-After", "X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		if v := resp.Header.Get(key); v != "" {
			result.Headers[http.CanonicalHeaderKey(key)] = v
		}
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
	upstream, dir string
	writes        bool
	out           io.Writer
	mu            sync.Mutex
	byKey         map[string]*Entry
	files         Files
	failed        bool
}

func NewRecorder(dir, origin string, appendMode, writes bool, out io.Writer) (*Recorder, error) {
	if err := Origin(origin); err != nil {
		return nil, err
	}
	r := &Recorder{dir: dir, upstream: strings.TrimRight(origin, "/"), writes: writes, out: out, byKey: map[string]*Entry{}, files: Files{}}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		if !os.IsExist(err) || !appendMode {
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
			if e.Upstream != r.upstream {
				return nil, errors.New("upstream differs from saved recordings")
			}
			r.byKey[e.Request.key()] = &e
		}
	} else if err := os.Mkdir(filepath.Join(dir, "recordings"), 0700); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Recorder) persist(req Request, res Response) (string, error) {
	key := req.key()
	id := strings.ToLower(req.Method) + "-" + key[:16]
	entry := Entry{ID: id, File: "recordings/" + id + ".json", Interaction: Interaction{
		Version: Version, Upstream: r.upstream, RecordedAt: time.Now().UTC().Format(time.RFC3339), Request: req,
	}}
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
	entry.Responses = append(entry.Responses, res)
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
	if _, err := queryKey(captured.Query); err != nil {
		fail(400, err.Error())
		return
	}
	data, err := readBody(in.Body)
	if err != nil {
		fail(413, err.Error())
		return
	}
	if len(data) > 0 {
		if !json.Valid(data) || safeFields(nil, data) != nil {
			fail(400, "expected a JSON request without sensitive fields")
			return
		}
		captured.Body = data
	}
	req, err := http.NewRequestWithContext(in.Context(), in.Method, r.upstream+in.URL.RequestURI(), bytes.NewReader(data))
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
	result, err := snapshot(resp, body)
	if err != nil {
		fail(502, "cannot record response: "+err.Error())
		return
	}
	r.mu.Lock()
	id, err := r.persist(captured, result)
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
