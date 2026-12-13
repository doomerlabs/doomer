package doubles

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNodeRoundTrip(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node required for runtime test")
	}
	for _, mode := range []string{"direct", "relay"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/authorize":
					q := r.URL.Query()
					target := q.Get("redirect_uri") + "?code=private-code&state=" + url.QueryEscape(q.Get("state"))
					http.Redirect(w, r, target, 302)
				case "/exchange":
					if r.FormValue("code") != "private-code" || r.FormValue("client_secret") != "private-secret" {
						t.Error("unexpected token request")
					}
					fmt.Fprint(w, `{"access_token":"private-access","id_token":"private-signed","expires_in":3400,"scope":"email private-scope"}`)
				case "/me":
					if r.Header.Get("Authorization") != "Bearer private-access" {
						t.Error("unexpected profile request")
					}
					fmt.Fprint(w, `{"sub":"private-id","name":"private-name","email":"private-email","email_verified":true,"extra":"private-data"}`)
				default:
					t.Error("unexpected issuer request")
				}
			}))
			defer issuer.Close()
			var logs strings.Builder
			run := func(action string) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				err := RunNode(ctx, root, []string{"custom"}, []string{node, "testdata/oauth.cjs", issuer.URL, mode, action}, action == "record", nil, io.Discard, &logs)
				if err != nil || ctx.Err() != nil {
					t.Fatalf("%s: %v %v %s", action, err, ctx.Err(), logs.String())
				}
			}
			run("record")
			issuer.Close()
			files, entries, err := Read(filepath.Join(root, "custom"))
			if err != nil || len(entries) != 3 {
				t.Fatalf("expected three interactions: %v", err)
			}
			if strings.Contains(fmt.Sprint(files)+logs.String(), "private-") {
				t.Fatal("private fields copied into recording or log")
			}
			if _, _, err := nodeRoutes(root, []string{"custom", "custom"}, io.Discard); err == nil {
				t.Fatal("accepted conflicting doubles")
			}
			run("use")
		})
	}
}
