package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/doomerlabs/doomer/internal/application"
	"github.com/doomerlabs/doomer/internal/doubles"
	"github.com/spf13/cobra"
)

func newTestCommand(app *application.App, api, profile *string) *cobra.Command {
	group := &cobra.Command{Use: "test", Short: "Record, serve and verify HTTP service doubles",
		Example: "doomer test record github --upstream https://api.github.com\ndoomer test serve github --failure-rate 0.1\ndoomer test verify github --upstream https://api.github.com"}
	root := group.PersistentFlags().String("dir", ".doomer/doubles", "Directory containing doubles")
	control := group.PersistentFlags().Int("control-port", 4100, "Local control API port")
	group.AddCommand(testInventory(root, false), testInventory(root, true), testRun(root))
	group.AddCommand(testRecord(root), testUse(root), testServe(root, control), testVerify(root, false), testVerify(root, true))
	for _, action := range []string{"logs", "reset", "fault"} {
		group.AddCommand(testControl(control, action))
	}
	for _, action := range []string{"upload", "download"} {
		group.AddCommand(testTransfer(app, api, profile, root, action))
	}
	group.AddCommand(&cobra.Command{Use: "validate NAME", Short: "Check a double, including its overrides", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if err := doubles.CheckName(args[0]); err != nil {
			return err
		}
		_, entries, err := doubles.Read(filepath.Join(*root, args[0]))
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s: %d interactions\n", args[0], len(entries))
		return nil
	}})
	var format string
	imp := &cobra.Command{Use: "import NAME DIRECTORY", Short: "Convert WireMock JSON mappings into a new double", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if format != "wiremock" {
			return errors.New("supported format: wiremock")
		}
		if err := doubles.CheckName(args[0]); err != nil {
			return err
		}
		if err := doubles.Import(filepath.Join(*root, args[0]), args[1]); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Imported", args[0])
		return nil
	}}
	imp.Flags().StringVar(&format, "from", "wiremock", "Input format")
	group.AddCommand(imp)
	return group
}

