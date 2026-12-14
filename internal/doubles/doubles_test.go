package doubles

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRecordReplayAndSelectiveRefresh(t *testing.T) {
	var calls atomic.Int32
	var version atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer private-test" {
			t.Error("missing upstream authorization")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", fmt.Sprintf("etag-%d", calls.Load()))
		fmt.Fprintf(w, `{"id":9007199254740993,"value":%d,"time":"2026-12-13T00:00:0%dZ"}`, version.Load(), version.Load())
	}))
	defer upstream.Close()
	dir := filepath.Join(t.TempDir(), "github")
	recorder, err := NewRecorder(dir, upstream.URL, false, false, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	send := func(h http.Handler, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer private-test")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	for _, path := range []string{"/a?b=2&a=1", "/a?a=1&b=2", "/b"} {
		if w := send(recorder, path); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	files, entries, err := Read(dir)
	if err != nil || len(entries) != 2 || strings.Contains(fmt.Sprint(files), "private-test") {
		t.Fatal("bad recording", err)
	}
	e := entries[0]
	if e.Request.Path != "/a" {
		e = entries[1]
	}
	if len(e.Responses) != 1 {
		t.Fatal("volatile headers created a new response")
	}
	e.Compare = &Rules{Body: map[string]string{"/time": "datetime"}}
	data, _ := encode(e.Interaction)
	files[e.File] = string(data)
	override := "overrides/" + e.ID + ".yaml"
	files[override] = "version: doomer.test/v1\nresponses:\n  - status: 503\n  - status: 200\n"
	dir = filepath.Join(t.TempDir(), "replay")
	if err := Install(dir, files); err != nil {
		t.Fatal(err)
	}
	version.Store(1)
	opts := VerifyOptions{Upstream: upstream.URL, Token: "private-test"}
	var report bytes.Buffer
	if err := Verify(t.Context(), dir, e.ID, opts, &report); err == nil || !strings.Contains(report.String(), "/value") || strings.Contains(report.String(), "/time") {
		t.Fatal(report.String(), err)
	}
	opts.Refresh = true
	if err := Verify(t.Context(), dir, e.ID, opts, &report); err != nil {
		t.Fatal(err)
	}
	updated, entries, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	for file, data := range files {
		if file != e.File && updated[file] != data {
			t.Fatal("modified", file)
		}
	}
	for _, want := range []string{`"value": 1`, "9007199254740993", "00:00:00Z", "etag-1"} {
		if !strings.Contains(updated[e.File], want) {
			t.Fatal(updated[e.File])
		}
	}
	s := NewService("github", entries, Faults{}, 1, io.Discard)
	if send(s, "/unmatched").Code != 404 {
		t.Fatal("miss accepted")
	}
	for _, status := range []int{503, 200, 200} {
		if w := send(s, "/a?b=2&a=1"); w.Code != status {
			t.Fatal(w.Code)
		}
	}
	if calls.Load() != 5 {
		t.Fatal("unexpected live requests", calls.Load())
	}
}

func TestUnsafeRecordingsAndWrites(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"user":{"access_token":"private-test"}}`)
	}))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "api")
	recorder, err := NewRecorder(dir, server.URL, false, false, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*http.Request{httptest.NewRequest("POST", "/", nil), httptest.NewRequest("GET", "/?api_key=x", nil), httptest.NewRequest("GET", "/", nil)} {
		w := httptest.NewRecorder()
		recorder.ServeHTTP(w, r)
		if w.Code < 400 || strings.Contains(w.Body.String(), "private-test") {
			t.Fatal(w.Code)
		}
	}
	f, err := readDir(dir)
	if err != nil || len(f) != 0 || calls.Load() != 1 {
		t.Fatal("unsafe recording", err)
	}
	if Install(filepath.Join(t.TempDir(), "bad"), Files{"recordings/../../escape.json": "{}"}) == nil {
		t.Fatal("unsafe path accepted")
	}
}

func TestWireMockAndControl(t *testing.T) {
	source := t.TempDir()
	dir := filepath.Join(t.TempDir(), "api")
	stub := `{"request":{"method":"GET","urlPath":"/repo"},"response":{"status":200,"jsonBody":{"ok":true}}}`
	if err := os.WriteFile(filepath.Join(source, "repo.json"), []byte(stub), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Import(dir, source); err != nil {
		t.Fatal(err)
	}
	_, entries, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := NewService("api", entries, Faults{FailureCode: 503}, 42, io.Discard)
	control := Control(map[string]*Service{"api": s})
	for _, action := range []string{"fault", "reset"} {
		req := httptest.NewRequest("POST", "http://127.0.0.1:4100/doubles/api/"+action, strings.NewReader(`{"failureRate":1,"failureCode":429}`))
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		control.ServeHTTP(res, req)
		if res.Code != 204 {
			t.Fatal(res.Code, res.Body.String())
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "/repo?foo=1", nil))
		if action == "fault" && w.Code != 429 || action == "reset" && (w.Code != 200 || !json.Valid(w.Body.Bytes())) {
			t.Fatal(action, w.Code, w.Body.String())
		}
	}
	if _, err := convertMapping("a.json", []byte(strings.Replace(stub, "urlPath", "urlPattern", 1))); err == nil {
		t.Fatal("unsupported pattern accepted")
	}
}

func TestStaticRedirectRejectsSensitiveParameters(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/callback?%63ode=private-authorization-code", 302)
	}))
	defer upstream.Close()
	dir := filepath.Join(t.TempDir(), "login")
	rec, err := NewRecorder(dir, upstream.URL, false, false, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	w := exchange(rec, "GET", "/login", "", "")
	if w.Code != 502 || !strings.Contains(w.Body.String(), "sensitive redirect") || strings.Contains(w.Body.String(), "private-") {
		t.Fatalf("unexpected redirect response %d: %s", w.Code, w.Body)
	}
	if files, err := readDir(dir); err != nil || len(files) != 0 {
		t.Fatal("unsafe redirect recorded", err)
	}
}

func TestStandaloneRedirectUsesBoundPort(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/destination", 307)
	}))
	defer upstream.Close()
	dir := filepath.Join(t.TempDir(), "redirect")
	rec, err := NewRecorder(dir, upstream.URL, false, false, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	check := func(h http.Handler) {
		t.Helper()
		server := httptest.NewServer(h)
		defer server.Close()
		req, err := http.NewRequest("GET", server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "example.invalid:9999"
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 307 || res.Header.Get("Location") != server.URL+"/destination" {
			t.Fatalf("wrong local redirect %d %s", res.StatusCode, res.Header.Get("Location"))
		}
	}
	check(rec)
	_, entries, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	check(NewService("redirect", entries, Faults{}, 1, io.Discard))
}

type truncatedRead struct{ cancel context.CancelFunc }

func (r truncatedRead) Read([]byte) (int, error) {
	r.cancel()
	return 0, io.ErrUnexpectedEOF
}

func TestVerifyReportsConcurrentReadFailureAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Cancellation arrives after the partial body, during the failing read.
	_, err := readVerificationBody(ctx, io.MultiReader(strings.NewReader("partial"), truncatedRead{cancel}))
	if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, context.Canceled) {
		t.Fatalf("missing failure cause: %v", err)
	}
}

func TestVerifyCancellationDuringLastRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	dir := filepath.Join(t.TempDir(), "verify")
	interaction := Interaction{Version: Version, Upstream: upstream.URL, Request: Request{Method: "GET", Path: "/last"}, Responses: []Response{{Status: 200}}}
	data, err := encode(interaction)
	if err != nil {
		t.Fatal(err)
	}
	if err := Install(dir, Files{"recordings/last.json": string(data)}); err != nil {
		t.Fatal(err)
	}
	if err := Verify(ctx, dir, "", VerifyOptions{Upstream: upstream.URL}, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
}

func TestWireMockRequiresExplicitMethod(t *testing.T) {
	for _, method := range []string{"", `"method":"ANY",`, `"method":"CONNECT",`} {
		_, err := convertMapping("test.json", []byte(`{"request":{`+method+`"url":"/resource"},"response":{"status":200}}`))
		if err == nil || !strings.Contains(err.Error(), "ANY and omitted methods") {
			t.Fatalf("expected explicit method error, got %v", err)
		}
	}
}
