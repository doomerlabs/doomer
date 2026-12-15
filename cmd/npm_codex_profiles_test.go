package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCodexProfileInstallAndRepeat(t *testing.T) {
	home := t.TempDir()
	active := filepath.Join(home, "custom")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", active)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("APPDATA", filepath.Join(home, "appdata"))
	t.Setenv("DOOMER_DEV_INSTALL", "")
	create := func(relative, contents string) string {
		t.Helper()
		file := filepath.Join(home, relative)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(filepath.Dir(file), "hooks.json")
	}
	standard := create(".codex/config.toml", "[profiles.work]\n")
	alternate := create(".codex_personal/hooks.json", "{}")
	account := create("Library/Application Support/Codex Accounts/profiles/account/home/auth.json", "{}")
	workshop := create("Library/Application Support/Doomer Developer/desktop/instance/home/config.toml", "")
	original := create(".config/Codex Accounts/original-runtime/config.toml", "")
	additional := create("appdata/Codex Accounts/profiles/extra/home/config.toml", "")
	previous := create("previous/hooks.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"doomer watch agent --agent=codex --owner=doomer-node"}]}]}}`)
	dev := create(".codex-dev/hooks.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"dev watch agent --agent=codex --owner=doomer-node-dev"}]}]}}`)
	unrelated := create(".agents/hooks.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"doomer watch agent --agent=antigravity --owner=doomer-node"}]}]}}`)
	create(".codex-backup/auth.json", "{}")
	create(".config/Codex Accounts/profiles/unused/home/README", "unused")
	state := npmSetupState{}
	state.set("hookFiles", []string{previous, unrelated})
	want := []string{filepath.Join(active, "hooks.json"), standard, alternate, account, workshop, original, additional, previous}
	options := npmSetupOptions{home: filepath.Join(home, "installer"), executable: filepath.Join(home, "bin", "doomer")}
	for attempt := 0; attempt < 2; attempt++ {
		settings, err := npmAgentSettings(state, []string{"codex"})
		if err != nil {
			t.Fatal(err)
		}
		if got := settings.files["codex"]; !slices.Equal(got, want) {
			t.Fatalf("wrong profile set: %q, want %q", got, want)
		}
		if err := settings.validate(); err != nil {
			t.Fatal(err)
		}
		if err := settings.installHooks(options, state); err != nil {
			t.Fatal(err)
		}
		for _, file := range want {
			cfg, _, err := npmReadSettings(file)
			if err != nil {
				t.Fatal(err)
			}
			hooks, err := npmValidateHooks(cfg)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range []string{"UserPromptSubmit", "Stop", "Interrupt", "PreToolUse"} {
				groups, _ := npmObjects(hooks[event])
				if len(groups) != 1 {
					t.Fatalf("%s: %s has %d groups", file, event, len(groups))
				}
			}
		}
	}
	t.Setenv("DOOMER_DEV_INSTALL", "1")
	settings, err := npmAgentSettings(state, []string{"codex"})
	if err != nil || !slices.Equal(settings.files["codex"], []string{want[0], dev}) {
		t.Fatalf("development leaked: %v %v", settings.files, err)
	}
}

func TestCodexProfileRejectsUnsafeHookFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("APPDATA", "")
	if err := os.MkdirAll(filepath.Join(home, ".codex", "hooks.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := npmCodexHookFiles(home, filepath.Join(home, "custom"), "--owner=doomer-node", nil); err == nil {
		t.Fatal("accepted nonregular secondary hook file")
	}
}
