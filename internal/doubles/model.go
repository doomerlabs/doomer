package doubles

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const Version = "doomer.test/v1"
const MaxBody = 4 << 20
const MaxFile = 8 << 20
const MaxBundle = 16 << 20

var namePattern = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,95}$")

func CheckName(name string) error {
	if !namePattern.MatchString(name) || !filepath.IsLocal(name) {
		return fmt.Errorf("invalid double or interaction name %q", name)
	}
	return nil
}

type Request struct {
	Method      string            `json:"method"`
	Bearer      string            `json:"bearer,omitempty"`
	Form        url.Values        `json:"form,omitempty"`
	Path        string            `json:"path"`
	Query       string            `json:"query,omitempty"`
	IgnoreQuery bool              `json:"ignoreQuery,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Body        json.RawMessage   `json:"body,omitempty"`
}
type Response struct {
	Status     int               `json:"status"`
	Redirect   string            `json:"redirect,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       json.RawMessage   `json:"body,omitempty"`
	Text       *string           `json:"text,omitempty"`
	Delay      string            `json:"delay,omitempty"`
	Disconnect bool              `json:"disconnect,omitempty"`
}
type Rules struct {
	Headers map[string]string `json:"headers,omitempty"`
	Body    map[string]string `json:"body,omitempty"`
}
type Interaction struct {
	Version     string     `json:"version"`
	Dynamic     bool       `json:"dynamic,omitempty"`
	Origins     origins    `json:"origins,omitempty"`
	Kind        string     `json:"kind,omitempty"`
	SizeMiB     int        `json:"sizeMiB,omitempty"`
	Commits     int        `json:"commits,omitempty"`
	RedirectURI string     `json:"redirectURI,omitempty"`
	Upstream    string     `json:"upstream,omitempty"`
	RecordedAt  string     `json:"recordedAt,omitempty"`
	Request     Request    `json:"request"`
	Responses   []Response `json:"responses"`
	Compare     *Rules     `json:"compare,omitempty"`
}
type Override struct {
	Version   string     `json:"version"`
	Responses []Response `json:"responses"`
}

type Entry struct {
	ID, File string
	Interaction
	Override *Override
}
type Files map[string]string

func Origin(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return errors.New("upstream must be an HTTP(S) origin without credentials, paths or query")
	}
	return nil
}

func decode(file string, data []byte, dest any) error {
	if strings.HasSuffix(file, ".yaml") {
		var value any
		d := yaml.NewDecoder(bytes.NewReader(data))
		if err := d.Decode(&value); err != nil {
			return errors.New("invalid YAML")
		}
		if d.Decode(new(any)) != io.EOF {
			return errors.New("expected one YAML document")
		}
		var err error
		data, err = json.Marshal(value)
		if err != nil {
			return errors.New("YAML must represent JSON-compatible data")
		}
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return fmt.Errorf("invalid document: %w", err)
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("unexpected trailing data")
	}
	return nil
}

func validateResponses(list []Response) error {
	if len(list) == 0 {
		return errors.New("responses cannot be empty")
	}
	for _, r := range list {
		if r.Status < 200 || r.Status > 599 || r.Text != nil && r.Body != nil {
			return errors.New("expected status 200–599 and at most one of body or text")
		}
		if r.Delay != "" {
			if d, err := time.ParseDuration(r.Delay); err != nil || d < 0 || d > time.Hour {
				return errors.New("invalid delay")
			}
		}
		if err := safeFields(r.Headers, nil); err != nil {
			return err
		}
	}
	return nil
}
func (i Interaction) validate() error {
	if i.Version != Version {
		return fmt.Errorf("expected version %s", Version)
	}
	if i.Kind != "" {
		if i.Dynamic || len(i.Origins) > 0 || i.Request.Form != nil || i.Request.Bearer != "" {
			return errors.New("HTTP fields on provider")
		}
		return i.validateProvider()
	}
	if i.SizeMiB != 0 || i.Commits != 0 || i.RedirectURI != "" {
		return errors.New("provider fields require a kind")
	}
	if i.Upstream != "" {
		if err := Origin(i.Upstream); err != nil {
			return err
		}
	}
	if len(i.Origins) > 0 {
		if err := i.Origins.validate(); err != nil {
			return err
		}
		if !slices.Contains(i.Origins, i.Upstream) {
			return errors.New("unknown upstream")
		}
	}
	r := i.Request
	if r.Form != nil && (r.Body != nil || len(r.Form) == 0) {
		return errors.New("expected nonempty form without body")
	}
	if r.Bearer != "" && !i.Dynamic {
		return errors.New("bearer requires dynamic matching")
	}
	if !strings.HasPrefix(r.Path, "/") || strings.ContainsAny(r.Path, "?#\r\n") || !validMethod(r.Method) {
		return errors.New("invalid request path or method")
	}
	if _, err := url.ParseRequestURI(r.Path); err != nil {
		return errors.New("invalid request path")
	}
	if _, err := url.ParseQuery(r.Query); err != nil {
		return err
	}
	if r.IgnoreQuery && r.Query != "" {
		return errors.New("ignoreQuery conflicts with query")
	}
	if err := safeFields(r.Headers, nil); err != nil {
		return err
	}
	if err := i.validateTemplates(); err != nil {
		return err
	}
	if i.Compare != nil {
		if err := i.Compare.validate(); err != nil {
			return err
		}
	}
	return validateResponses(i.Responses)
}

