package config

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// writeConfig writes body to a config file under dir and returns its path.
func writeConfig(t *testing.T, dir, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create config dir: %v", err)
	}
	path := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// TestConfigDefaultsWhenAbsent is the behaviour that makes the server usable out
// of the box. No field is required, so an absent file is not an error — it means
// "use the defaults", and the composition root resolves them.
func TestConfigDefaultsWhenAbsent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("FIELD_DOCKET_CONFIG", "")

	cfg, err := Load(context.Background(), "")
	if err != nil {
		t.Fatalf("a missing config must not be fatal: %v", err)
	}
	if cfg.Store != "" {
		t.Errorf("store = %q, want empty so the caller applies its default", cfg.Store)
	}
}

// TestConfigReportsWhereItLooked pins what a caller needs to explain a store it
// did not expect: which file was consulted and whether one was there. An
// operator whose shell and MCP client disagree about XDG_CONFIG_HOME has a
// correct config that the server never read, and a message that cannot say
// where the server looked leaves them nothing to diagnose with.
func TestConfigReportsWhereItLooked(t *testing.T) {
	xdg := t.TempDir()
	present := writeConfig(t, t.TempDir(), "allow_unsafe_permissions: []\n")
	xdgDefault := filepath.Join(xdg, "field-docket", "config.yml")

	tests := []struct {
		name      string
		override  string
		seedXDG   bool
		wantPath  string
		wantFound bool
	}{
		{"named config that exists", present, false, present, true},
		{"default config that exists", "", true, xdgDefault, true},
		{"default config that is absent", "", false, xdgDefault, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", xdg)
			t.Setenv("FIELD_DOCKET_CONFIG", "")
			if tt.seedXDG {
				writeConfig(t, filepath.Dir(xdgDefault), "store: /from/xdg.db\n")
				t.Cleanup(func() {
					if err := os.Remove(xdgDefault); err != nil {
						t.Errorf("remove seeded default config: %v", err)
					}
				})
			}

			cfg, err := Load(context.Background(), tt.override)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.Path != tt.wantPath {
				t.Errorf("path = %q, want %q", cfg.Path, tt.wantPath)
			}
			if cfg.Found != tt.wantFound {
				t.Errorf("found = %v, want %v", cfg.Found, tt.wantFound)
			}
		})
	}
}

func TestConfigResolvesStorePathPrecedence(t *testing.T) {
	xdg := t.TempDir()
	envDir := t.TempDir()
	flagDir := t.TempDir()

	writeConfig(t, filepath.Join(xdg, "field-docket"), "store: /from/xdg.db\n")
	envPath := writeConfig(t, envDir, "store: /from/env.db\n")
	flagPath := writeConfig(t, flagDir, "store: /from/flag.db\n")

	tests := []struct {
		name     string
		override string
		env      string
		want     string
	}{
		{"xdg when nothing else is set", "", "", "/from/xdg.db"},
		{"env beats xdg", "", envPath, "/from/env.db"},
		{"flag beats env", flagPath, envPath, "/from/flag.db"},
		{"whitespace override is ignored", "   ", envPath, "/from/env.db"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", xdg)
			t.Setenv("FIELD_DOCKET_CONFIG", tt.env)

			cfg, err := Load(context.Background(), tt.override)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.Store != tt.want {
				t.Errorf("store = %q, want %q", cfg.Store, tt.want)
			}
		})
	}
}

// TestConfigRejectsAnUnreadableNamedConfig draws the line the absent-file case
// does not: a config the operator explicitly named and that exists but does not
// parse is an error, because silently ignoring a typo in it is worse than
// refusing to start.
func TestConfigRejectsAnUnreadableNamedConfig(t *testing.T) {
	dir := t.TempDir()
	path := writeConfig(t, dir, "store: [this is not a string\n")
	t.Setenv("FIELD_DOCKET_CONFIG", path)

	if _, err := Load(context.Background(), ""); err == nil {
		t.Fatal("a malformed config was accepted")
	}
}

// TestConfigRejectsAMissingNamedConfig extends the line the unreadable-config
// case draws, to the path itself. A config the operator named and that does not
// exist is an error for the same reason a malformed one is: the request was
// specific, and falling back to defaults on a mistyped path is the worse failure
// of the two — none of the intended configuration takes effect, and nothing says
// so. An absent *implicit* config stays non-fatal; that is
// TestConfigDefaultsWhenAbsent.
func TestConfigRejectsAMissingNamedConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-config.yml")

	tests := []struct {
		name     string
		override string
		env      string
	}{
		{"named by --config", missing, ""},
		{"named by FIELD_DOCKET_CONFIG", "", missing},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("FIELD_DOCKET_CONFIG", tt.env)

			if _, err := Load(context.Background(), tt.override); err == nil {
				t.Fatal("a config the operator named but that does not exist was accepted")
			}
		})
	}
}

func TestConfigTreatsABlankStoreAsAbsent(t *testing.T) {
	dir := t.TempDir()
	path := writeConfig(t, dir, "store: \"   \"\n")
	t.Setenv("FIELD_DOCKET_CONFIG", path)

	cfg, err := Load(context.Background(), "")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Store != "" {
		t.Errorf("store = %q, want empty: a blank value carries no intent", cfg.Store)
	}
}

func TestConfigExpandsALeadingTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	dir := t.TempDir()
	path := writeConfig(t, dir, "store: ~/docket/field-docket.db\n")
	t.Setenv("FIELD_DOCKET_CONFIG", path)

	cfg, err := Load(context.Background(), "")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := filepath.Join(home, "docket", "field-docket.db")
	if cfg.Store != want {
		t.Errorf("store = %q, want %q", cfg.Store, want)
	}
}

// TestConfigSkipsAnEntryWhoseTildeCannotBeExpanded covers an entry beginning
// with ~ where this machine has no home directory to expand it against. Such
// an entry names no file here, so it exempts nothing and is no error, as an
// entry that cannot be resolved is not: one config may be shared across
// machines. The store path is the one this server opens, so a ~ there that
// cannot be expanded stays an error.
func TestConfigSkipsAnEntryWhoseTildeCannotBeExpanded(t *testing.T) {
	t.Setenv("HOME", "")
	other := filepath.Join(t.TempDir(), "field-docket.db")

	for _, tc := range []struct {
		name    string
		entries []string
		want    []string
	}{
		{name: "alone", entries: []string{"~/other.db"}, want: nil},
		{name: "before an entry that needs no home", entries: []string{"~/other.db", other}, want: []string{other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "allow_unsafe_permissions:\n"
			for _, e := range tc.entries {
				body += "  - " + e + "\n"
			}
			t.Setenv("FIELD_DOCKET_CONFIG", writeConfig(t, t.TempDir(), body))

			cfg, err := Load(context.Background(), "")
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if !slices.Equal(cfg.AllowUnsafePermissions, tc.want) {
				t.Errorf("allow_unsafe_permissions = %q, want %q", cfg.AllowUnsafePermissions, tc.want)
			}
		})
	}

	t.Run("the store path", func(t *testing.T) {
		t.Setenv("FIELD_DOCKET_CONFIG", writeConfig(t, t.TempDir(), "store: ~/field-docket.db\n"))
		if _, err := Load(context.Background(), ""); err == nil {
			t.Error("loaded a store path whose ~ cannot be expanded")
		}
	})
}
