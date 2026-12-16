package doubles

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	randv2 "math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

func (i Interaction) validateProvider() error {
	if i.Upstream != "" || i.Request.Method != "" || i.Request.Path != "" || i.Request.Query != "" || i.Request.Body != nil || i.Request.Headers != nil || i.Request.IgnoreQuery || i.Responses != nil || i.Compare != nil {
		return errors.New("provider recipes cannot include HTTP recordings")
	}
	switch i.Kind {
	case "git":
		if i.SizeMiB < 1 || i.SizeMiB > 2048 || i.Commits < 1 || i.Commits > 100000 || i.RedirectURI != "" {
			return errors.New("git requires sizeMiB 1–2048 and commits 1–100000")
		}
	case "google-login":
		u, err := url.Parse(i.RedirectURI)
		if err != nil || u.Scheme != "http" || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") || u.User != nil || u.Fragment != "" || u.RawQuery != "" || i.SizeMiB != 0 || i.Commits != 0 {
			return errors.New("google-login requires an HTTP loopback redirectURI")
		}
	default:
		return fmt.Errorf("unsupported double kind %s", i.Kind)
	}
	return nil
}

func Prepare(ctx context.Context, service *Service) (func(), error) {
	i := service.entries[0]
	switch i.Kind {
	case "git":
		dir, err := os.MkdirTemp("", "doomer-git-*")
		if err != nil {
			return nil, err
		}
		cleanup := func() { os.RemoveAll(dir) }
		if err := generateGit(ctx, dir, i.Interaction); err != nil {
			cleanup()
			return nil, err
		}
		service.provider = gitHandler(dir)
		return cleanup, nil
	case "google-login":
		g := &loginProvider{redirect: i.RedirectURI}
		g.reset()
		service.provider = g
		service.resetProvider = g.reset
	}
	return func() {}, nil
}

func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, "git", args...)
	c.Dir = dir
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	return c
}

// One deterministic, poorly compressible blob stresses pack transfer. Small
// commits change the depth of the history independently of its payload size.
func generateGit(ctx context.Context, dir string, i Interaction) error {
	if err := gitCommand(ctx, dir, "init", "--bare", "--initial-branch=main", ".").Run(); err != nil {
		return fmt.Errorf("git init: %w", err)
	}
	c := gitCommand(ctx, dir, "fast-import", "--quiet")
	stdin, err := c.StdinPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	size := int64(i.SizeMiB) << 20
	fmt.Fprintf(stdin, "blob\nmark :1\ndata %d\n", size)
	source := randv2.NewChaCha8([32]byte{1})
	_, writeErr := io.CopyN(stdin, source, size)
	for n := 1; n <= i.Commits && writeErr == nil; n++ {
		_, writeErr = fmt.Fprintf(stdin, "\ncommit refs/heads/main\ncommitter Test <fixture@example.test> %d +0000\ndata 4\ntest\nM 100644 :1 payload.bin\nM 100644 inline revision\ndata %d\n%d\n", 1700000000+n, len(fmt.Sprint(n)), n)
	}
	_ = stdin.Close()
	if err := c.Wait(); err != nil {
		return fmt.Errorf("git fast-import: %w", err)
	}
	return writeErr
}

func gitHandler(dir string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		args := []string{"upload-pack", "--stateless-rpc"}
		switch {
		case r.Method == "GET" && r.URL.Path == "/info/refs" && r.URL.Query().Get("service") == "git-upload-pack":
			args = append(args, "--advertise-refs")
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			fmt.Fprint(w, "001e# service=git-upload-pack\n0000")
		case r.Method == "POST" && r.URL.Path == "/git-upload-pack":
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		default:
			http.NotFound(w, r)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		cmd := gitCommand(ctx, dir, append(args, ".")...)
		if r.Method == "POST" {
			cmd.Stdin = http.MaxBytesReader(w, r.Body, MaxBody)
		}
		cmd.Stdout = w
		if err := cmd.Run(); err != nil {
			panic(http.ErrAbortHandler)
		}
	})
}

var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><link rel="icon" href="data:,"><title>Doomer Test · Google sign-in</title>
<style>body{font:16px system-ui;margin:12vh auto;padding:1em;max-width:24em}input,button{font:inherit;padding:.6em}input{display:block;width:100%;box-sizing:border-box;margin:8px 0 20px}button{cursor:pointer}</style>
<h1>Google sign-in</h1><p>Doomer Test · Use a synthetic .test address.</p>
<form method="post"><input type="hidden" name="state" value="{{.}}">
<label>Test email<input type="email" name="email" value="user@example.test"></label>
<button>Continue</button> <button name="deny" value="1">Deny</button></form></html>`))

var testEmail = regexp.MustCompile(`^[a-zA-Z0-9_.+-]+@[a-zA-Z0-9.-]+\.test$`)

type grant struct {
	email   string
	expires time.Time
}
type loginProvider struct {
	redirect string
	mu       sync.Mutex
	grants   map[string]grant
}

func (g *loginProvider) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.grants = map[string]grant{}
}
func (g *loginProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	if r.Method == "GET" && r.URL.Path == "/o/oauth2/v2/auth" {
		q := r.URL.Query()
		if q.Get("redirect_uri") != g.redirect || q.Get("state") == "" || q.Get("response_type") != "code" {
			http.Error(w, "invalid test authorization", 400)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = loginPage.Execute(w, q.Get("state"))
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for key, value := range g.grants {
		if !now.Before(value.expires) {
			delete(g.grants, key)
		}
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /o/oauth2/v2/auth":
		email := r.PostFormValue("email")
		state := r.PostFormValue("state")
		if state == "" || !testEmail.MatchString(email) || r.URL.Query().Get("redirect_uri") != g.redirect {
			http.Error(w, "invalid test identity or callback", 400)
			return
		}
		params := url.Values{"state": {state}}
		if r.PostFormValue("deny") != "" {
			params.Set("error", "access_denied")
		} else {
			code := rand.Text()
			g.grants["code:"+code] = grant{email, now.Add(time.Minute)}
			params.Set("code", code)
		}
		http.Redirect(w, r, g.redirect+"?"+params.Encode(), 303)
	case "POST /token":
		key := "code:" + r.PostFormValue("code")
		value, ok := g.grants[key]
		if !ok || r.PostFormValue("grant_type") != "authorization_code" || r.PostFormValue("redirect_uri") != g.redirect {
			http.Error(w, "invalid grant", 400)
			return
		}
		delete(g.grants, key)
		token := rand.Text()
		g.grants["token:"+token] = grant{value.email, now.Add(5 * time.Minute)}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": token, "token_type": "Bearer", "scope": "openid email profile"})
	case "GET /v1/userinfo":
		token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		value, ok := g.grants["token:"+token]
		if !bearer || !ok {
			http.Error(w, "invalid token", 401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"email": value.email, "email_verified": true, "name": "Doomer Test", "sub": fmt.Sprintf("test-%x", sha256.Sum256([]byte(value.email)))})
	default:
		http.NotFound(w, r)
	}
}

// Check the protocol route before applying a fault so unrelated traffic cannot
// satisfy a strict test. The provider still validates the payload and grants.
func providerRoute(kind string, r *http.Request) bool {
	route := r.Method + " " + r.URL.Path
	switch kind {
	case "git":
		return route == "GET /info/refs" && r.URL.Query().Get("service") == "git-upload-pack" || route == "POST /git-upload-pack"
	case "google-login":
		switch route {
		case "GET /o/oauth2/v2/auth", "POST /o/oauth2/v2/auth", "POST /token", "GET /v1/userinfo":
			return true
		}
	}
	return false
}
