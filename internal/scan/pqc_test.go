package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/doomerlabs/doomer/pkg/adversarylabs"
	"github.com/doomerlabs/doomer/pkg/sourcesnapshot"
)

type pqcTestTransport func(*http.Request) (*http.Response, error)

func (transport pqcTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestPQCExplanationRetainsCompletedBatchesWhenFireworksStops(t *testing.T) {
	var calls int
	client := &http.Client{Transport: pqcTestTransport(func(request *http.Request) (*http.Response, error) {
		calls++
		var payload struct {
			MaxTokens      int  `json:"max_tokens"`
			Stream         bool `json:"stream"`
			ResponseFormat struct {
				Type string `json:"type"`
			} `json:"response_format"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if payload.MaxTokens != pqcExplanationTokens || payload.ResponseFormat.Type != "json_object" || !payload.Stream {
			t.Fatalf("unexpected Fireworks request options: %+v", payload)
		}
		finish, content := "length", `{"explanations": [`
		if calls == 1 {
			var entries []string
			for i := 1; i <= 6; i++ {
				entries = append(entries, fmt.Sprintf(`{"id":%d,"group":"other_signatures","evidence":"The code signs.","risk":"A signature could be forged."}`, i))
			}
			finish, content = "stop", `{"explanations":[`+strings.Join(entries, ",")+`]}`
		}
		response := fmt.Sprintf("data: "+`{"choices":[{"finish_reason":%q,"delta":{"role":"assistant","content":%q}}]}`+"\n\ndata: [DONE]\n\n", finish, content)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}
	model := Model{
		Name: "accounts/fireworks/models/glm-5p3-flash", provider: "openai-compatible",
		endpoint: "https://api.fireworks.ai/inference/v1/chat/completions", http: client,
	}
	leads := make([]PQCLead, 7)
	for i := range leads {
		leads[i] = PQCLead{ID: i + 1, Path: "sign.go", Side: "head", Line: 2}
	}
	explanations, err := model.ExplainPQC(context.Background(), sourcesnapshot.ScanSnapshot{Scope: "tree"}, leads, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "finish_reason=length") || !strings.Contains(err.Error(), "8192 tokens") {
		t.Fatalf("unexpected finish reason: %v", err)
	}
	if calls != 2 || len(explanations) != 6 || explanations[5].Lead.ID != 6 {
		t.Fatalf("expected six completed explanations from the first batch, got %+v", explanations)
	}
}

func TestPQCStreamingUsesAnIdleTimeout(t *testing.T) {
	const idle = 10 * time.Second
	for _, stall := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			writerDone := make(chan struct{})
			defer func() { <-writerDone }()
			client := &http.Client{Transport: pqcTestTransport(func(request *http.Request) (*http.Response, error) {
				reader, writer := io.Pipe()
				stop := context.AfterFunc(request.Context(), func() {
					writer.CloseWithError(request.Context().Err())
				})
				go func() {
					defer close(writerDone)
					defer stop()
					defer writer.Close()
					for i := range 4 {
						delta := ": keepalive"
						if !stall || i == 0 {
							delta = `data: {"choices":[{"delta":{"reasoning_content":"work"}}]}`
						}
						if _, err := fmt.Fprint(writer, delta+"\n\n"); err != nil {
							return
						}
						select {
						case <-time.After(6 * time.Second):
						case <-request.Context().Done():
							return
						}
					}
					fmt.Fprint(writer, "data: "+`{"choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}]}`+"\n\n")
				}()
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
			})}
			model := Model{endpoint: "http://localhost/chat/completions", http: client}
			start := time.Now()
			var received bool
			answer, err := model.streamCompletion(t.Context(), nil, pqcExplanationTokens, idle, func() { received = true })
			if stall {
				if err == nil || !strings.Contains(err.Error(), "stopped streaming output for 10s") || time.Since(start) != idle || !received {
					t.Fatalf("keepalive reset the idle timer: %v after %s", err, time.Since(start))
				}
			} else if err != nil || answer != "answer" || time.Since(start) <= 2*idle || !received {
				t.Fatalf("active stream failed after %s: %q, %v", time.Since(start), answer, err)
			}
		})
	}
}

func TestPQCStreamingTimesOutWaitingForHeaders(t *testing.T) {
	const idle = 90 * time.Second
	synctest.Test(t, func(t *testing.T) {
		client := &http.Client{Transport: pqcTestTransport(func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()
			return nil, request.Context().Err()
		})}
		model := Model{endpoint: "http://localhost/chat/completions", http: client}
		start := time.Now()
		_, err := model.streamCompletion(t.Context(), nil, pqcExplanationTokens, idle, nil)
		if err == nil || !strings.Contains(err.Error(), "sent no output") || time.Since(start) != idle {
			t.Fatalf("expected the configured idle limit before receiving headers, got %v after %s", err, time.Since(start))
		}
	})
}

