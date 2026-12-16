package cmd

import (
	"context"

	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/doomerlabs/doomer/internal/doubles"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

type testProject struct {
	Services  map[string]serviceBinding `yaml:"services"`
	Scenarios map[string]testScenario   `yaml:"scenarios"`
}
type serviceBinding struct {
	Double string   `yaml:"double"`
	Env    string   `yaml:"env"`
	Envs   []string `yaml:"envs"`
	SHA256 string   `yaml:"sha256"`
}
type testScenario struct {
	Services []string                  `yaml:"services"`
	Faults   map[string]doubles.Faults `yaml:"faults"`
}
type testResult struct {
	Service   string         `json:"service"`
	Double    string         `json:"double"`
	Kind      string         `json:"kind"`
	SHA256    string         `json:"sha256"`
	Variables []string       `json:"variables"`
	Hits      uint64         `json:"hits"`
	Misses    uint64         `json:"misses"`
	Faults    doubles.Faults `json:"faults"`
}
type testReport struct {
	Version  string       `json:"version"`
	Scenario string       `json:"scenario"`
	Seed     int64        `json:"seed"`
	Strict   bool         `json:"strict"`
	Passed   bool         `json:"passed"`
	Services []testResult `json:"services"`
}

func fixtureInfo(root, name string) (testResult, []doubles.Entry, error) {
	var info testResult
	if err := doubles.CheckName(name); err != nil {
		return info, nil, err
	}
	files, entries, err := doubles.Read(filepath.Join(root, name))
	if err != nil {
		return info, nil, fmt.Errorf("%s: %w", name, err)
	}
	info.Double = name
	info.SHA256 = files.Digest()
	info.Kind = entries[0].Kind
	if info.Kind == "" {
		info.Kind = "http"
		for _, e := range entries {
			if e.Dynamic {
				info.Kind = "dynamic"
				break
			}
		}
	}
	return info, entries, nil
}

func testInventory(root *string, detail bool) *cobra.Command {
	c := &cobra.Command{Use: "list", Short: "List local service doubles and content digests", Args: cobra.NoArgs}
	if detail {
		c.Use = "inspect NAME"
		c.Short = "Show recorded paths and overrides without request or response bodies"
		c.Args = cobra.ExactArgs(1)
	}
	asJSON := c.Flags().Bool("json", false, "Emit a JSON array")
	c.RunE = func(cmd *cobra.Command, names []string) error {
		if !detail {
			dirs, err := os.ReadDir(*root)
			if err != nil {
				return err
			}
			for _, d := range dirs {
				if d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
					names = append(names, d.Name())
				}
			}
		}
		type item struct {
			Name         string   `json:"name"`
			Kind         string   `json:"kind"`
			SHA256       string   `json:"sha256"`
			Interactions int      `json:"interactions"`
			Routes       []string `json:"routes,omitempty"`
		}
		items := []item{}
		for _, name := range names {
			info, entries, err := fixtureInfo(*root, name)
			if err != nil {
				return err
			}
			row := item{name, info.Kind, info.SHA256, len(entries), nil}
			if detail {
				for _, e := range entries {
					line := e.ID
					if e.Kind == "" {
						line += fmt.Sprintf("  %s %s  responses=%d", e.Request.Method, e.Request.Path, len(e.Responses))
					}
					if e.Override != nil {
						line += fmt.Sprintf("  override=%d", len(e.Override.Responses))
					}
					row.Routes = append(row.Routes, line)
				}
			}
			items = append(items, row)
		}
		if *asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(items)
		}
		for _, i := range items {
			fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  %d interactions  sha256=%s\n", i.Name, i.Kind, i.Interactions, i.SHA256)
			for _, r := range i.Routes {
				fmt.Fprintln(cmd.OutOrStdout(), "  "+r)
			}
		}
		return nil
	}
	return c
}

var variableName = regexp.MustCompile("^[A-Z_][A-Z0-9_]*$")

