package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jakewan/field-docket/internal/store"
)

// seedStore creates a real store at path and closes it, so the permission check
// has something to inspect.
func seedStore(t *testing.T, path string) {
	t.Helper()
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	if cerr := st.Close(); cerr != nil {
		t.Fatalf("close seeded store: %v", cerr)
	}
}

// writeConfigFor points a config at storePath and returns the --config path.
func writeConfigFor(t *testing.T, storePath, extra string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	body := "store: " + storePath + "\n" + extra
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// TestResolveStoreGatesOnPermissions is the seam spec: it is the only place that
// proves the config key reaches the check.
//
// Without it the allowlist could be parsed correctly, the check could work
// correctly, every package test could pass, and the shipped binary could still
// carry a config key that does nothing — because nothing joined the two. That
// failure would be invisible until an operator needed the exemption, which is
// exactly when they cannot afford it not to work.
func TestResolveStoreGatesOnPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}

	tests := []struct {
		name string
		// mode is applied to the database before resolving.
		mode os.FileMode
		// allowlisted puts the store's own path in allow_unsafe_permissions.
		allowlisted  bool
		wantUnusable bool
	}{
		{name: "sound store", mode: 0o600, wantUnusable: false},
		{name: "loose store", mode: 0o644, wantUnusable: true},
		{name: "loose store the operator allowed", mode: 0o644, allowlisted: true, wantUnusable: false},
		{name: "sound store on the allowlist", mode: 0o600, allowlisted: true, wantUnusable: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storePath := filepath.Join(t.TempDir(), "field-docket.db")
			seedStore(t, storePath)
			if err := os.Chmod(storePath, tt.mode); err != nil {
				t.Fatalf("chmod store: %v", err)
			}

			extra := ""
			if tt.allowlisted {
				extra = "allow_unsafe_permissions:\n  - " + storePath + "\n"
			}
			configPath := writeConfigFor(t, storePath, extra)

			target, err := resolveStore(context.Background(), storeFlags{config: configPath})
			if err != nil {
				t.Fatalf("resolve store: %v", err)
			}
			if target.path != storePath {
				t.Errorf("path = %q, want %q", target.path, storePath)
			}
			if got := target.unusable != nil; got != tt.wantUnusable {
				t.Errorf("unusable = %v (%v), want %v", got, target.unusable, tt.wantUnusable)
			}
			if tt.wantUnusable && !strings.Contains(target.unusable.Error(), storePath) {
				t.Errorf("reason does not name the store: %v", target.unusable)
			}
		})
	}
}

// TestResolveStoreMatchesTheAllowlistByPathNotSpelling covers the way this
// escape hatch is most likely to be reached for: an operator reads the refusal,
// which prints the store path as their config spelled it, and writes the path
// into allow_unsafe_permissions in whatever form comes to hand — commonly the
// absolute one, even where the config names the store relatively.
//
// Comparing the two spellings literally would leave that operator with a config
// that looks correct, a docket that keeps refusing, and nothing said about why.
// A silent non-match is the worst failure available to the one mechanism that
// exists for when the guard is wrong.
func TestResolveStoreMatchesTheAllowlistByPathNotSpelling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}

	t.Run("entry spelled with a detour through the parent", func(t *testing.T) {
		dir := t.TempDir()
		storePath := filepath.Join(dir, "field-docket.db")
		seedStore(t, storePath)
		if err := os.Chmod(storePath, 0o644); err != nil {
			t.Fatalf("chmod store: %v", err)
		}

		// Concatenated rather than joined: filepath.Join cleans its result, which
		// would collapse the detour before the config ever saw it and leave this
		// case asserting nothing.
		detour := dir + "/../" + filepath.Base(dir) + "/field-docket.db"
		configPath := writeConfigFor(t, storePath, "allow_unsafe_permissions:\n  - "+detour+"\n")

		target, err := resolveStore(context.Background(), storeFlags{config: configPath})
		if err != nil {
			t.Fatalf("resolve store: %v", err)
		}
		if target.unusable != nil {
			t.Errorf("an entry naming the same file did not exempt it: %v", target.unusable)
		}
	})

	t.Run("absolute entry for a relatively named store", func(t *testing.T) {
		dir := t.TempDir()
		storePath := filepath.Join(dir, "field-docket.db")
		seedStore(t, storePath)
		if err := os.Chmod(storePath, 0o644); err != nil {
			t.Fatalf("chmod store: %v", err)
		}

		// The config names the store relatively, so everything downstream sees
		// the relative spelling — including the path printed in the refusal.
		t.Chdir(dir)
		configPath := writeConfigFor(t, "field-docket.db",
			"allow_unsafe_permissions:\n  - "+storePath+"\n")

		target, err := resolveStore(context.Background(), storeFlags{config: configPath})
		if err != nil {
			t.Fatalf("resolve store: %v", err)
		}
		if target.unusable != nil {
			t.Errorf("an absolute entry did not exempt the same file named relatively: %v", target.unusable)
		}
	})
}