func readDir(dir string) (Files, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("expected a directory, got %q", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	files := Files{}
	total := 0
	for _, folder := range []string{"recordings", "overrides"} {
		info, err := root.Lstat(folder)
		if errors.Is(err, os.ErrNotExist) && folder == "overrides" {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("expected directory %s", folder)
		}
		children, err := os.ReadDir(filepath.Join(dir, folder))
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			if strings.HasPrefix(child.Name(), ".") {
				continue
			}
			file := folder + "/" + child.Name()
			info, err := root.Lstat(file)
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() || info.Size() > MaxFile || info.Size() > int64(MaxBundle-total) {
				return nil, fmt.Errorf("invalid or oversized file %s", file)
			}
			data, err := root.ReadFile(file)
			if err != nil {
				return nil, err
			}
			total += len(data)
			files[file] = string(data)
		}
	}
	return files, nil
}

func Read(dir string) (Files, []Entry, error) {
	files, err := readDir(dir)
	if err != nil {
		return nil, nil, err
	}
	entries, err := Parse(files)
	return files, entries, err
}
func Parse(files Files) ([]Entry, error) {
	entries := []Entry{}
	overrides := map[string]*Override{}
	seen := map[string]bool{}
	requests := map[string]string{}
	total := 0
	for file, source := range files {
		folder, base, ok := strings.Cut(file, "/")
		ext := filepath.Ext(base)
		id := strings.TrimSuffix(base, ext)
		total += len(source)
		if !ok || (folder != "recordings" && folder != "overrides") || (ext != ".json" && ext != ".yaml") || CheckName(id) != nil || total > MaxBundle || len(source) > MaxFile {
			return nil, fmt.Errorf("invalid or oversized fixture %q", file)
		}
		key := strings.ToLower(folder + "/" + id)
		if seen[key] {
			return nil, fmt.Errorf("duplicate fixture %s", file)
		}
		seen[key] = true
		if folder == "overrides" {
			o := new(Override)
			if err := decode(file, []byte(source), o); err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			if o.Version != Version || validateResponses(o.Responses) != nil {
				return nil, fmt.Errorf("%s: invalid override", file)
			}
			overrides[id] = o
			continue
		}
		e := Entry{ID: id, File: file}
		if err := decode(file, []byte(source), &e.Interaction); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if err := e.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		key = e.key()
		if prev, exists := requests[key]; exists {
			return nil, fmt.Errorf("%s and %s have the same request; combine responses in one file", file, prev)
		}
		requests[key] = file
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		return nil, errors.New("no recordings")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	for n := range entries {
		if !slices.Equal(entries[n].Origins, entries[0].Origins) {
			return nil, errors.New("inconsistent ordered origins in recordings")
		}
		if entries[n].Kind != "" && (len(entries) != 1 || len(overrides) != 0) {
			return nil, errors.New("a generated double requires exactly one recipe and no overrides")
		}
		id := entries[n].ID
		entries[n].Override = overrides[id]
		if o := entries[n].Override; o != nil {
			i := entries[n].Interaction
			i.Responses = o.Responses
			if err := i.validate(); err != nil {
				return nil, fmt.Errorf("override %s: %w", id, err)
			}
		}
		delete(overrides, id)
	}
	if len(overrides) > 0 {
		return nil, errors.New("override without a recording")
	}
	if err := validateReferences(entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	if buf.Len() > MaxFile {
		return nil, errors.New("recording too large")
	}
	return buf.Bytes(), nil
}

func save(path string, data []byte, original *string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if original == nil {
		return os.Link(f.Name(), path)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(before) != *original {
		return fmt.Errorf("%s changed during operation", path)
	}
	return os.Rename(f.Name(), path)
}

// Install publishes a fully validated double only after every file is written.
func Install(dir string, files Files) error {
	if _, err := Parse(files); err != nil {
		return err
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("destination already exists or cannot be accessed: %s", dir)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".install-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	for file, data := range files {
		path := filepath.Join(tmp, file)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			return err
		}
	}
	return os.Rename(tmp, dir)
}

func (i Interaction) key() string {
	r := i.Request
	values, _ := url.ParseQuery(r.Query)
	query := values.Encode()
	headers := map[string]string{}
	for k, v := range r.Headers {
		headers[http.CanonicalHeaderKey(k)] = v
	}
	parts := []any{r.Method, r.Path, query, r.IgnoreQuery, headers, canonical(r.Body)}
	if len(i.Origins) > 0 {
		parts = append(parts, i.Upstream)
	}
	if r.Form != nil || r.Bearer != "" {
		parts = append(parts, r.Form, r.Bearer)
	}
	data, _ := json.Marshal(parts)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
func canonical(body json.RawMessage) string {
	if body == nil {
		return ""
	}
	var v any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return ""
	}
	data, _ := json.Marshal(v)
	return string(data)
}
func validMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

func (files Files) Digest() string {
	data, _ := json.Marshal(files) // Files contains only string keys and values.
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
