package doubles

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func exchange(h http.Handler, method, path, form, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(form))
	if form != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestLearnAcrossOriginsAndReplayOffline(t *testing.T) {
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := url.Values{"state": {r.URL.Query().Get("state")}, "code": {"private-code"}}
		http.Redirect(w, r, "http://127.0.0.1:3100/callback?"+q.Encode(), 302)
	}))
	defer auth.Close()
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("code") != "private-code" || r.FormValue("client_secret") != "private-client" {
			t.Error("incorrect upstream form")
		}
		fmt.Fprint(w, `{"access_token":"private-issued","token_type":"Bearer"}`)
	}))
	defer token.Close()
	identity := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-issued" {
			t.Error("missing live bearer")
		}
		fmt.Fprint(w, `{"email":"example@test.test"}`)
	}))
	defer identity.Close()
	dir := filepath.Join(t.TempDir(), "arbitrary")
	var log bytes.Buffer
	upstreams := []string{auth.URL, token.URL, identity.URL}
	rec, err := NewHTTPRecorder(dir, RecorderOptions{Upstreams: upstreams, AllowWrites: true, Learn: true}, &log)
	if err != nil {
		t.Fatal(err)
	}
	eps := rec.Endpoints("example", 4101)
	run := func(routes []Endpoint, state, secret string, replay bool) (string, string) {
		w := exchange(routes[0].Handler, "GET", "/action?state="+url.QueryEscape(state), "", "")
		u, err := w.Result().Location()
		if w.Code != 302 || err != nil || u.Query().Get("state") != state {
			t.Fatalf("redirect: %v %v %s", u, err, w.Body)
		}
		code := u.Query().Get("code")
		body := "code=" + url.QueryEscape(code) + "&client_secret=" + secret + "&tag=a&tag=b"
		if replay {
			bad := exchange(routes[1].Handler, "POST", "/action", body+"&tag=c", "")
			if bad.Code != 404 {
				t.Fatal("bad form accepted")
			}
			body = "tag=a&tag=b&client_secret=" + secret + "&code=" + url.QueryEscape(code)
		}
		res := exchange(routes[1].Handler, "POST", "/action", body, "")
		var data map[string]string
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &data) != nil || data["access_token"] == "" {
			t.Fatalf("token %d: %s", res.Code, res.Body)
		}
		if replay && exchange(routes[1].Handler, "POST", "/action", body, "").Code != 404 {
			t.Fatal("reused code")
		}
		access := data["access_token"]
		info := exchange(routes[2].Handler, "GET", "/action", "", access)
		if info.Code != 200 || !strings.Contains(info.Body.String(), "example@test.test") {
			t.Fatal("identity", info.Body)
		}
		return code, access
	}
	run(eps, "private-state", "private-client", false)
	auth.Close()
	token.Close()
	identity.Close()
	files, entries, err := Read(dir)
	if err != nil || len(entries) != 3 {
		t.Fatal(err, files)
	}
	if strings.Contains(fmt.Sprint(files)+log.String(), "private-") {
		t.Fatal("sensitive value persisted")
	}
	if _, err := NewHTTPRecorder(dir, RecorderOptions{Upstreams: []string{identity.URL, token.URL, auth.URL}, Append: true, AllowWrites: true, Learn: true}, &log); err == nil {
		t.Fatal("reordered append")
	}
	s := NewService("example", entries, Faults{FailureCode: 503}, 42, &log)
	replay := s.Endpoints("127.0.0.1", 7101)
	a, x := run(replay, "one & two + ?#", "dummy", true)
	b, y := run(replay, "another", "different", true)
	if a == b || x == y || a == "" || b == "" {
		t.Fatal("shared values")
	}
	for _, unissued := range []string{"", "bogus", "private-issued"} {
		if exchange(replay[2].Handler, "GET", "/action", "", unissued).Code != 404 {
			t.Fatal("accepted unissued value")
		}
	}
	if exchange(replay[2].Handler, "GET", "/action", "", x).Code != 200 {
		t.Fatal("second login invalidated first")
	}
	s.reset()
	if exchange(replay[2].Handler, "GET", "/action", "", x).Code != 404 {
		t.Fatal("stale value after reset")
	}
}

