package cmd

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/doomerlabs/doomer/pkg/adversarylabs"
)

func TestDoubleTransferPinsContentAndRejectsOverwrite(t *testing.T) {
	store := isolate(t)
	var data []byte
	var version string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer isolated-account" || r.URL.Path != "/api/v1/test/doubles/example" {
			t.Error("bad transfer request")
			w.WriteHeader(401)
			return
		}
		if r.Method == "POST" {
			data, _ = io.ReadAll(r.Body)
			if bytes.Contains(data, []byte("isolated-account")) {
				t.Error("token in package")
			}
			version = fmt.Sprintf("%x", sha256.Sum256(data))
		} else if r.URL.Query().Get("version") != version {
			t.Error("missing version")
		}
		w.Header().Set("X-Doomer-Version", version)
		if r.Method == "GET" {
			_, _ = w.Write(data)
		}
	}))
	defer server.Close()
	api := server.URL + "/api"
	t.Setenv("DOOMER_API_URL", api)
	if err := store.SetAuth(adversarylabs.AuthKey(api, "default"), adversarylabs.Auth{Token: "isolated-account"}); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	dir := ".doomer/doubles/example/recordings"
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	source := "version: doomer.test/v1\nrequest: {method: GET, path: /}\nresponses: [{status: 200}]\n"
	if err := os.WriteFile(filepath.Join(dir, "root.yaml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := execute(t, "", "test", "upload", "example")
	if err != nil || !strings.Contains(out, "/test/doubles/example?version="+version) {
		t.Fatal(out, err)
	}
	dest := t.TempDir()
	download := func() error {
		_, err := execute(t, "", "test", "download", "example", "--dir", dest, "--version", version)
		return err
	}
	if err := download(); err != nil {
		t.Fatal(err)
	}
	if err := download(); err == nil {
		t.Error("overwrote existing double")
	}
	result, err := os.ReadFile(filepath.Join(dest, "example/recordings/root.yaml"))
	if err != nil || string(result) != source {
		t.Fatal(err, string(result))
	}
}
