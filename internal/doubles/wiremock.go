package doubles

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Reject unsupported WireMock options rather than broadening a stub's match.
type mapping struct {
	ID, UUID, Name string
	Persistent     bool
	Metadata       json.RawMessage
	Request        struct {
		Method, URL, URLPath string
		Headers              map[string]struct{ EqualTo *string }
	}
	Response struct {
		Status                 int
		JSONBody               json.RawMessage
		Body                   *string
		Headers                map[string]string
		FixedDelayMilliseconds int64
	}
}

func convertMapping(file string, data []byte) (Interaction, error) {
	var m mapping
	if err := decode(file, data, &m); err != nil {
		return Interaction{}, err
	}
	r := m.Request
	if !validMethod(r.Method) {
		return Interaction{}, errors.New("WireMock mapping requires an explicit GET, HEAD, OPTIONS, POST, PUT, PATCH or DELETE method; ANY and omitted methods are unsupported")
	}
	if (r.URL == "") == (r.URLPath == "") {
		return Interaction{}, errors.New("expected either url or urlPath")
	}
	req := Request{Method: r.Method, Path: r.URLPath, IgnoreQuery: r.URLPath != "", Headers: map[string]string{}}
	if r.URL != "" {
		u, err := url.ParseRequestURI(r.URL)
		if err != nil || u.Host != "" || u.Scheme != "" {
			return Interaction{}, errors.New("expected relative WireMock URL")
		}
		req.Path, req.Query = u.EscapedPath(), u.RawQuery
	}
	for key, matcher := range r.Headers {
		if matcher.EqualTo == nil {
			return Interaction{}, errors.New("expected header equalTo")
		}
		req.Headers[key] = *matcher.EqualTo
	}
	res := Response{Status: m.Response.Status, Headers: m.Response.Headers, Body: m.Response.JSONBody, Text: m.Response.Body}
	if ms := m.Response.FixedDelayMilliseconds; ms != 0 {
		if ms < 0 || ms > time.Hour.Milliseconds() {
			return Interaction{}, errors.New("fixed delay outside 0–3600000 ms")
		}
		res.Delay = (time.Duration(ms) * time.Millisecond).String()
	}
	if res.Status == 0 {
		res.Status = 200
	}
	i := Interaction{Version: Version, Request: req, Responses: []Response{res}}
	return i, i.validate()
}

func Import(dir, source string) error {
	files := Files{}
	children, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	total := 0
	for _, child := range children {
		file := child.Name()
		info, err := child.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > MaxFile || !strings.HasSuffix(file, ".json") {
			return fmt.Errorf("expected a directory of WireMock mapping JSON files, found %s", file)
		}
		data, err := os.ReadFile(filepath.Join(source, file))
		if err != nil {
			return err
		}
		interaction, err := convertMapping(file, data)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		encoded, err := encode(interaction)
		if err != nil {
			return err
		}
		total += len(encoded)
		if total > MaxBundle {
			return errors.New("double exceeds 16 MiB")
		}
		files["recordings/"+file] = string(encoded)
	}
	return Install(dir, files)
}
