package doubles

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// The order is part of the recording. Ports can be reassigned when serving
// without changing a fixture or following a redirect to the original service.
type origins []string

func (o origins) validate() error {
	if len(o) > 32 {
		return errors.New("at most 32 upstreams per double")
	}
	for i, v := range o {
		if Origin(v) != nil || strings.HasSuffix(v, "/") || slices.Contains(o[:i], v) {
			return errors.New("expected distinct HTTP(S) origins without trailing slashes")
		}
	}
	return nil
}

// Direct http.Handler users may bind any port. A request Host header is
// client-controlled and cannot be used to build a redirect destination.
func listenerPort(r *http.Request) int {
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok {
		return addr.Port
	}
	return 0
}

func (o origins) endpoints(name, host string, port int, handler func(string, int) http.Handler) []Endpoint {
	var eps []Endpoint
	if len(o) == 0 {
		o = origins{""}
	}
	for i, origin := range o {
		label := name
		if origin != "" {
			label += " [" + origin + "]"
		}
		h := handler(origin, port)
		if port == 0 && len(o) == 1 {
			h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler(origin, listenerPort(r)).ServeHTTP(w, r)
			})
		}
		eps = append(eps, Endpoint{Name: label, Address: net.JoinHostPort(host, strconv.Itoa(port+i)), Handler: h})
	}
	return eps
}

func (r *Recorder) Endpoints(name string, port int) []Endpoint {
	return r.origins.endpoints(name, "127.0.0.1", port, func(origin string, base int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, in *http.Request) { r.record(w, in, origin, base) })
	})
}

func (s *Service) Endpoints(host string, port int) []Endpoint {
	return s.entries[0].Origins.endpoints(s.name, host, port, func(origin string, base int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, in *http.Request) { s.serve(w, in, origin, base) })
	})
}

// Resolve relative redirects at the upstream, but send the client to the
// corresponding local endpoint. Only a fixed HTTP loopback callback can leave
// the configured set. Never derive a destination host from an incoming Host.
func redirectURL(base *url.URL, raw string) (*url.URL, error) {
	u, err := base.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.Opaque != "" || strings.ContainsAny(raw, "\r\n\\") {
		return nil, errors.New("invalid or unsupported redirect")
	}
	if _, err = url.ParseQuery(u.RawQuery); err != nil {
		return nil, errors.New("invalid redirect parameters")
	}
	return u, nil
}

func (o origins) localRedirect(raw string, port int) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || strings.ContainsAny(raw, "\r\n\\") {
		return "", errors.New("invalid redirect")
	}
	if idx := slices.Index(o, u.Scheme+"://"+u.Host); idx >= 0 {
		if port <= 0 || port+idx > 65535 {
			return "", errors.New("redirect needs a valid local listener port")
		}
		u.Scheme = "http"
		u.Host = fmt.Sprintf("127.0.0.1:%d", port+idx)
	} else if u.Scheme != "http" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		return "", errors.New("unmapped redirect destination; include its origin with --upstream")
	}
	return u.String(), nil
}

func (i Interaction) routes() origins {
	if len(i.Origins) > 0 {
		return i.Origins
	}
	if i.Upstream != "" {
		return origins{strings.TrimRight(i.Upstream, "/")}
	}
	return nil
}