func TestLearnJobsAndIndependentPolling(t *testing.T) {
	var polls int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.WriteHeader(201)
			fmt.Fprint(w, `{"id":"job_abc123","label":"input-value"}`)
			return
		}
		polls++
		fmt.Fprintf(w, `{"id":"job_abc123","poll":%d}`, polls)
	}))
	defer upstream.Close()
	dir := filepath.Join(t.TempDir(), "jobs")
	rec, err := NewHTTPRecorder(dir, RecorderOptions{Upstreams: []string{upstream.URL}, AllowWrites: true, Learn: true}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	create := func(h http.Handler, label string) (string, error) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/jobs", strings.NewReader(fmt.Sprintf(`{"label":%q}`, label))))
		var data map[string]string
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &data) != nil || data["label"] != label || data["id"] == "" {
			return "", fmt.Errorf("create failed: %d %s", w.Code, w.Body)
		}
		return data["id"], nil
	}
	if _, err := create(rec, "input-value"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if w := exchange(rec, "GET", "/jobs/job_abc123", "", ""); w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
	upstream.Close()
	files, entries, err := Read(dir)
	if err != nil || len(entries) != 2 || strings.Contains(fmt.Sprint(files), "job_abc123") {
		t.Fatal(err, files)
	}
	s := NewService("jobs", entries, Faults{}, 0, io.Discard)
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			id, err := create(s, fmt.Sprintf("job-%d", i))
			if err != nil {
				t.Error(err)
				return
			}
			for poll := 1; poll <= 2; poll++ {
				w := exchange(s, "GET", "/jobs/"+id, "", "")
				if w.Code != 200 || w.Body.String() != fmt.Sprintf(`{"id":"%s","poll":%d}`, id, poll) {
					t.Errorf("poll %d: %s", poll, w.Body)
				}
			}
		})
	}
	wg.Wait()
	if exchange(s, "GET", "/jobs/job_abc123", "", "").Code != 404 {
		t.Fatal("accepted recorded ID")
	}
}

func TestRedirectOriginsAndStrictSecrets(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer other.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL+"/dest?x=1", 307) }))
	defer upstream.Close()
	dir := filepath.Join(t.TempDir(), "redirects")
	rec, err := NewHTTPRecorder(dir, RecorderOptions{Upstreams: []string{upstream.URL, other.URL}}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	w := exchange(rec.Endpoints("a", 4200)[0].Handler, "GET", "/", "", "")
	if w.Header().Get("Location") != "http://127.0.0.1:4201/dest?x=1" {
		t.Fatal(w.Header(), w.Body)
	}
	files, entries, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := NewService("a", entries, Faults{}, 0, io.Discard)
	w = exchange(s.Endpoints("127.0.0.1", 7100)[0].Handler, "GET", "/", "", "")
	if w.Header().Get("Location") != "http://127.0.0.1:7101/dest?x=1" {
		t.Fatal(w.Header(), w.Body)
	}
	for _, body := range []string{
		`{"body":{"access_token":"real"}}`, `{"form":{"password":["private"]}}`, `{"bearer":"secret"}`, `{"query":"code=private"}`,
	} {
		text := `{"version":"doomer.test/v1","dynamic":true,"request":{"method":"POST","path":"/",` + body[1:] + `,"responses":[{"status":200}]}`
		if _, err := Parse(Files{"recordings/bad.json": text}); err == nil {
			t.Fatal("accepted literal", body)
		}
	}
	files["overrides/"+entries[0].ID+".json"] = `{"version":"doomer.test/v1","responses":[{"status":200,"body":{"access_token":"leak"}}]}`
	if _, err := Parse(files); err == nil {
		t.Fatal("accepted sensitive override")
	}
}

