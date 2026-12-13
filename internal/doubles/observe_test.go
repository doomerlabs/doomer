package doubles

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestObserveOneLocalBatch(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := filepath.Join(".doomer", "doubles", "login")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- Observe(ctx, dir, io.Discard) }()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		for {
			conn, err := (&net.Dialer{}).DialContext(ctx, "unix", ".doomer/record.sock")
			if err == nil {
				return conn, nil
			}
			select {
			case err := <-finished:
				return nil, err
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}}
	defer transport.CloseIdleConnections()
	batch := `[
 {"upstream":"https://issuer.test","request":{"method":"POST","path":"/token","form":{"code":["example-value"]}},"response":{"status":200,"body":{"access_token":"sample-alias"}}},
 {"upstream":"https://profile.test","request":{"method":"GET","path":"/me","bearer":"sample-alias"},"response":{"status":200,"body":{"verified":true}}}
 ]`
	req, err := http.NewRequestWithContext(ctx, "POST", "http://localhost/observations", strings.NewReader(batch))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 201 {
		t.Fatal(response.StatusCode)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(".doomer/record.sock"); !os.IsNotExist(err) {
		t.Fatal("socket still active")
	}
	files, entries, err := Read(dir)
	if err != nil || len(entries) != 2 {
		t.Fatal(err)
	}
	data, _ := json.Marshal(files)
	if strings.Contains(string(data), "example-value") || strings.Contains(string(data), "sample-alias") {
		t.Fatal("raw values saved")
	}
	s := NewService("login", entries, Faults{}, 0, io.Discard)
	eps := s.Endpoints("127.0.0.1", 4101)
	w := exchange(eps[0].Handler, "POST", "/token", "code=new", "")
	var token map[string]string
	if json.Unmarshal(w.Body.Bytes(), &token) != nil || token["access_token"] == "" {
		t.Fatal(w.Body)
	}
	if w := exchange(eps[1].Handler, "GET", "/me", "", token["access_token"]); w.Code != 200 {
		t.Fatal(w.Body)
	}
}

func TestRejectIncompleteObservation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "double")
	_, err := installObservations(dir, []byte(`[
 {"upstream":"https://issuer.test","request":{"method":"GET","path":"/"},"response":{"status":200}},
 {"upstream":"https://issuer.test","request":{"method":"GET","path":"/other"},"response":{"status":999}}
 ]`))
	if err == nil {
		t.Fatal("accepted invalid observation")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("partial double installed")
	}
}
