package doubles

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed node.cjs
var nodePreload []byte

// The child only sees the routes it needs for interception. Matching, generated
// values, response overrides and single-use codes belong to the normal service.
type nodeRoute struct {
	Origin string `json:"origin"`
	Path   string `json:"path"`
	Role   string `json:"role"`
}

func nodeRoutes(root string, names []string, out io.Writer) ([]nodeRoute, http.Handler, error) {
	var routes []nodeRoute
	services := map[string]*Service{}
	for _, name := range names {
		_, entries, err := Read(filepath.Join(root, name))
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", name, err)
		}
		service := NewService(name, entries, Faults{FailureCode: 503}, time.Now().UnixNano(), out)
		seen := map[string]bool{}
		for _, e := range entries {
			if other := services[e.Upstream]; other != nil && other != service {
				return nil, nil, fmt.Errorf("multiple doubles claim %s", e.Upstream)
			}
			services[e.Upstream] = service
			q, _ := url.ParseQuery(e.Request.Query)
			var role string
			switch {
			case e.Request.Method == "GET" && q.Get("response_type") == "code" && e.Responses[0].Redirect != "":
				role = "authorize"
			case e.Request.Method == "POST" && e.Request.Form.Get("grant_type") == "authorization_code":
				role = "token"
			case e.Request.Method == "GET" && e.Request.Bearer != "":
				role = "profile"
			default:
				return nil, nil, fmt.Errorf("%s: test use currently supports Node OAuth recordings only", name)
			}
			if !e.Dynamic || e.Upstream == "" || seen[role] {
				return nil, nil, fmt.Errorf("%s: expected one dynamic interaction per OAuth step", name)
			}
			seen[role] = true
			routes = append(routes, nodeRoute{e.Upstream, e.Request.Path, role})
		}
		if len(seen) != 3 {
			return nil, nil, fmt.Errorf("%s: incomplete Node OAuth recording", name)
		}
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("X-Doomer-Origin")
		service := services[origin]
		if service == nil {
			http.Error(w, "unknown double", 404)
			return
		}
		r.Header.Del("X-Doomer-Origin")
		service.serve(w, r, origin, 4101)
	})
	return routes, handler, nil
}

// RunNode scopes the preload and its private IPC channel to this command tree.
// No project files, trust settings or installed Node modules are changed.
func RunNode(ctx context.Context, root string, names, command []string, record bool, in io.Reader, out, stderr io.Writer) error {
	for _, name := range names {
		if err := CheckName(name); err != nil {
			return err
		}
	}
	var routes []nodeRoute
	var handler http.Handler
	var once sync.Once
	var recorded bool
	var captureErr error
	if record {
		dir := filepath.Join(root, names[0])
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			return errors.New("choose a new name for the recording")
		}
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/observations" {
				http.Error(w, "expected observations", 400)
				return
			}
			once.Do(func() {
				var data []byte
				data, captureErr = readBody(r.Body)
				if captureErr == nil {
					var n int
					n, captureErr = installObservations(dir, data)
					if captureErr == nil {
						recorded = true
						fmt.Fprintf(out, "Recorded %d interactions in %s. Stop the app with Ctrl+C.\n", n, dir)
					}
				}
			})
			if captureErr != nil {
				fmt.Fprintln(stderr, "Could not save Node recording:", captureErr)
				http.Error(w, "could not save recording", 400)
				return
			}
			w.WriteHeader(http.StatusCreated)
		})
		fmt.Fprintln(out, "Recording one Node OAuth flow. Sign in through your app. Only sanitized exchanges will be saved.")
	} else {
		var err error
		routes, handler, err = nodeRoutes(root, names, out)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "Replaying Node OAuth for local testing. Use an isolated development database. Unrelated services remain live.")
	}
	temp, err := os.MkdirTemp("", "doomer-node-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	config, err := json.Marshal(routes)
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(temp, "routes.json"), config, 0600); err != nil {
		return err
	}
	preload := filepath.Join(temp, "node.cjs")
	if strings.ContainsAny(preload, "\"\r\n") {
		return errors.New("unsupported temporary directory name")
	}
	if err = os.WriteFile(preload, nodePreload, 0600); err != nil {
		return err
	}
	listener, err := net.Listen("unix", filepath.Join(temp, "ipc"))
	if err != nil {
		return fmt.Errorf("Node mode needs a private Unix socket: %w", err)
	}
	defer listener.Close()
	server := &http.Server{Handler: handler, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() {
		err := server.Serve(listener)
		done <- err
		if !errors.Is(err, http.ErrServerClosed) {
			stop()
		}
	}()
	child := exec.CommandContext(ctx, command[0], command[1:]...)
	child.Stdin, child.Stdout, child.Stderr = in, out, stderr
	child.Env = append(os.Environ(), `NODE_OPTIONS=--require="`+preload+`" `+os.Getenv("NODE_OPTIONS"))
	child.Cancel = func() error { return child.Process.Signal(syscall.SIGTERM) }
	child.WaitDelay = 15 * time.Second
	runErr := child.Run()
	deadline, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := server.Shutdown(deadline); err != nil {
		return err
	}
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if runErr != nil && ctx.Err() == nil {
		return runErr
	}
	if captureErr != nil {
		return captureErr
	}
	if record && !recorded {
		return errors.New("no complete OAuth flow observed; use a single Node server with global fetch and a code callback")
	}
	return nil
}
