package doubles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Faults struct {
	FailureRate    float64       `json:"failureRate" yaml:"failureRate"`
	FailureCode    int           `json:"failureCode" yaml:"failureCode"`
	DisconnectRate float64       `json:"disconnectRate" yaml:"disconnectRate"`
	Latency        time.Duration `json:"latency" yaml:"latency"`
	Jitter         time.Duration `json:"jitter" yaml:"jitter"`
	Bandwidth      int64         `json:"bandwidth" yaml:"bandwidth"`
	CutAfter       int64         `json:"cutAfter" yaml:"cutAfter"`
}

func (f Faults) Validate() error {
	if math.IsNaN(f.FailureRate) || math.IsNaN(f.DisconnectRate) || f.FailureRate < 0 || f.DisconnectRate < 0 || f.FailureRate+f.DisconnectRate > 1 {
		return errors.New("fault probabilities must be nonnegative and sum to at most 1")
	}
	if f.FailureCode < 400 || f.FailureCode > 599 {
		return errors.New("failure-code must be 400–599")
	}
	if f.Latency < 0 || f.Jitter < 0 || f.Latency > time.Hour || f.Jitter > time.Hour || f.Bandwidth < 0 || f.CutAfter < 0 {
		return errors.New("expected 0–1h delays and nonnegative bytes per second")
	}
	return nil
}

type Service struct {
	provider      http.Handler
	resetProvider func()
	name          string
	entries       []Entry
	mu            sync.Mutex
	faults        Faults
	seed          int64
	serial        uint64
	rng           *rand.Rand
	cursor        map[string]int
	issued        map[string]issuedValue
	logs          []string
	logCount      uint64
	hits, misses  uint64
	out           io.Writer
}

func NewService(name string, entries []Entry, faults Faults, seed int64, out io.Writer) *Service {
	s := &Service{name: name, entries: entries, faults: faults, seed: seed, out: out}
	s.reset()
	return s
}
func (s *Service) reset() {
	if s.resetProvider != nil {
		s.resetProvider()
	}
	s.serial = 0
	s.cursor = map[string]int{}
	s.issued = map[string]issuedValue{}
	s.rng = rand.New(rand.NewSource(s.seed))
	s.logs = nil
	s.hits, s.misses = 0, 0
}
func (s *Service) Counts() (hits, misses uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits, s.misses
}

func (s *Service) log(line string) {
	fmt.Fprintln(s.out, s.name, line)
	if len(s.logs) >= 500 {
		s.logs = s.logs[1:]
	}
	s.logs = append(s.logs, line)
	s.logCount++
}

func (s *Service) match(req *http.Request, body []byte, origin string) (*Entry, *bindings, error) {
	query, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil {
		return nil, nil, errors.New("invalid query")
	}
	_, staticErr := queryKey(req.URL.RawQuery)
	var sameMethod, samePath bool
	var matched *Entry
	var selected *bindings
	for n := range s.entries {
		e := &s.entries[n]
		if len(e.Origins) > 0 && e.Upstream != origin {
			continue
		}
		sameMethod = sameMethod || e.Request.Method == req.Method
		samePath = samePath || (e.Request.Method == req.Method && (e.Dynamic || e.Request.Path == req.URL.EscapedPath()))
		if !e.Dynamic && staticErr != nil {
			continue
		}
		b, ok := s.matches(e, req, body, query)
		if !ok {
			continue
		}
		if matched != nil {
			return nil, nil, fmt.Errorf("ambiguous recordings: %s and %s", matched.ID, e.ID)
		}
		matched, selected = e, b
	}
	if matched == nil {
		if !sameMethod {
			return nil, nil, errors.New("no recording for this method on the selected origin")
		}
		if !samePath {
			return nil, nil, errors.New("no matching path for this method; check test inspect")
		}
		return nil, nil, errors.New("check path variables, parameters, headers and body against test inspect")
	}
	return matched, selected, nil
}

// All sequence advancement and fault decisions happen under one lock. Network
// delays and response delivery never block other requests or the control API.
func (s *Service) next(req *http.Request, body []byte, origin string, port int) (Response, time.Duration, Faults, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := &s.entries[0]
	var b *bindings
	if s.provider != nil && !providerRoute(e.Kind, req) {
		s.misses++
		s.log("MISS " + req.Method + " unknown " + e.Kind + " route")
		return Response{}, 0, Faults{}, errors.New("unknown provider route")
	}
	if s.provider == nil {
		var err error
		e, b, err = s.match(req, body, origin)
		if err != nil {
			s.misses++
			s.log("MISS " + req.Method + " " + err.Error())
			return Response{}, 0, Faults{}, err
		}
	}
	f := s.faults
	wait := f.Latency
	if f.Jitter > 0 {
		wait += time.Duration(s.rng.Int63n(int64(f.Jitter)))
	}
	var resp Response
	sample := s.rng.Float64()
	switch {
	case sample < f.DisconnectRate:
		resp.Disconnect = true
	case sample < f.DisconnectRate+f.FailureRate:
		resp.Status = f.FailureCode
	case s.provider != nil:
		// Status zero delegates to the protocol handler.
	default:
		responses := e.Responses
		if e.Override != nil {
			responses = e.Override.Responses
		}
		key := e.ID + ":" + b.scope
		idx := s.cursor[key]
		var err error
		resp, err = s.render(e, b, responses[idx], port)
		if err != nil {
			s.misses++
			s.log("MISS cannot render " + e.ID)
			return Response{}, 0, Faults{}, err
		}
		if idx+1 < len(responses) {
			s.cursor[key]++
		}
	}
	delay, _ := time.ParseDuration(resp.Delay)
	status := strconv.Itoa(resp.Status)
	if resp.Disconnect {
		status = "disconnect"
	}
	if resp.Status == 0 && !resp.Disconnect {
		status = "provider"
	}
	s.hits++
	s.log(e.ID + " " + req.Method + " " + status)
	return resp, wait + delay, f, nil
}