func TestPQCStreamingDistinguishesConnectionFailures(t *testing.T) {
	t.Run("DNS", func(t *testing.T) {
		model := Model{endpoint: "https://example.com/private-provider-path", http: &http.Client{
			Transport: pqcTestTransport(func(request *http.Request) (*http.Response, error) {
				return nil, &net.DNSError{Err: "private-resolver", Name: request.URL.Host}
			}),
		}}
		_, err := model.streamCompletion(t.Context(), nil, pqcExplanationTokens, time.Second, nil)
		if err == nil || err.Error() != "Quick model stream request failed: DNS lookup failed" {
			t.Fatalf("expected redacted DNS diagnostic, got %v", err)
		}
	})
	t.Run("interrupted body", func(t *testing.T) {
		reader, writer := io.Pipe()
		go func() {
			fmt.Fprint(writer, "data: "+`{"choices":[{"delta":{"content":"partial"}}]}`+"\n\n")
			writer.CloseWithError(io.ErrUnexpectedEOF)
		}()
		model := Model{endpoint: "http://localhost/chat/completions", http: &http.Client{
			Transport: pqcTestTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
			}),
		}}
		_, err := model.streamCompletion(t.Context(), nil, pqcExplanationTokens, time.Second, nil)
		if err == nil || !strings.Contains(err.Error(), "stream read failed: connection closed unexpectedly") {
			t.Fatalf("expected interrupted-stream diagnostic, got %v", err)
		}
	})
}

func TestScanSourceFilesDistinguishesMissingFromEmpty(t *testing.T) {
	manifest := sourcesnapshot.Manifest{
		Target: []sourcesnapshot.Entry{{Path: "empty.go", Hash: "empty"}},
		Blobs:  map[string][]byte{"empty": nil},
	}
	if _, err := sourceFiles(manifest); err != nil {
		t.Fatalf("present empty blob was rejected: %v", err)
	}
	delete(manifest.Blobs, "empty")
	if _, err := sourceFiles(manifest); err == nil || !strings.Contains(err.Error(), "source unavailable") {
		t.Fatalf("missing blob was not reported: %v", err)
	}
}

func TestPQCRelatedSourceUsesCapturedSideAndDistantCallSites(t *testing.T) {
	base := `import "crypto/ed25519"` + strings.Repeat("\n", 24) + "ed25519.Verify(baseKey, data, signature)"
	head := strings.ReplaceAll(base, "baseKey", "headKey")
	tools := scanTools{sources: map[string]map[string][]byte{
		"base": {"sign.go": []byte(base)}, "head": {"sign.go": []byte(head)},
	}}
	lead := PQCLead{Path: "sign.go", Side: "base", Line: 1}
	excerpts := pqcRelatedSource(tools, lead, pqcOperationLines(tools.sources[lead.Side][lead.Path]))
	if len(excerpts) != 1 || !strings.Contains(excerpts[0], "25 ed25519.Verify(baseKey") || strings.Contains(excerpts[0], "headKey") {
		t.Fatalf("expected distant operation on the captured base side, got %q", excerpts)
	}
}