// TestResolveStoreExemptsOnlyTheListedStore pins the grain of the allowlist. An
// entry naming one store must not clear a different one — that is the whole
// reason the key is a list of paths rather than a single switch, and a matcher
// that ignored the path would pass every other spec here.
func TestResolveStoreExemptsOnlyTheListedStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}

	dir := t.TempDir()
	listed := filepath.Join(dir, "listed.db")
	unlisted := filepath.Join(dir, "unlisted.db")
	seedStore(t, listed)
	seedStore(t, unlisted)
	for _, p := range []string{listed, unlisted} {
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatalf("chmod %s: %v", p, err)
		}
	}

	configPath := writeConfigFor(t, unlisted, "allow_unsafe_permissions:\n  - "+listed+"\n")

	target, err := resolveStore(context.Background(), storeFlags{config: configPath})
	if err != nil {
		t.Fatalf("resolve store: %v", err)
	}
	if target.unusable == nil {
		t.Error("an entry for a different store exempted this one")
	}
}

// isolate points every location the config and the default store resolve from
// at fresh temporary directories, so no spec reads or creates anything of the
// developer's own. It returns the default store path and the default config
// path.
func isolate(t *testing.T) (defaultStore, defaultConfig string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	xdgConfig := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("FIELD_DOCKET_CONFIG", "")
	return filepath.Join(state, "field-docket", "field-docket.db"),
		filepath.Join(xdgConfig, "field-docket", "config.yml")
}

// writeNamedConfig writes body as a config file and returns its path, for
// passing as --config.
func writeNamedConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// assertAbsent fails the test if anything exists at path. A refusal that left
// a store behind would have done the one thing it exists to prevent.
func assertAbsent(t *testing.T, path, what string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s exists at %s (stat: %v)", what, path, err)
	}
}

// TestResolveStoreReportsWhereTheStoreCameFrom pins the resolution order and
// that each resolution records its source. The source is what lets an operator
// reading the startup report tell a store they named from one the server fell
// back to — the distinction a named config that has lost its store line erases.
func TestResolveStoreReportsWhereTheStoreCameFrom(t *testing.T) {
	tests := []struct {
		name string
		// config is the body of a config named with --config; empty names none.
		config     string
		store      string
		wantSource storeSource
		// wantPath is the resolved path; empty means the default store.
		wantPath string
	}{
		{name: "nothing named", wantSource: sourceDefault},
		{name: "the config names a store", config: "store: {dir}/config.db\n", wantSource: sourceConfig, wantPath: "{dir}/config.db"},
		// The use the issue's constraint protects: a named config that relies on
		// the default store for everything but the allowlist.
		{name: "the config sets only the allowlist", config: "allow_unsafe_permissions: []\n", wantSource: sourceDefault},
		{name: "the config has a blank store", config: "store:\n", wantSource: sourceDefault},
		{name: "the config has a null store", config: "store: ~\n", wantSource: sourceDefault},
		{name: "--store beats the config", config: "store: {dir}/config.db\n", store: "{dir}/flag.db", wantSource: sourceFlag, wantPath: "{dir}/flag.db"},
		{name: "--store without a config", store: "{dir}/flag.db", wantSource: sourceFlag, wantPath: "{dir}/flag.db"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defaultStore, _ := isolate(t)
			// Named stores live under a per-test directory, since resolution
			// now probes the path and its sidecars, and a real directory at a
			// fixed absolute path could change the result.
			dir := t.TempDir()
			at := func(s string) string { return strings.ReplaceAll(s, "{dir}", dir) }
			flags := storeFlags{store: at(tt.store)}
			if tt.config != "" {
				flags.config = writeNamedConfig(t, at(tt.config))
			}
			want := at(tt.wantPath)
			if want == "" {
				want = defaultStore
			}

			target, err := resolveStore(context.Background(), flags)
			if err != nil {
				t.Fatalf("resolve store: %v", err)
			}
			if target.path != want {
				t.Errorf("path = %q, want %q", target.path, want)
			}
			if target.source != tt.wantSource {
				t.Errorf("source = %q, want %q", target.source, tt.wantSource)
			}
			if target.unnamed != nil || target.unusable != nil {
				t.Errorf("a store resolved without --require-store was refused: unnamed=%v unusable=%v", target.unnamed, target.unusable)
			}
		})
	}
}