func testUse(root *string) *cobra.Command {
	return &cobra.Command{
		Use:   "use NAME [NAME...] -- COMMAND [ARG...]",
		Short: "Run a local Node app with recorded OAuth redirects and fetch calls",
		RunE: func(cmd *cobra.Command, args []string) error {
			n := cmd.ArgsLenAtDash()
			if n < 1 || n == len(args) {
				return errors.New("expected test use NAME [NAME...] -- COMMAND [ARG...]")
			}
			return doubles.RunNode(cmd.Context(), *root, args[:n], args[n:], false, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

func testRecord(root *string) *cobra.Command {
	var opts doubles.RecorderOptions
	var observe bool
	var port int
	c := &cobra.Command{Use: "record NAME [-- COMMAND [ARG...]]", Short: "Record HTTP traffic or run a Node app to learn an OAuth login",
		Example: "doomer test record login -- npm run dev",
		Args: func(cmd *cobra.Command, args []string) error {
			if n := cmd.ArgsLenAtDash(); n >= 0 {
				if n != 1 || len(args) < 2 {
					return errors.New("expected test record NAME -- COMMAND [ARG...]")
				}
				return nil
			}
			return cobra.ExactArgs(1)(cmd, args)
		}, RunE: func(cmd *cobra.Command, args []string) error {
			if err := doubles.CheckName(args[0]); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			dir := filepath.Join(*root, args[0])
			if cmd.ArgsLenAtDash() == 1 {
				if observe || len(opts.Upstreams) != 0 || opts.Append || opts.AllowWrites || opts.Learn || len(opts.Generate) != 0 || cmd.Flags().Changed("port") {
					return errors.New("Node recording cannot be combined with proxy or --observe options")
				}
				return doubles.RunNode(cmd.Context(), *root, args[:1], args[1:], true, cmd.InOrStdin(), out, cmd.ErrOrStderr())
			}
			if observe {
				if len(opts.Upstreams) != 0 || opts.Append || opts.AllowWrites || len(opts.Generate) != 0 || cmd.Flags().Changed("port") {
					return errors.New("--observe receives one sanitized batch and cannot be combined with proxy options")
				}
				return doubles.Observe(cmd.Context(), dir, out)
			}
			rec, err := doubles.NewHTTPRecorder(dir, opts, out)
			if err != nil {
				return err
			}
			fmt.Fprintln(out, "Recording live traffic. Use synthetic data and inspect saved files before sharing.")
			err = doubles.Run(cmd.Context(), rec.Endpoints(args[0], port), out)
			return errors.Join(err, rec.Result())
		}}
	c.Flags().StringArrayVar(&opts.Upstreams, "upstream", nil, "Live HTTP(S) origin; repeat for consecutive ports")
	c.Flags().StringArrayVar(&opts.Generate, "generate", nil, "Also generate values for this response field with --learn (repeatable)")
	c.Flags().BoolVar(&opts.Learn, "learn", false, "Learn variable relationships and substitute sensitive fields in synthetic traffic")
	c.Flags().BoolVar(&observe, "observe", false, "Learn one sanitized batch from an instrumented app in this checkout")
	c.Flags().IntVar(&port, "port", 4101, "Loopback recording port")
	c.Flags().BoolVar(&opts.Append, "append", false, "Add to the existing recording")
	c.Flags().BoolVar(&opts.AllowWrites, "allow-writes", false, "Forward modifying requests to the live upstream")
	return c
}

func testVerify(root *string, refresh bool) *cobra.Command {
	var opts doubles.VerifyOptions
	var report string
	var tokenEnv string
	verb, short := "verify", "Compare recorded responses with the live upstream"
	if refresh {
		verb, short = "refresh", "Update changed recordings from the live upstream"
	}
	opts.Refresh = refresh
	cmd := &cobra.Command{Use: verb + " NAME[/INTERACTION]", Short: short, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		name, id, selected := strings.Cut(args[0], "/")
		if err := doubles.CheckName(name); err != nil {
			return err
		}
		if selected {
			if err := doubles.CheckName(id); err != nil {
				return err
			}
		}
		if tokenEnv != "" {
			opts.Token = os.Getenv(tokenEnv)
			if opts.Token == "" {
				return errors.New("specified token environment variable is empty")
			}
		}
		if report != "" {
			if selected {
				return errors.New("--report requires a whole double")
			}
			opts.Report = func(digest, status string) error {
				file, err := os.OpenFile(report, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				err = json.NewEncoder(file).Encode(map[string]string{"version": "doomer.test/verification/v1", "name": name, "sha256": digest, "status": status, "checkedAt": time.Now().UTC().Format(time.RFC3339)})
				return errors.Join(err, file.Close())
			}
		}
		return doubles.Verify(cmd.Context(), filepath.Join(*root, name), id, opts, cmd.OutOrStdout())
	}}
	cmd.Flags().StringVar(&opts.Upstream, "upstream", "", "Expected live origin, checked before sending requests")
	_ = cmd.MarkFlagRequired("upstream")
	cmd.Flags().StringVar(&tokenEnv, "token-env", "", "Environment variable containing a bearer token")
	if !refresh {
		cmd.Flags().StringVar(&report, "report", "", "Write a complete verification result to a new JSON file")
	}
	cmd.Flags().BoolVar(&opts.AllowWrites, "allow-writes", false, "Replay modifying requests against the live upstream")
	return cmd
}

func faultFlags(c *cobra.Command) *doubles.Faults {
	f := new(doubles.Faults)
	flags := c.Flags()
	flags.Float64Var(&f.FailureRate, "failure-rate", 0, "Probability of an injected HTTP failure per match (0–1)")
	flags.IntVar(&f.FailureCode, "failure-code", 503, "Injected HTTP error status")
	flags.Float64Var(&f.DisconnectRate, "disconnect-rate", 0, "Probability of dropping the connection per match (0–1)")
	flags.DurationVar(&f.Latency, "latency", 0, "Delay each match")
	flags.DurationVar(&f.Jitter, "jitter", 0, "Maximum additional random delay")
	flags.Func("bandwidth", "Response bytes per second or a rate such as 1MB/s", func(value string) error {
		value = strings.TrimSuffix(value, "/s")
		multiplier := int64(1)
		for suffix, scale := range map[string]int64{"KB": 1000, "MB": 1000000, "KiB": 1024, "MiB": 1048576} {
			if strings.HasSuffix(value, suffix) {
				multiplier = scale
				value = strings.TrimSuffix(value, suffix)
				break
			}
		}
		rate, err := strconv.ParseInt(value, 10, 64)
		if err != nil || rate < 0 || rate > (1<<63-1)/multiplier {
			return errors.New("invalid bandwidth")
		}
		f.Bandwidth = rate * multiplier
		return nil
	})
	flags.Int64Var(&f.CutAfter, "cut-after", 0, "Interrupt responses longer than this many bytes")
	return f
}

func testServe(root *string, control *int) *cobra.Command {
	c := &cobra.Command{Use: "serve NAME [NAME...]", Short: "Replay local doubles on consecutive ports", Args: cobra.MinimumNArgs(1)}
	host := c.Flags().String("host", "127.0.0.1", "Replay listen address")
	port := c.Flags().Int("port", 4101, "First replay port")
	seed := c.Flags().Int64("seed", time.Now().UnixNano(), "Seed for reproducible fault decisions and generated values")
	faults := faultFlags(c)
	c.RunE = func(cmd *cobra.Command, args []string) error {
		if err := faults.Validate(); err != nil {
			return err
		}
		services := map[string]*doubles.Service{}
		endpoints := []doubles.Endpoint{}
		for n, name := range args {
			if err := doubles.CheckName(name); err != nil {
				return err
			}
			if services[name] != nil {
				return fmt.Errorf("duplicate double %s", name)
			}
			_, entries, err := doubles.Read(filepath.Join(*root, name))
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			s := doubles.NewService(name, entries, *faults, *seed+int64(n), cmd.OutOrStdout())
			cleanup, err := doubles.Prepare(cmd.Context(), s)
			if err != nil {
				return err
			}
			defer cleanup()
			services[name] = s
			endpoints = append(endpoints, s.Endpoints(*host, *port+len(endpoints))...)
		}
		endpoints = append(endpoints, doubles.Endpoint{Name: "control", Address: net.JoinHostPort("127.0.0.1", strconv.Itoa(*control)), Handler: doubles.Control(services)})
		fmt.Fprintln(cmd.OutOrStdout(), "Seed", *seed)
		return doubles.Run(cmd.Context(), endpoints, cmd.OutOrStdout())
	}
	return c
}

func testControl(control *int, action string) *cobra.Command {
	description := map[string]string{"logs": "Show recent requests", "reset": "Clear faults, logs and response cursors", "fault": "Replace runtime fault settings"}[action]
	c := &cobra.Command{Use: action + " NAME", Short: description + " for a running double", Args: cobra.ExactArgs(1)}
	var faults *doubles.Faults
	var follow bool
	if action == "logs" {
		c.Flags().BoolVarP(&follow, "follow", "f", false, "Continue printing new requests")
	}
	if action == "fault" {
		faults = faultFlags(c)
	}
	c.RunE = func(cmd *cobra.Command, args []string) error {
		if err := doubles.CheckName(args[0]); err != nil {
			return err
		}
		method := "POST"
		if action == "logs" {
			method = "GET"
		}
		if faults != nil {
			if err := faults.Validate(); err != nil {
				return err
			}
		}
		body, err := json.Marshal(faults)
		if err != nil {
			return err
		}
		endpoint := fmt.Sprintf("http://127.0.0.1:%d/doubles/%s/%s", *control, args[0], action)
		client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		cursor := "0"
		for {
			req, err := http.NewRequestWithContext(cmd.Context(), method, endpoint+"?after="+cursor, bytes.NewReader(body))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			if resp.StatusCode >= 300 {
				resp.Body.Close()
				return fmt.Errorf("control API: %s", resp.Status)
			}
			_, err = io.Copy(cmd.OutOrStdout(), io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if err != nil || !follow {
				return err
			}
			cursor = resp.Header.Get("X-Doomer-Log-Cursor")
			if _, err := strconv.ParseUint(cursor, 10, 64); err != nil {
				return errors.New("invalid control log cursor")
			}
			select {
			case <-cmd.Context().Done():
				return nil
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return c
}