func TestPQCGroupDedupesLocationsAndPreservesBothSides(t *testing.T) {
	groups := GroupPQCExplanations([]PQCExplanation{
		{Group: "jwt", Lead: PQCLead{ID: 1, Path: "auth.go", Line: 3, Side: "head"}},
		{Group: "jwt", Lead: PQCLead{ID: 2, Path: "auth.go", Line: 3, Side: "head", Severity: "warning"}},
		{Group: "jwt", Lead: PQCLead{ID: 3, Path: "auth.go", Line: 3, Side: "base"}},
	})
	if len(groups) != 1 || len(groups[0].LeadIDs) != 3 || len(groups[0].Locations) != 2 || !groups[0].Locations[0].Warning || groups[0].Locations[1].Side != "base" {
		t.Fatalf("wrong grouped locations: %+v", groups)
	}
}

func TestPQCExplanationCacheChecksFileContentAndReanchorsLeadIDs(t *testing.T) {
	var batches [][]int
	model := Model{endpoint: "http://localhost/chat/completions", http: &http.Client{Transport: pqcTestTransport(func(request *http.Request) (*http.Response, error) {
		var body struct{ Messages []message }
		var payload struct{ Leads []PQCLead }
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(body.Messages[1].Content), &payload); err != nil {
			t.Fatal(err)
		}
		var ids []int
		var values []string
		for _, lead := range payload.Leads {
			ids = append(ids, lead.ID)
			values = append(values, fmt.Sprintf(`{"id":%d,"group":"jwt","evidence":"Signs a JWT.","risk":"A signature could be forged."}`, lead.ID))
		}
		batches = append(batches, ids)
		answer := `{"explanations":[` + strings.Join(values, ",") + `]}`
		response := fmt.Sprintf("data: "+`{"choices":[{"finish_reason":"stop","delta":{"content":%q}}]}`+"\n\n", answer)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}}
	snapshot := sourcesnapshot.ScanSnapshot{Scope: "tree", Manifest: sourcesnapshot.Manifest{Target: []sourcesnapshot.Entry{
		{Path: "removed.go", Hash: "a"}, {Path: "changed.go", Hash: "b"}, {Path: "stable.go", Hash: "c"},
	}, Blobs: map[string][]byte{"a": {}, "b": {}, "c": {}, "new": {}}}}
	leads := []PQCLead{{ID: 1, Path: "removed.go", Line: 1, Side: "head"}, {ID: 2, Path: "changed.go", Line: 1, Side: "head"}, {ID: 3, Path: "stable.go", Line: 1, Side: "head"}}
	cache := map[string]adversarylabs.ScanExplanation{}
	if _, err := model.ExplainPQC(t.Context(), snapshot, leads, cache, nil); err != nil || len(cache) != 3 {
		t.Fatalf("could not seed cache: %v", err)
	}
	snapshot.Manifest.Target = snapshot.Manifest.Target[1:]
	snapshot.Manifest.Target[0].Hash = "new"
	leads = leads[1:]
	leads[0].ID, leads[1].ID = 1, 2
	explanations, err := model.ExplainPQC(t.Context(), snapshot, leads, cache, nil)
	if err != nil || len(explanations) != 2 || len(cache) != 2 || len(batches) != 2 || len(batches[1]) != 1 || batches[1][0] != 1 || explanations[1].Lead.ID != 2 {
		t.Fatalf("wanted one refreshed explanation and a reanchored cache hit: %+v, batches %v, %v", explanations, batches, err)
	}
	snapshot.Manifest.Blobs = nil
	explanations, err = model.ExplainPQC(t.Context(), snapshot, leads, cache, nil)
	if err != nil || len(explanations) != 2 || len(batches) != 2 {
		t.Fatalf("all-cache-hit explanation should not read source or call the model: %+v, batches %v, %v", explanations, batches, err)
	}
}
