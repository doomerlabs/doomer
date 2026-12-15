package cmd

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/doomerlabs/doomer/internal/doctor"
	"github.com/doomerlabs/doomer/internal/livewatch"
	"github.com/doomerlabs/doomer/internal/paths"
	"github.com/doomerlabs/doomer/internal/version"
	watching "github.com/doomerlabs/doomer/internal/watch"
	"github.com/doomerlabs/doomer/pkg/adversarylabs"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// Hook input carries review metadata and authorization, not a lifecycle policy.
// The hook owns the control key and decides when to stop this process.
type watchConfiguration struct {
	livewatch.Config
	ManagerHome string `json:"manager_home"`
	ProbeOnly   bool   `json:"probe_only,omitempty"`
}

func watchToken(c *cobra.Command, api string, state agentHookState, env watchEnvironment) (string, error) {
	if token := env.get("DOOMER_TOKEN"); state.Managed == nil && token != "" {
		return token, nil
	}
	dir, profile, err := watchCredentialProfile(c, api, state, env)
	if err != nil {
		return "", err
	}
	store := adversarylabs.ConfigStore{Path: filepath.Join(dir, "config.json")}
	auth, exists, err := store.StoredAuthE(adversarylabs.AuthKey(api, profile))
	if err != nil {
		return "", err
	}
	if exists {
		active, valid, err := store.ExactAuthE(adversarylabs.AuthKey(api, profile))
		if err != nil {
			return "", err
		}
		if !valid || auth.Token == "" {
			if state.Managed != nil {
				return "", fmt.Errorf("managed Doomer credential expired")
			}
			return "", fmt.Errorf("saved account credentials have expired; run doomer --api-url %s --profile %s login --device, then start a new coding request", watching.Quote(api), watching.Quote(profile))
		}
		return active.Token, nil
	}
	if state.Managed != nil {
		return "", fmt.Errorf("managed Doomer credential missing")
	}
	if token := state.Identities[api]; token != "" {
		return token, nil
	}
	return "", fmt.Errorf("credentials are missing; run npx @doomerlabs/doomer onboard")
}

func watchCredentialProfile(c *cobra.Command, api string, state agentHookState, env watchEnvironment) (string, string, error) {
	if state.Managed != nil {
		dir := state.CredentialDirs[api]
		if api != state.API || !filepath.IsAbs(dir) {
			return "", "", fmt.Errorf("invalid managed Doomer credential directory")
		}
		return dir, "default", nil
	}
	dir := env.get("DOOMER_CONFIG_DIR")
	if dir == "" {
		dir = state.CredentialDirs[api]
	}
	if dir == "" {
		var err error
		dir, err = paths.ConfigDir()
		if err != nil {
			return "", "", err
		}
	}
	settings := viper.New()
	settings.SetConfigFile(filepath.Join(dir, "settings.yaml"))
	settings.SetDefault("profile", "default")
	if profile := env.get("DOOMER_PROFILE"); profile != "" {
		settings.Set("profile", profile)
	}
	if err := settings.ReadInConfig(); err != nil && !os.IsNotExist(err) {
		return "", "", err
	}
	profile := strings.ToLower(strings.TrimSpace(settings.GetString("profile")))
	if c.Flags().Changed("profile") || c.InheritedFlags().Changed("profile") {
		profile, _ = c.Flags().GetString("profile")
	}
	if !validProfile(profile) {
		return "", "", fmt.Errorf("invalid credential profile")
	}
	return dir, profile, nil
}