// TestResolveStoreRequireStoreRefusesTheDefault is the guard the issue asks
// for. Each case is a way resolution reaches the default store without anyone
// having named it, the first being the issue's own reproduction. The refusal
// has to say where the server looked, because the likeliest cause is a config
// the operator believes is in place.
func TestResolveStoreRequireStoreRefusesTheDefault(t *testing.T) {
	tests := []struct {
		name string
		// config is the body of a config named with --config; empty names none,
		// so the default config path is consulted and found absent.
		config string
	}{
		{name: "the config sets only the allowlist", config: "allow_unsafe_permissions: []\n"},
		{name: "the config has a blank store", config: "store:\n"},
		{name: "the config has a null store", config: "store: ~\n"},
		{name: "there is no config file"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defaultStore, defaultConfig := isolate(t)
			flags := storeFlags{requireStore: true}
			consulted := defaultConfig
			if tt.config != "" {
				flags.config = writeNamedConfig(t, tt.config)
				consulted = flags.config
			}

			target, err := resolveStore(context.Background(), flags)
			if err != nil {
				t.Fatalf("resolve store: %v", err)
			}
			if target.unnamed == nil {
				t.Fatal("the default store was resolved despite --require-store")
			}
			reason := target.unnamed.Error()
			for _, want := range []string{"--require-store", consulted, defaultStore} {
				if !strings.Contains(reason, want) {
					t.Errorf("the refusal does not name %q: %s", want, reason)
				}
			}
			if tt.config == "" && !strings.Contains(reason, "no config file") {
				t.Errorf("the refusal does not say no config file was found: %s", reason)
			}
			assertAbsent(t, defaultStore, "the refused default store")
		})
	}
}

// TestResolveStoreRequireStoreRefusesBeforeTouchingTheDefault holds the
// refusal ahead of anything that inspects the default store. The operator has
// ruled that store out, so a failure resolving or reading it must not turn the
// in-band refusal into a startup exit about a store they never asked for —
// leaving the agent with missing tools and no reason.
func TestResolveStoreRequireStoreRefusesBeforeTouchingTheDefault(t *testing.T) {
	t.Run("the default store cannot be read", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("file mode bits are synthesised on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root reads a directory whatever its mode")
		}
		defaultStore, _ := isolate(t)
		dir := filepath.Dir(defaultStore)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create store dir: %v", err)
		}
		if err := os.Chmod(dir, 0o000); err != nil {
			t.Fatalf("chmod store dir: %v", err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Errorf("restore store dir: %v", err)
			}
		})

		target, err := resolveStore(context.Background(), storeFlags{requireStore: true})
		if err != nil {
			t.Fatalf("resolve store failed instead of refusing: %v", err)
		}
		if target.unnamed == nil {
			t.Fatal("the default store was not refused")
		}
	})

	t.Run("the default store cannot be located", func(t *testing.T) {
		isolate(t)
		t.Setenv("XDG_STATE_HOME", "")
		t.Setenv("HOME", "")

		target, err := resolveStore(context.Background(), storeFlags{requireStore: true})
		if err != nil {
			t.Fatalf("resolve store failed instead of refusing: %v", err)
		}
		if target.unnamed == nil {
			t.Fatal("the default store was not refused")
		}
		if got := target.report(); !strings.Contains(got, "not opened") {
			t.Errorf("report does not say the store was not opened: %s", got)
		}
	})
}

