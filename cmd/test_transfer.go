package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/doomerlabs/doomer/internal/application"
	"github.com/doomerlabs/doomer/internal/doubles"
	"github.com/doomerlabs/doomer/pkg/adversarylabs"
	"github.com/spf13/cobra"
)

type doublePackage struct {
	Version    string        `json:"version"`
	Name       string        `json:"name"`
	Files      doubles.Files `json:"files"`
	Repository string        `json:"repository,omitempty"`
	Commit     string        `json:"commit,omitempty"`
	Path       string        `json:"path,omitempty"`
}

func (p *doublePackage) provenance(dir string) {
	git := func(args ...string) string {
		data, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}
	if head := git("rev-parse", "--verify", "HEAD"); head != "" {
		p.Commit = head
		p.Path = strings.TrimSuffix(git("rev-parse", "--show-prefix"), "/")
		// Keep repository identity only. Remotes may contain embedded credentials.
		remote := git("config", "--get", "remote.origin.url")
		match := regexp.MustCompile(`(?:^https://github\.com/|^git@github\.com:)([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)$`).FindStringSubmatch(remote)
		if len(match) > 0 {
			p.Repository = strings.TrimSuffix(match[1], ".git")
		}
	}
}

const maxTransfer = 24 << 20

func testTransfer(app *application.App, api, profile, root *string, action string) *cobra.Command {
	upload := action == "upload"
	short := "Download a private double into a new directory"
	if upload {
		short = "Send this double's recordings and overrides to your Doomer account"
	}
	c := &cobra.Command{Use: action + " NAME", Short: short, Args: cobra.ExactArgs(1)}
	var version string
	if !upload {
		c.Flags().StringVar(&version, "version", "", "SHA-256 of the uploaded version (default latest)")
	}
	c.RunE = func(cmd *cobra.Command, args []string) error {
		name := args[0]
		if err := doubles.CheckName(name); err != nil {
			return err
		}
		deps := app.Dependencies()
		auth, ok, err := scopedAuth(deps.Auth, *api, *profile, deps.RegistryHost)
		if err != nil {
			return err
		}
		if !ok || auth.Token == "" {
			return errors.New("run doomer login first")
		}
		dir := filepath.Join(*root, name)
		target := strings.TrimRight(*api, "/") + "/v1/test/doubles/" + name
		var data []byte
		method := "GET"
		if upload {
			method = "POST"
			files, _, err := doubles.Read(dir)
			if err != nil {
				return err
			}
			pkg := doublePackage{Version: doubles.Version, Name: name, Files: files}
			pkg.provenance(dir)
			data, err = json.Marshal(pkg)
			if err != nil {
				return err
			}
			if len(data) > maxTransfer {
				return errors.New("serialized double exceeds 24 MiB")
			}
			version = fmt.Sprintf("%x", sha256.Sum256(data))
		} else if version != "" {
			if !regexp.MustCompile("^[a-f0-9]{64}$").MatchString(version) {
				return errors.New("invalid version digest")
			}
			target += "?version=" + version
		}
		req, err := http.NewRequestWithContext(cmd.Context(), method, target, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+auth.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := adversarylabs.NewHTTPClient().Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("%s %s: %s", action, name, resp.Status)
		}
		digest := resp.Header.Get("X-Doomer-Version")
		if version != "" && version != digest {
			return errors.New("double version mismatch")
		}
		if upload {
			site := strings.TrimSuffix(strings.TrimRight(*api, "/"), "/api")
			fmt.Fprintf(cmd.OutOrStdout(), "Uploaded %s\n%s/test/doubles/%s?version=%s\n", name, site, name, digest)
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxTransfer+1))
		if err != nil {
			return err
		}
		if len(body) > maxTransfer || fmt.Sprintf("%x", sha256.Sum256(body)) != digest {
			return errors.New("invalid package size or checksum")
		}
		var pkg doublePackage
		if json.Unmarshal(body, &pkg) != nil || pkg.Name != name || pkg.Version != doubles.Version {
			return errors.New("invalid double package")
		}
		if err := doubles.Install(dir, pkg.Files); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Downloaded", dir, digest)
		return nil
	}
	return c
}