func defaultManagerHome() (string, error) {
	if home := os.Getenv("DOOMER_HOME"); home != "" {
		return filepath.Abs(home)
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		data = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(data, "doomer-node"), nil
}

func newForegroundWatchCommand() *cobra.Command {
	var fromStdin bool
	c := &cobra.Command{Use: "watch [directory]", Short: "Watch recursively and review settled changes until stopped", Args: cobra.MaximumNArgs(1), Long: "Watch recursively and review settled changes until stopped.\n\nReads the nearest .doomer.env in the watched directory or its parents. Supported keys: DOOMER_API_URL, DOOMER_CONFIG_DIR, DOOMER_TOKEN, DOOMER_PROFILE.\nPrecedence: explicit flags, directory settings, inherited environment, saved defaults. Values are literal KEY=value assignments; no shell or direnv is executed. An empty DOOMER_TOKEN clears an inherited token."}
	c.PersistentPreRunE = func(command *cobra.Command, args []string) error {
		if command != c {
			for parent := c.Parent(); parent != nil; parent = parent.Parent() {
				if parent.PersistentPreRunE != nil {
					return parent.PersistentPreRunE(command, args)
				}
			}
		}
		return nil
	}
	c.PersistentPostRun = func(*cobra.Command, []string) {}
	c.AddCommand(newNodeCodexPolicyCommand())
	c.Flags().BoolVar(&fromStdin, "config-stdin", false, "read watch configuration from stdin")
	_ = c.Flags().MarkHidden("config-stdin")
	c.RunE = func(c *cobra.Command, args []string) error {
		var config watchConfiguration
		if fromStdin {
			if len(args) != 0 {
				return fmt.Errorf("use a directory or stdin configuration, not both")
			}
			if err := json.NewDecoder(io.LimitReader(c.InOrStdin(), 1<<20)).Decode(&config); err != nil {
				return err
			}
		} else {
			directory := "."
			if len(args) > 0 {
				directory = args[0]
			}
			absolute, err := filepath.Abs(directory)
			if err != nil {
				return err
			}
			config.Directory, err = filepath.EvalSymlinks(absolute)
			if err != nil {
				return err
			}
			config.ManagerHome, err = defaultManagerHome()
			if err != nil {
				return err
			}
			config.ID = rand.Text()
		}
		if !filepath.IsAbs(config.Directory) || !filepath.IsAbs(config.ManagerHome) || config.ID == "" {
			return fmt.Errorf("invalid watch configuration")
		}
		probeResult := func(code string, targets ...string) error {
			return json.NewEncoder(c.OutOrStdout()).Encode(watchStartupProbe{SessionResult: doctor.SessionCheck(code), Targets: targets})
		}
		var state agentHookState
		if err := watching.Read(filepath.Join(config.ManagerHome, "state.json"), &state); err != nil {
			if config.ProbeOnly {
				return probeResult("upload_approval_missing")
			}
			return fmt.Errorf("read upload approval: %w", err)
		}
		var environment watchEnvironment
		var err error
		if state.Managed == nil {
			environment, err = directoryWatchEnvironment(config.Directory)
			if err != nil {
				return err
			}
		}
		explicit := ""
		if c.Flags().Changed("api-url") || c.InheritedFlags().Changed("api-url") {
			explicit, _ = c.Flags().GetString("api-url")
		}
		if state.Managed != nil {
			explicit = state.API
		}
		config.API, err = agentHookAPI(explicit, environment.get("DOOMER_API_URL"), state.API)
		if err != nil {
			return err
		}
		if _, err := agentHookConsent(state, config.API, config.Agent, ""); err != nil {
			if config.ProbeOnly {
				return probeResult("upload_approval_missing")
			}
			return err
		}
		config.Token, err = watchToken(c, config.API, state, environment)
		if err != nil {
			if config.ProbeOnly {
				return probeResult("watcher_credentials_unavailable")
			}
			return err
		}

		allowed := func(ctx context.Context, path string) bool {
			var state agentHookState
			if _, err := os.Stat(filepath.Join(config.ManagerHome, "uninstalling.json")); err == nil {
				return false
			}
			if watching.Read(filepath.Join(config.ManagerHome, "state.json"), &state) != nil {
				return false
			}
			consent, err := agentHookConsent(state, config.API, config.Agent, path)
			return err == nil && (path == "" || watching.Allowed(consent, path))
		}
		if config.ProbeOnly {
			ctx, cancel := context.WithTimeout(c.Context(), 20*time.Second)
			defer cancel()
			targets, err := livewatch.CheckStartup(ctx, config.Config, allowed)
			if err != nil {
				if errors.Is(err, livewatch.ErrNoApprovedWatchTargets) {
					return probeResult("upload_approval_missing")
				}
				return probeResult("watcher_startup_unverified")
			}
			return probeResult("watcher_ready", targets...)
		}
		if !allowed(c.Context(), "") {
			return fmt.Errorf("upload approval is required; run npx @doomerlabs/doomer onboard")
		}

		dir, profile, err := watchCredentialProfile(c, config.API, state, environment)
		if err != nil {
			return err
		}
		dir, err = filepath.Abs(dir)
		if err != nil {
			return err
		}
		config.Consent = func() *livewatch.ConsentEvidence {
			return currentWatchConsent(c, config, environment, dir, profile)
		}

		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(signals)
		stop := make(chan struct{})
		ctx, cancel := context.WithCancel(context.WithoutCancel(c.Context()))
		// A watcher owns its advisory cache; its responses carry notices to the
		// agent. Background stderr is not evidence of user-visible delivery.
		ctx = adversarylabs.WithNoticeCollector(ctx, config.ManagerHome, config.API, io.Discard)
		if state.Managed != nil {
			ctx = adversarylabs.WithManagedInstallNoticeOutput(ctx)
			if isMDMRuntimePath(mustExecutable()) {
				receipt := readMDMInstalledUpdate(mdmSystemDir, version.Version)
				ctx = adversarylabs.WithManagedUpdateConfirmation(ctx, receipt.Version, receipt.InstalledAt)
			}
		}
		config.Notices = func() []adversarylabs.ClientNotice { return adversarylabs.NoticesFromContext(ctx) }
		config.AcknowledgeNotice = func(id string, revision int) error { return adversarylabs.AcknowledgeNotice(ctx, id, revision) }

		defer cancel()
		go func() {
			select {
			case <-signals:
				close(stop)
			case <-c.Context().Done():
				close(stop)
			case <-ctx.Done():
			}
		}()
		config.Stop = stop
		if fromStdin {
			// Detached hook workers can outlive their host when a cleanup hook is missed.
			config.IdleTimeout = 30 * time.Minute
			config.ControlTimeout = time.Hour
		}
		if !fromStdin {
			config.Report = func(result livewatch.Result) { _ = json.NewEncoder(c.OutOrStdout()).Encode(result) }
		}
		client := adversarylabs.NewClientWithBaseURL(adversarylabs.ConfigStore{}, config.API)
		noticeCtx, stopNotices := context.WithTimeout(ctx, 2*time.Second)
		noticesReady := make(chan struct{})
		config.NoticesReady = noticesReady
		go func() { defer close(noticesReady); defer stopNotices(); _, _ = client.CheckNotices(noticeCtx) }()

		return livewatch.Serve(ctx, config.Config, client, allowed)
	}
	return c
}

// Resolve evidence at read time so revocation and transient account failures do
// not leave a stale grant attached to the running watch.
func currentWatchConsent(c *cobra.Command, config watchConfiguration, environment watchEnvironment, dir, profile string) *livewatch.ConsentEvidence {
	if _, err := os.Stat(filepath.Join(config.ManagerHome, "uninstalling.json")); err == nil || !os.IsNotExist(err) {
		return nil
	}
	var current agentHookState
	if watching.Read(filepath.Join(config.ManagerHome, "state.json"), &current) != nil {
		return nil
	}
	grant, err := agentHookConsent(current, config.API, config.Agent, "")
	if err != nil {
		return nil
	}
	activeDir, activeProfile, err := watchCredentialProfile(c, config.API, current, environment)
	if err != nil || activeProfile != profile {
		return nil
	}
	if activeDir, err = filepath.Abs(activeDir); err != nil || activeDir != dir {
		return nil
	}
	token, err := watchToken(c, config.API, current, environment)
	if err != nil || token != config.Token {
		return nil
	}
	// Anonymous identities use the same non-secret scope fingerprint as the
	// policy proposal and managed consent receipts. The 256-bit token itself
	// is never included in evidence. Signed-in identities require Whoami.
	account := "anonymous:" + watching.Key(token)
	if !adversarylabs.IsAnonymousToken(token) {
		ctx, cancel := context.WithTimeout(c.Context(), 5*time.Second)
		defer cancel()
		who, err := adversarylabs.NewClientWithBaseURL(adversarylabs.ConfigStore{}, config.API).Whoami(ctx, token)
		if err != nil || who.ID == "" {
			return nil
		}
		account = who.ID
	}

	evidence := &livewatch.ConsentEvidence{
		Account: account, Service: config.API, Profile: profile, CredentialDirectory: dir, Agent: config.Agent,
		AllRepositories: grant.AllRepositories, Repositories: grant.Directories,
		Includes: []string{"repository_snapshots", "task_context", "finding_responses"},
	}
	if config.Agent != "codex" {
		return evidence
	}
	// Keep the saved grant distinct from the data the Quick workflow uses.
	// A reviewer can compare this evidence with the active profile's scope
	// even when the host has no supplemental policy setting.
	evidence.CodexConfig, _ = codexConfigPath()
	evidence.Executable, _ = os.Executable()
	if config.RequireHypotheses {
		evidence.ReviewInputs = []string{"diff", "assessments", "hypotheses", "finding_responses"}
	}
	if grant.AllRepositories || len(grant.Directories) == 1 {
		evidence.ApprovedAt = &grant.ConsentedAt
	}
	if !grant.AllRepositories {
		// Use the same identity as watch codex-policy, without broadening
		// the granted paths or substituting a checkout for a failed lookup.
		ctx, cancel := context.WithTimeout(c.Context(), time.Second)
		defer cancel()
		evidence.RepositoryIdentities = make(map[string]string)
		for _, path := range grant.Directories {
			if ctx.Err() != nil {
				break
			}
			if id, err := watching.RepositoryIdentity(ctx, path); err == nil {
				evidence.RepositoryIdentities[path] = id
			}
		}
	}
	return evidence
}