func TestResolveStoreRequireStoreAcceptsANamedStore(t *testing.T) {
	tests := []struct {
		name  string
		flags func(t *testing.T) storeFlags
	}{
		{"named by the config", func(t *testing.T) storeFlags {
			return storeFlags{config: writeNamedConfig(t, "store: "+filepath.Join(t.TempDir(), "config.db")+"\n"), requireStore: true}
		}},
		{"named by --store", func(t *testing.T) storeFlags {
			return storeFlags{store: filepath.Join(t.TempDir(), "flag.db"), requireStore: true}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			target, err := resolveStore(context.Background(), tt.flags(t))
			if err != nil {
				t.Fatalf("resolve store: %v", err)
			}
			if target.unnamed != nil {
				t.Errorf("a named store was refused: %v", target.unnamed)
			}
		})
	}
}

// TestResolveStoreRequireStoreOutranksPermissions covers a default store that
// is both unnamed and loosely permissioned. The permission refusal advises
// exempting the store, which is the wrong repair for a store the operator has
// ruled out, so the unnamed refusal is the one that must reach them.
func TestResolveStoreRequireStoreOutranksPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	defaultStore, _ := isolate(t)
	seedStore(t, defaultStore)
	if err := os.Chmod(defaultStore, 0o644); err != nil {
		t.Fatalf("chmod store: %v", err)
	}

	target, err := resolveStore(context.Background(), storeFlags{requireStore: true})
	if err != nil {
		t.Fatalf("resolve store: %v", err)
	}
	if target.unnamed == nil {
		t.Fatal("the unnamed default store was not refused")
	}
	if target.unusable != nil {
		t.Errorf("the permission reason was reported alongside the unnamed one: %v", target.unusable)
	}
}

// TestResolveStoreGatesWhicheverStoreResolves holds the permission gate and its
// exemption to the store actually resolved, whether --store or the default
// named it. The second case is the realistic legitimate use of a config with
// no store line: exempting the default store.
func TestResolveStoreGatesWhicheverStoreResolves(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}

	tests := []struct {
		name         string
		viaFlag      bool
		allowlisted  bool
		wantUnusable bool
	}{
		{name: "loose store named by --store", viaFlag: true, wantUnusable: true},
		{name: "loose store named by --store and allowlisted", viaFlag: true, allowlisted: true},
		{name: "loose default store", wantUnusable: true},
		{name: "loose default store allowlisted by a config with no store", allowlisted: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, _ := isolate(t)
			var flags storeFlags
			if tt.viaFlag {
				path = filepath.Join(t.TempDir(), "named.db")
				flags.store = path
			}
			seedStore(t, path)
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatalf("chmod store: %v", err)
			}
			if tt.allowlisted {
				flags.config = writeNamedConfig(t, "allow_unsafe_permissions:\n  - "+path+"\n")
			}

			target, err := resolveStore(context.Background(), flags)
			if err != nil {
				t.Fatalf("resolve store: %v", err)
			}
			if got := target.unusable != nil; got != tt.wantUnusable {
				t.Errorf("unusable = %v (%v), want %v", got, target.unusable, tt.wantUnusable)
			}
		})
	}
}

func TestResolveStoreReportsWhetherTheStoreExists(t *testing.T) {
	isolate(t)
	seeded := filepath.Join(t.TempDir(), "seeded.db")
	seedStore(t, seeded)
	missing := filepath.Join(t.TempDir(), "missing.db")

	for path, want := range map[string]bool{seeded: true, missing: false} {
		target, err := resolveStore(context.Background(), storeFlags{store: path})
		if err != nil {
			t.Fatalf("resolve store %s: %v", path, err)
		}
		if target.exists != want {
			t.Errorf("exists for %s = %v, want %v", path, target.exists, want)
		}
	}
	assertAbsent(t, missing, "resolving a store")
}

