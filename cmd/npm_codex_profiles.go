package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func requireRegularHookFile(file string) error {
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular hook file at %s", file)
	}
	return nil
}

func codexHookOwner(data []byte, owner string, requireAgent bool) bool {
	var settings struct {
		Hooks map[string][]struct{ Hooks []npmJSONObject }
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return false
	}
	for _, groups := range settings.Hooks {
		for _, group := range groups {
			for _, handler := range group.Hooks {
				if npmOwnsHook(handler, owner) && (!requireAgent || npmOwnsHook(handler, "--agent=codex")) {
					return true
				}
			}
		}
	}
	return false
}

// Keep these layouts in sync with doomer-node/src/codex-profiles.js. A TOML named
// profile shares its home's hooks. Independent desktop profiles do not.
func npmCodexHookFiles(home, active, owner string, recorded []string) ([]string, error) {
	files := []string{filepath.Join(active, "hooks.json")}
	canonical := func(path string) string {
		if real, err := filepath.EvalSymlinks(path); err == nil {
			return real
		}
		return filepath.Clean(path)
	}
	seen := map[string]bool{canonical(active): true}
	dev := owner == "--owner=doomer-node-dev"
	add := func(dir string, allowAuth, recordedOnly bool) error {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
			return nil // Never follow auto-discovered aliases into another home.
		}
		if err != nil {
			return err
		}
		key := canonical(dir)
		if seen[key] {
			return nil
		}
		file := filepath.Join(dir, "hooks.json")
		if err := requireRegularHookFile(file); err != nil {
			return err
		}
		data, err := os.ReadFile(file)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// Recorded custom locations may belong to another agent. Only
		// maintain previously owned Codex hooks there or in dev mode.
		if dev || recordedOnly {
			if !codexHookOwner(data, owner, true) {
				return nil
			}
		} else if codexHookOwner(data, "--owner=doomer-node-dev", false) && !codexHookOwner(data, owner, false) {
			return nil
		}
		if data == nil {
			marker := false
			for _, name := range []string{"config.toml", "sessions", "auth.json"} {
				if name == "auth.json" && !allowAuth {
					continue
				}
				stat, err := os.Lstat(filepath.Join(dir, name))
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				if (name == "sessions" && stat.IsDir()) || (name != "sessions" && stat.Mode().IsRegular()) || (name == "auth.json" && stat.Mode()&os.ModeSymlink != 0) {
					marker = true
					break
				}
			}
			if !marker {
				return nil
			}
		}
		seen[key] = true
		files = append(files, file)
		return nil
	}
	if err := add(filepath.Join(home, ".codex"), true, false); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() && (strings.HasPrefix(entry.Name(), ".codex-") || strings.HasPrefix(entry.Name(), ".codex_")) {
			if err := add(filepath.Join(home, entry.Name()), false, false); err != nil {
				return nil, err
			}
		}
	}
	if err := visitCodexDesktopHomes(home, os.Getenv, func(dir string) error {
		return add(dir, true, false)
	}); err != nil {
		return nil, err
	}
	for _, file := range recorded {
		if filepath.IsAbs(file) && filepath.Base(file) == "hooks.json" {
			if err := add(filepath.Dir(file), false, true); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

func profileDirectory(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil && info.IsDir(), err
}

func visitCodexDesktopHomes(home string, getenv func(string) string, add func(string) error) error {
	bases := []string{filepath.Join(home, "Library", "Application Support"), filepath.Join(home, ".config")}
	for _, name := range []string{"XDG_CONFIG_HOME", "APPDATA"} {
		if dir := getenv(name); filepath.IsAbs(dir) && !slices.Contains(bases, dir) {
			bases = append(bases, dir)
		}
	}
	for _, base := range bases {
		for _, layout := range []struct{ app, profiles string }{
			{"Codex Accounts", "profiles"}, {"Doomer Developer", "desktop"},
		} {
			app := filepath.Join(base, layout.app)
			if ok, err := profileDirectory(app); err != nil {
				return err
			} else if !ok {
				continue
			}
			root := filepath.Join(app, layout.profiles)
			if ok, err := profileDirectory(root); err != nil {
				return err
			} else if ok {
				profiles, err := os.ReadDir(root)
				if err != nil {
					return err
				}
				for _, profile := range profiles {
					if profile.IsDir() {
						if err := add(filepath.Join(root, profile.Name(), "home")); err != nil {
							return err
						}
					}
				}
			}
			if layout.app == "Codex Accounts" {
				if err := add(filepath.Join(app, "original-runtime")); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
