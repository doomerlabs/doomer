package doubles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

// An instrumented application reports completed, sanitized HTTP exchanges.
// This transport never forwards a request or opens a TCP listener.
type observation struct {
	Upstream string   `json:"upstream"`
	Request  Request  `json:"request"`
	Response Response `json:"response"`
}

func installObservations(dir string, data []byte) (int, error) {
	var batch []observation
	if err := decode("observations.json", data, &batch); err != nil || len(batch) == 0 || len(batch) > 128 {
		return 0, errors.New("expected 1–128 sanitized HTTP exchanges")
	}
	var upstreams []string
	for _, item := range batch {
		if Origin(item.Upstream) != nil {
			return 0, errors.New("invalid observation origin")
		}
		if !slices.Contains(upstreams, item.Upstream) {
			upstreams = append(upstreams, item.Upstream)
		}
	}
	if err := origins(upstreams).validate(); err != nil {
		return 0, err
	}
	// Stage the entire batch. A rejected exchange must never leave a partial
	// double in the discovery directory.
	tmp, err := os.MkdirTemp("", "doomer-observe-*")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(tmp)
	stage := filepath.Join(tmp, "double")
	rec, err := NewHTTPRecorder(stage, RecorderOptions{Upstreams: upstreams, Learn: true}, io.Discard)
	if err != nil {
		return 0, err
	}
	for _, item := range batch {
		if _, err := rec.capture(item.Upstream, item.Request, item.Response, nil); err != nil {
			return 0, err
		}
	}
	files, entries, err := Read(stage)
	if err != nil {
		return 0, err
	}
	return len(entries), Install(dir, files)
}

// Observe consumes one completed app operation from this checkout. The
// socket exists only while the user has explicitly started the recorder.
func Observe(ctx context.Context, dir string, out io.Writer) error {
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return errors.New("choose a new name for the recording")
	}
	if err := os.MkdirAll(".doomer", 0700); err != nil {
		return err
	}
	const socket = ".doomer/record.sock"
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	var once sync.Once
	done := make(chan error, 1)
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/observations" || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "expected POST /observations", 400)
			return
		}
		accepted := false
		once.Do(func() {
			accepted = true
			b, err := readBody(r.Body)
			var count int
			if err == nil {
				count, err = installObservations(dir, b)
			}
			if err != nil {
				http.Error(w, "recording failed", 400)
			} else {
				fmt.Fprintf(out, "Recorded %d interactions in %s\n", count, dir)
				w.WriteHeader(http.StatusCreated)
			}
			done <- err
		})
		if !accepted {
			http.Error(w, "recording already received", 409)
		}
	})}
	fmt.Fprintln(out, "Waiting for one sanitized operation from the local app in this checkout…")
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	var result error
	select {
	case result = <-done:
	case <-ctx.Done():
	case err := <-stopped:
		return err
	}
	deadline, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Join(result, server.Shutdown(deadline))
}