// TestStoreReport pins the startup line an operator reads in the client's
// server log. It names the store absolutely, because a relative path resolves
// against whatever directory the client started the server in; and it says
// where the path came from, because that is the fact a silent fallback hides.
func TestStoreReport(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	abs := filepath.Join(dir, "docket.db")

	tests := []struct {
		name    string
		target  storeTarget
		want    []string
		notWant []string
	}{
		{
			name:    "named by --store, relative",
			target:  storeTarget{path: "docket.db", source: sourceFlag, exists: true},
			want:    []string{abs, "--store"},
			notWant: []string{"created", "not opened"},
		},
		{
			name:   "named by the config",
			target: storeTarget{path: abs, source: sourceConfig, configPath: "/etc/fd.yml", configFound: true, exists: true},
			want:   []string{abs, "config at /etc/fd.yml"},
		},
		{
			name:   "default, with a config that names none",
			target: storeTarget{path: abs, source: sourceDefault, configPath: "/etc/fd.yml", configFound: true, exists: true},
			want:   []string{abs, "default", "/etc/fd.yml"},
		},
		{
			name:   "default, with no config file",
			target: storeTarget{path: abs, source: sourceDefault, configPath: "/etc/fd.yml", exists: true},
			want:   []string{abs, "default", "no config file at /etc/fd.yml"},
		},
		{
			// A config named relatively resolves against the client's working
			// directory too, so its spelling does not say which file was read.
			name:   "named by a config named relatively",
			target: storeTarget{path: abs, source: sourceConfig, configPath: "fd.yml", configFound: true, exists: true},
			want:   []string{"config at " + filepath.Join(dir, "fd.yml")},
		},
		{
			name:   "about to be created",
			target: storeTarget{path: abs, source: sourceFlag},
			want:   []string{"will be created"},
		},
		{
			name:    "refused as unnamed",
			target:  storeTarget{path: abs, source: sourceDefault, unnamed: errors.New("x")},
			want:    []string{"not opened"},
			notWant: []string{"will be created"},
		},
		{
			name:   "refused for its permissions",
			target: storeTarget{path: abs, source: sourceFlag, exists: true, unusable: errors.New("x")},
			want:   []string{"not opened"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.target.report()
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("report does not contain %q: %s", w, got)
				}
			}
			for _, w := range tt.notWant {
				if strings.Contains(got, w) {
					t.Errorf("report contains %q: %s", w, got)
				}
			}
		})
	}
}

// TestDisplayPathKeepsEveryComponent covers a path that runs through a
// symbolic link to a directory and then back up with "..". The kernel resolves
// the ".." from where the link points, so cleaning it away lexically would name
// a sibling of the link instead — a different file, which an operator following
// the reported path or the suggested snapshot command would then act on.
func TestDisplayPathKeepsEveryComponent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	target := filepath.Join(dir, "archive", "current")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatalf("create link target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatalf("create link: %v", err)
	}

	for _, p := range []string{"link/../docket.db", dir + "/link/../docket.db"} {
		want := dir + "/link/../docket.db"
		if got := displayPath(p); got != want {
			t.Errorf("displayPath(%q) = %q, want %q", p, got, want)
		}
	}
}

// TestSnapshotRefusesAnUnnamedStoreUnderRequireStore holds snapshot to the
// same guard as the server. It errors rather than serving the refusal, since it
// has no tools to carry one, and it must neither open nor create the store it
// refused.
func TestSnapshotRefusesAnUnnamedStoreUnderRequireStore(t *testing.T) {
	defaultStore, _ := isolate(t)
	dest := filepath.Join(t.TempDir(), "backup.db")

	err := runSnapshot(context.Background(), []string{"--require-store", dest})
	if err == nil || !strings.Contains(err.Error(), "--require-store") {
		t.Fatalf("snapshot = %v, want the --require-store refusal", err)
	}
	assertAbsent(t, dest, "a snapshot")
	assertAbsent(t, defaultStore, "the refused default store")
}