func TestLearnCustomFieldAndReset(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			fmt.Fprint(w, `{"ticket":"alpha-123","state":"pending"}`)
			return
		}
		fmt.Fprint(w, `{"ticket":"alpha-123","state":"done"}`)
	}))
	defer upstream.Close()
	dir := filepath.Join(t.TempDir(), "custom")
	opts := RecorderOptions{Upstreams: []string{upstream.URL}, Learn: true, Generate: []string{"ticket"}}
	rec, err := NewHTTPRecorder(dir, opts, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/start", "/check?ticket=alpha-123"} {
		if w := exchange(rec, "GET", path, "", ""); w.Code != 200 {
			t.Fatal(w.Body)
		}
	}
	if err := Verify(t.Context(), dir, "", VerifyOptions{Upstream: upstream.URL}, io.Discard); err == nil {
		t.Fatal("verified a dynamic template")
	}
	upstream.Close()
	_, entries, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := NewService("custom", entries, Faults{}, 123, io.Discard)
	start := func() string {
		w := exchange(s, "GET", "/start", "", "")
		var data map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || data["state"] != "pending" || data["ticket"] == "" || data["ticket"] == "alpha-123" {
			t.Fatal(w.Body)
		}
		return data["ticket"]
	}
	ticket := start()
	if w := exchange(s, "GET", "/check?ticket="+ticket, "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), ticket) {
		t.Fatal(w.Body)
	}
	s.reset()
	if start() != ticket {
		t.Fatal("fixed seed did not reproduce ticket")
	}
}

func TestLearningRefusesEmbeddedCredentialsAndUnmappedRedirects(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/text":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "unstructured: "+r.FormValue("password"))
		case "/alias":
			w.Header().Set("ETag", "private-issued")
			fmt.Fprint(w, `{"access_token":"private-issued"}`)
		default:
			http.Redirect(w, r, "https://unconfigured.test/foo", 302)
		}
	}))
	defer upstream.Close()
	var log bytes.Buffer
	dir := filepath.Join(t.TempDir(), "sensitive")
	rec, err := NewHTTPRecorder(dir, RecorderOptions{Upstreams: []string{upstream.URL}, Learn: true, AllowWrites: true}, &log)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/text", "/alias", "/redirect"} {
		w := exchange(rec, "POST", path, "password=private-value", "")
		if w.Code < 400 || w.Header().Get("Location") != "" || strings.Contains(w.Body.String()+log.String(), "private-") {
			t.Fatal("unsafe result", w.Code)
		}
	}
	files, err := readDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatal(err, files)
	}
}

func TestPairedValuesCannotCrossRequests(t *testing.T) {
	files := Files{
		"recordings/start.json": `{"version":"doomer.test/v1","dynamic":true,"request":{"method":"GET","path":"/start"},"responses":[{"status":200,"body":{"a":"{{generate.a}}","b":"{{generate.b}}"}}]}`,
		"recordings/end.json":   `{"version":"doomer.test/v1","dynamic":true,"request":{"method":"GET","path":"/end","query":"a={{a}}&b={{b}}"},"responses":[{"status":204}]}`,
	}
	entries, err := Parse(files)
	if err != nil {
		t.Fatal(err)
	}
	s := NewService("paired", entries, Faults{}, 45, io.Discard)
	create := func() map[string]string {
		w := exchange(s, "GET", "/start", "", "")
		var pair map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &pair); err != nil {
			t.Fatal(err)
		}
		return pair
	}
	a, b := create(), create()
	if w := exchange(s, "GET", "/end?a="+a["a"]+"&b="+b["b"], "", ""); w.Code != 404 {
		t.Fatal("mixed two exchanges")
	}
	if w := exchange(s, "GET", "/end?a="+a["a"]+"&b="+a["b"], "", ""); w.Code != 204 {
		t.Fatal(w.Body)
	}
	delete(files, "recordings/start.json")
	if _, err := Parse(files); err == nil {
		t.Fatal("unbound reference accepted")
	}
}