func loadScenario(path, name string) (testProject, testScenario, error) {
	var p testProject
	var scenario testScenario
	f, err := os.Open(path)
	if err != nil {
		return p, scenario, err
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err = dec.Decode(&p); err != nil {
		return p, scenario, err
	}
	if dec.Decode(new(any)) != io.EOF {
		return p, scenario, errors.New("expected one project YAML document")
	}
	if name == "" {
		scenario.Services = slices.Sorted(maps.Keys(p.Services))
	} else {
		var ok bool
		scenario, ok = p.Scenarios[name]
		if !ok || doubles.CheckName(name) != nil {
			return p, scenario, fmt.Errorf("unknown scenario %q", name)
		}
	}
	if len(scenario.Services) == 0 {
		return p, scenario, errors.New("no services selected")
	}
	seen := map[string]bool{}
	variables := map[string]bool{}
	for _, id := range scenario.Services {
		b, ok := p.Services[id]
		if !ok || seen[id] || doubles.CheckName(id) != nil {
			return p, scenario, fmt.Errorf("unknown, invalid or duplicate service %q", id)
		}
		seen[id] = true
		if b.Env != "" {
			if len(b.Envs) > 0 {
				return p, scenario, fmt.Errorf("%s: choose env or envs", id)
			}
			b.Envs = []string{b.Env}
			p.Services[id] = b
		}
		for _, v := range b.Envs {
			if !variableName.MatchString(v) || variables[v] {
				return p, scenario, fmt.Errorf("invalid or duplicate variable %q", v)
			}
			variables[v] = true
		}
	}
	for id, fault := range scenario.Faults {
		if !seen[id] {
			return p, scenario, fmt.Errorf("fault for unselected service %q", id)
		}
		if fault.FailureCode == 0 {
			fault.FailureCode = 503
		}
		if err := fault.Validate(); err != nil {
			return p, scenario, fmt.Errorf("%s: %w", id, err)
		}
		scenario.Faults[id] = fault
	}
	return p, scenario, nil
}

// Keep every listener open while allocating contiguous ports for redirect rewriting.
func bindOrigins(count int) ([]net.Listener, error) {
	for attempt := 0; attempt < 32; attempt++ {
		first, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		listeners := []net.Listener{first}
		base := first.Addr().(*net.TCPAddr).Port
		for i := 1; i < count; i++ {
			l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", base+i))
			if err != nil {
				break
			}
			listeners = append(listeners, l)
		}
		if len(listeners) == count {
			return listeners, nil
		}
		for _, l := range listeners {
			l.Close()
		}
	}
	return nil, errors.New("could not reserve consecutive loopback ports")
}

func testRun(root *string) *cobra.Command {
	c := &cobra.Command{Use: "run [--scenario NAME] -- COMMAND [ARG...]", Short: "Start project doubles, bind URLs, run a command and report requests"}
	config := c.Flags().String("config", ".doomer/test.yaml", "Project configuration")
	scenario := c.Flags().String("scenario", "", "Named scenario (default starts all services)")
	seed := c.Flags().Int64("seed", 42, "Seed for faults and generated values")
	strict := c.Flags().Bool("strict", true, "Fail on missed requests or unused services")
	report := c.Flags().String("report", "", "Write JSON evidence to a new file")
	c.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 || cmd.ArgsLenAtDash() != 0 {
			return errors.New("expected -- COMMAND [ARG...]")
		}
		p, sc, err := loadScenario(*config, *scenario)
		if err != nil {
			return err
		}
		result := testReport{Version: "doomer.test/run/v1", Scenario: *scenario, Seed: *seed, Strict: *strict}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		child := exec.CommandContext(ctx, args[0], args[1:]...)
		child.Stdin, child.Stdout, child.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
		child.Env = os.Environ()
		child.WaitDelay = 5 * time.Second
		services := []*doubles.Service{}
		for n, id := range sc.Services {
			b := p.Services[id]
			info, entries, err := fixtureInfo(*root, b.Double)
			if err != nil {
				return err
			}
			if b.SHA256 != "" && b.SHA256 != info.SHA256 {
				return fmt.Errorf("%s: recorded files differ from pinned sha256", id)
			}
			count := max(1, len(entries[0].Origins))
			if len(b.Envs) != count {
				return fmt.Errorf("%s: expected %d environment variable(s) in origin order", id, count)
			}
			info.Service = id
			info.Variables = b.Envs
			info.Faults = doubles.Faults{FailureCode: 503}
			if f, ok := sc.Faults[id]; ok {
				info.Faults = f
			}
			s := doubles.NewService(id, entries, info.Faults, *seed+int64(n), cmd.ErrOrStderr())
			cleanup, err := doubles.Prepare(ctx, s)
			if err != nil {
				return err
			}
			defer cleanup()
			ls, err := bindOrigins(count)
			if err != nil {
				return err
			}
			endpoints := s.Endpoints("127.0.0.1", ls[0].Addr().(*net.TCPAddr).Port)
			for i, l := range ls {
				srv := &http.Server{Handler: endpoints[i].Handler, ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
				defer srv.Close()
				go func() {
					if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
						cancel(err)
					}
				}()
				binding := b.Envs[i] + "=http://" + l.Addr().String()
				child.Env = append(child.Env, binding)
				fmt.Fprintln(cmd.ErrOrStderr(), id, binding)
			}
			services = append(services, s)
			result.Services = append(result.Services, info)
		}
		var out *os.File
		if *report != "" {
			out, err = os.OpenFile(*report, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			defer out.Close()
		}
		runErr := runTestChild(child)
		runErr = errors.Join(runErr, context.Cause(ctx))
		for i, s := range services {
			row := &result.Services[i]
			row.Hits, row.Misses = s.Counts()
			fmt.Fprintf(cmd.ErrOrStderr(), "%s: %d hits, %d misses\n", row.Service, row.Hits, row.Misses)
			if *strict && (row.Hits == 0 || row.Misses > 0) {
				runErr = errors.Join(runErr, fmt.Errorf("%s: expected at least one hit and no misses", row.Service))
			}
		}
		result.Passed = runErr == nil
		if out != nil {
			runErr = errors.Join(runErr, json.NewEncoder(out).Encode(result))
		}
		return runErr
	}
	return c
}