func TestSnapshotOfAStoreNamedByFlag(t *testing.T) {
	isolate(t)
	source := filepath.Join(t.TempDir(), "named.db")
	seedStore(t, source)
	dest := filepath.Join(t.TempDir(), "backup.db")

	if err := runSnapshot(context.Background(), []string{"--store", source, "--require-store", dest}); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Errorf("no snapshot was written: %v", err)
	}
}

// TestSnapshotRefusesAMissingSource covers a backup run against a store path
// that names nothing — a typo, or a fresh machine. Opening it would create an
// empty store, and the snapshot would then replace the previous good backup at
// the destination with a copy of that empty store.
func TestSnapshotRefusesAMissingSource(t *testing.T) {
	tests := []struct {
		name string
		// args builds the arguments before the destination, given the missing path.
		args func(t *testing.T, missing string) []string
		// viaDefault means the missing store is the default one.
		viaDefault bool
	}{
		{name: "named by --store", args: func(_ *testing.T, missing string) []string {
			return []string{"--store", missing}
		}},
		{name: "named by the config", args: func(t *testing.T, missing string) []string {
			return []string{"--config", writeNamedConfig(t, "store: "+missing+"\n")}
		}},
		{name: "the default store", viaDefault: true, args: func(*testing.T, string) []string { return nil }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defaultStore, _ := isolate(t)
			missing := filepath.Join(t.TempDir(), "typo.db")
			if tt.viaDefault {
				missing = defaultStore
			}
			dest := filepath.Join(t.TempDir(), "backup.db")
			previous := []byte("the previous good backup")
			if err := os.WriteFile(dest, previous, 0o600); err != nil {
				t.Fatalf("seed destination: %v", err)
			}

			err := runSnapshot(context.Background(), append(tt.args(t, missing), dest))
			if err == nil || !strings.Contains(err.Error(), missing) {
				t.Fatalf("snapshot = %v, want a refusal naming %s", err, missing)
			}
			got, rerr := os.ReadFile(dest)
			if rerr != nil {
				t.Fatalf("read destination: %v", rerr)
			}
			if string(got) != string(previous) {
				t.Error("the previous backup was replaced")
			}
			assertAbsent(t, missing, "the missing source store")
		})
	}
}

// TestSnapshotRefusesASourceThatIsNotAStore covers a file at the source path
// that exists but holds no store. It passes the existence check, so only the
// open can refuse it, and an open that accepted it would copy it — or an empty
// docket made of it — over the previous backup, after migrating it in place.
func TestSnapshotRefusesASourceThatIsNotAStore(t *testing.T) {
	tests := []struct {
		name string
		// stmts write the source; none means an empty file, what an
		// interrupted first open or a touch leaves behind.
		stmts []string
	}{
		{name: "an empty file"},
		{name: "another program's observation table", stmts: []string{
			"CREATE TABLE observation (station TEXT, temperature REAL)",
			"INSERT INTO observation VALUES ('north', 4.5)",
			"PRAGMA user_version = 1",
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			source := filepath.Join(t.TempDir(), "source.db")
			if err := os.WriteFile(source, nil, 0o600); err != nil {
				t.Fatalf("create source: %v", err)
			}
			if len(tt.stmts) > 0 {
				db, err := sql.Open("sqlite", source)
				if err != nil {
					t.Fatalf("open source: %v", err)
				}
				for _, stmt := range tt.stmts {
					if _, eerr := db.ExecContext(context.Background(), stmt); eerr != nil {
						t.Fatalf("%s: %v", stmt, eerr)
					}
				}
				if cerr := db.Close(); cerr != nil {
					t.Fatalf("close source: %v", cerr)
				}
			}
			before, err := os.ReadFile(source)
			if err != nil {
				t.Fatalf("read source: %v", err)
			}
			dest := filepath.Join(t.TempDir(), "backup.db")
			previous := []byte("the previous good backup")
			if werr := os.WriteFile(dest, previous, 0o600); werr != nil {
				t.Fatalf("seed destination: %v", werr)
			}

			serr := runSnapshot(context.Background(), []string{"--store", source, dest})
			if serr == nil || !strings.Contains(serr.Error(), "not a field-docket store") {
				t.Fatalf("snapshot = %v, want a refusal saying the source is not a store", serr)
			}
			if got, rerr := os.ReadFile(dest); rerr != nil || string(got) != string(previous) {
				t.Errorf("the previous backup was replaced (read error %v)", rerr)
			}
			if after, rerr := os.ReadFile(source); rerr != nil || string(after) != string(before) {
				t.Errorf("the source was changed (read error %v)", rerr)
			}
		})
	}
}