func pause(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serve(w, r, s.entries[0].Upstream, listenerPort(r))
}
func (s *Service) serve(w http.ResponseWriter, r *http.Request, origin string, port int) {
	var body []byte
	if s.provider == nil {
		var err error
		body, err = readBody(r.Body)
		if err != nil {
			s.mu.Lock()
			s.misses++
			s.log("MISS request body too large")
			s.mu.Unlock()
			http.Error(w, err.Error(), 413)
			return
		}
	}
	response, delay, faults, err := s.next(r, body, origin, port)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if !pause(r.Context(), delay) {
		return
	}
	if response.Disconnect {
		panic(http.ErrAbortHandler)
	}
	stream := &streamWriter{ResponseWriter: w, ctx: r.Context(), rate: faults.Bandwidth, limit: faults.CutAfter}
	if response.Status == 0 {
		s.provider.ServeHTTP(stream, r)
		if stream.cut {
			panic(http.ErrAbortHandler)
		}
		return
	}
	for key, value := range response.Headers {
		w.Header().Set(key, value)
	}
	if response.Redirect != "" {
		w.Header().Set("Location", response.Redirect)
	}
	data := []byte(response.Body)
	if response.Text != nil {
		data = []byte(*response.Text)
	}
	if response.Body != nil && w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(response.Status)
	if r.Method == "HEAD" {
		return
	}
	if _, err := stream.Write(data); err != nil {
		panic(http.ErrAbortHandler)
	}
}

type streamWriter struct {
	http.ResponseWriter
	ctx               context.Context
	rate, limit, sent int64
	cut               bool
}

func (w *streamWriter) Write(data []byte) (int, error) {
	rate := w.rate
	n := 0
	for len(data) > 0 {
		size := len(data)
		if w.limit > 0 {
			size = int(min(int64(size), w.limit-w.sent))
			if size == 0 {
				w.cut = true
				return n, io.ErrUnexpectedEOF
			}
		}
		if rate > 0 {
			size = min(size, int(min(max(rate/10, 1), 65536)))
			if !pause(w.ctx, time.Duration(size)*time.Second/time.Duration(rate)) {
				return n, w.ctx.Err()
			}
		}
		written, err := w.ResponseWriter.Write(data[:size])
		n += written
		w.sent += int64(written)
		if err != nil {
			return n, err
		}
		data = data[size:]
		if rate > 0 || w.limit > 0 {
			_ = http.NewResponseController(w.ResponseWriter).Flush()
		}
	}
	return n, nil
}

func Control(services map[string]*Service) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	mux.HandleFunc("/doubles/{name}/{action}", func(w http.ResponseWriter, r *http.Request) {
		s := services[r.PathValue("name")]
		if s == nil {
			http.Error(w, "unknown double", 404)
			return
		}
		action := r.PathValue("action")
		if r.Method == "GET" && action == "logs" {
			after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
			s.mu.Lock()
			count := s.logCount
			pending := min(count-min(after, count), uint64(len(s.logs)))
			logs := strings.Join(s.logs[len(s.logs)-int(pending):], "\n")
			s.mu.Unlock()
			w.Header().Set("X-Doomer-Log-Cursor", strconv.FormatUint(count, 10))
			if logs != "" {
				fmt.Fprintln(w, logs)
			}
			return
		}
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "expected JSON POST", 400)
			return
		}
		switch action {
		case "reset":
			s.mu.Lock()
			s.reset()
			s.faults = Faults{FailureCode: 503}
			s.mu.Unlock()
		case "fault":
			f := Faults{FailureCode: 503}
			d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			d.DisallowUnknownFields()
			if d.Decode(&f) != nil || d.Decode(new(any)) != io.EOF || f.Validate() != nil {
				http.Error(w, "invalid faults", 400)
				return
			}
			s.mu.Lock()
			s.faults = f
			s.mu.Unlock()
		default:
			http.Error(w, "unknown action", 404)
			return
		}
		w.WriteHeader(204)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if (host != "127.0.0.1" && host != "localhost") || r.Header.Get("Origin") != "" {
			http.Error(w, "local control only", 403)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type Endpoint struct {
	Name, Address string
	Handler       http.Handler
}

func Run(ctx context.Context, endpoints []Endpoint, out io.Writer) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	servers := make([]*http.Server, 0, len(endpoints))
	listeners := make([]net.Listener, 0, len(endpoints))
	for _, ep := range endpoints {
		l, err := net.Listen("tcp", ep.Address)
		if err != nil {
			return err
		}
		defer l.Close()
		listeners = append(listeners, l)
		servers = append(servers, &http.Server{Handler: ep.Handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: time.Minute, IdleTimeout: time.Minute})
	}
	errs := make(chan error, len(servers))
	for n, srv := range servers {
		fmt.Fprintf(out, "%s http://%s\n", endpoints[n].Name, listeners[n].Addr())
		go func() { errs <- srv.Serve(listeners[n]) }()
	}
	var result error
	select {
	case <-ctx.Done():
	case result = <-errs:
	}
	deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(deadline); err != nil {
			_ = srv.Close()
			result = errors.Join(result, err)
		}
	}
	return result
}