// TestServeRefusesAnotherProgramsDatabase covers the server pointed at a path
// holding a database field-docket did not make. Exiting would put the reason on
// stderr, which reaches only the client's log; served as a refusal, both tools
// tell the calling agent why, as the permission refusal does.
func TestServeRefusesAnotherProgramsDatabase(t *testing.T) {
	isolate(t)
	path := filepath.Join(t.TempDir(), "other.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open foreign database: %v", err)
	}
	if _, eerr := db.ExecContext(context.Background(), "CREATE TABLE notes (body TEXT)"); eerr != nil {
		t.Fatalf("create foreign table: %v", eerr)
	}
	if cerr := db.Close(); cerr != nil {
		t.Fatalf("close foreign database: %v", cerr)
	}

	st, refusal, err := openServed(context.Background(), storeTarget{path: path, source: sourceFlag})
	if err != nil {
		t.Fatalf("openServed failed instead of refusing: %v", err)
	}
	if st != nil {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
		t.Fatal("openServed opened another program's database")
	}
	if refusal == nil {
		t.Fatal("openServed gave no refusal")
	}
	for _, want := range []string{path, "named by --store", "not a field-docket store", "--store", "no schema or application ID"} {
		if !strings.Contains(refusal.Error(), want) {
			t.Errorf("refusal does not mention %q: %v", want, refusal)
		}
	}
	// The refusal may promise only what every path to it keeps. A file
	// replaced after the probe meets the store's own connection, which sets
	// its journal mode on connecting, before migrate refuses it.
	if strings.Contains(refusal.Error(), "nothing was written") {
		t.Errorf("refusal promises the file was untouched, which a file replaced after the probe does not get: %v", refusal)
	}
}

// TestServeOpensAStore covers the ordinary path through the same helper.
func TestServeOpensAStore(t *testing.T) {
	isolate(t)
	path := filepath.Join(t.TempDir(), "store.db")
	st, refusal, err := openServed(context.Background(), storeTarget{path: path, source: sourceFlag})
	if err != nil || refusal != nil || st == nil {
		t.Fatalf("openServed = (%v, %v, %v), want an open store", st, refusal, err)
	}
	if cerr := st.Close(); cerr != nil {
		t.Errorf("close: %v", cerr)
	}
}

// TestServeRefusesAFileThatIsNotADatabase covers a store path naming a file
// that is no database at all. Like another program's database it is not a
// store, so it is served as a refusal rather than ending the server with a
// reason only the client's log would see.
func TestServeRefusesAFileThatIsNotADatabase(t *testing.T) {
	isolate(t)
	path := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(path, []byte("shopping list: eggs, flour, milk\n"), 0o600); err != nil {
		t.Fatalf("write text file: %v", err)
	}

	st, refusal, err := openServed(context.Background(), storeTarget{path: path, source: sourceFlag})
	if err != nil {
		t.Fatalf("openServed failed instead of refusing: %v", err)
	}
	if st != nil {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
		t.Fatal("openServed opened a file that is not a database")
	}
	for _, want := range []string{path, "not an SQLite database", "--store"} {
		if refusal == nil || !strings.Contains(refusal.Error(), want) {
			t.Errorf("refusal does not mention %q: %v", want, refusal)
		}
	}
}
