package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jakewan/field-docket/internal/store"
)

// recordAll appends observations to the store at path, creating it if needed.
func recordAll(t *testing.T, path string, obs ...store.Observation) {
	t.Helper()
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	for _, o := range obs {
		if _, aerr := st.Append(context.Background(), o); aerr != nil {
			t.Fatalf("append: %v", aerr)
		}
	}
	if cerr := st.Close(); cerr != nil {
		t.Fatalf("close %s: %v", path, cerr)
	}
}

// recordsIn reads every observation in the store at path, keyed by id.
func recordsIn(t *testing.T, path string) map[string]store.Record {
	t.Helper()
	st, err := store.OpenExisting(context.Background(), path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	page, lerr := st.List(context.Background(), store.Filter{Limit: 1000})
	if lerr != nil {
		t.Fatalf("list %s: %v", path, lerr)
	}
	if cerr := st.Close(); cerr != nil {
		t.Fatalf("close %s: %v", path, cerr)
	}
	out := make(map[string]store.Record, len(page.Records))
	for _, r := range page.Records {
		out[r.ID] = r
	}
	return out
}

func projectObservation(scopeRef, text string) store.Observation {
	return store.Observation{
		Class: "friction", Text: text, ScopeKind: "project", ScopeRef: scopeRef,
		Subject: "docs/a.md", Agent: "Example-Client", Model: "example-model-1",
	}
}

// exportFrom runs export and returns what it wrote to stdout.
func exportFrom(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := runExport(context.Background(), args, &out); err != nil {
		t.Fatalf("export %q: %v", args, err)
	}
	return out.String()
}

// TestExportRefusesWithoutAnOwner is the selector's absent case. An export with
// no owner to select by must not become an export of everything: the output is
// bound for another store, and nothing can be taken back out of that one.
func TestExportRefusesWithoutAnOwner(t *testing.T) {
	isolate(t)
	src := filepath.Join(t.TempDir(), "src.db")
	recordAll(t, src, projectObservation("acme/widgets", "private"))

	tests := []struct {
		name string
		args []string
	}{
		{"no owner flag", nil},
		{"empty owner", []string{"--owner", ""}},
		{"empty joined owner", []string{"--owner="}},
		{"blank owner", []string{"--owner", "  "}},
		{"blank owner beside a good one", []string{"--owner", "acme", "--owner", " "}},
		{"the next flag taken as the owner", []string{"--owner", "--count"}},
		{"a repository, not an owner", []string{"--owner", "acme/widgets"}},
		{"a joined list", []string{"--owner", "acme,globex"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range [][]string{nil, {"--count"}} {
				args := append([]string{"--store", src}, mode...)
				var out bytes.Buffer
				if err := runExport(context.Background(), append(args, tt.args...), &out); err == nil {
					t.Errorf("export %q was accepted", tt.args)
				}
				if out.Len() != 0 {
					t.Errorf("a refused export wrote %q", out.String())
				}
			}
		})
	}

	// The store refuses a missing owner too. This is the command's own refusal,
	// which comes before any store is touched and names the flag to pass.
	err := runExport(context.Background(), []string{"--store", src}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--owner is required") {
		t.Errorf("export without --owner = %v, want a refusal naming the flag", err)
	}
}

// TestTransferRequiresAnExplicitStore holds both commands to naming their
// store. The config and the default both resolve to a real store here, so a
// fallback would succeed against it rather than fail.
func TestTransferRequiresAnExplicitStore(t *testing.T) {
	defaultStore, _ := isolate(t)
	recordAll(t, defaultStore, projectObservation("acme/widgets", "in the default store"))
	configured := filepath.Join(t.TempDir(), "configured.db")
	recordAll(t, configured, projectObservation("acme/widgets", "in the configured store"))
	config := writeConfigFor(t, configured, "")

	for _, args := range [][]string{nil, {"--config", config}, {"--store", ""}} {
		var out bytes.Buffer
		if err := runExport(context.Background(), append([]string{"--owner", "acme"}, args...), &out); err == nil {
			t.Errorf("export %q ran without a named store", args)
		}
		if out.Len() != 0 {
			t.Errorf("a refused export wrote %q", out.String())
		}
		if err := runImport(context.Background(), args, strings.NewReader(""), &out); err == nil || !strings.Contains(err.Error(), "store") {
			t.Errorf("import %q = %v, want a refusal about the store", args, err)
		}
	}
}

// TestTransferRefusesAPathHoldingNoStore covers a mistyped path at either end.
// Creating a store there would report an empty export, or put the imported
// observations where nobody will look for them.
func TestTransferRefusesAPathHoldingNoStore(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	recordAll(t, src, projectObservation("acme/widgets", "one"))
	exported := exportFrom(t, "--store", src, "--owner", "acme")

	missing := filepath.Join(dir, "missing.db")
	foreign := filepath.Join(dir, "foreign.db")
	stampedForeignDB(t, foreign)
	for _, path := range []string{missing, foreign} {
		var out bytes.Buffer
		if err := runExport(context.Background(), []string{"--store", path, "--owner", "acme"}, &out); err == nil {
			t.Errorf("export read %s", path)
		}
		if err := runImport(context.Background(), []string{"--store", path}, strings.NewReader(exported), &out); err == nil {
			t.Errorf("import wrote to %s", path)
		}
	}
	assertAbsent(t, missing, "a store")
}

// TestTransferRefusesALooseStore applies the server's own precondition: a
// store something else may have altered is not copied onward as evidence.
func TestTransferRefusesALooseStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
	isolate(t)
	path := filepath.Join(t.TempDir(), "loose.db")
	recordAll(t, path, projectObservation("acme/widgets", "one"))
	exported := exportFrom(t, "--store", path, "--owner", "acme")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	var out bytes.Buffer
	if err := runExport(context.Background(), []string{"--store", path, "--owner", "acme"}, &out); err == nil {
		t.Error("export read a store reachable beyond its owner")
	}
	if err := runImport(context.Background(), []string{"--store", path}, strings.NewReader(exported), &out); err == nil {
		t.Error("import wrote to a store reachable beyond its owner")
	}
}

// TestExportImportRoundTripKeepsIdentity is the capability itself: what
// arrives is the same observation, not a new one with the same text.
func TestExportImportRoundTripKeepsIdentity(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.db"), filepath.Join(dir, "dst.db")

	awkward := projectObservation("acme/widgets", "Line one\nline two <b>&\u2028 \"quoted\" \\ é")
	noModel := projectObservation("globex/tools", "reported no model")
	noModel.Model, noModel.Agent, noModel.Subject = "", "", ""
	recordAll(t, src, awkward, noModel, projectObservation("personal/notes", "stays behind"))
	// A row written before the store had a model column, whose NULL must not
	// arrive as a caller that reported none.
	const predatesID = "019b0000-0000-7000-8000-000000000001"
	rawDatabase(t, src, `INSERT INTO observation
		(id, recorded_at, class, observation, scope_kind, scope_ref, subject, agent)
		VALUES ('`+predatesID+`', '2026-01-01T00:00:00.000Z', 'legacy', 'old', 'project', 'acme/widgets', '', 'old-client')`)
	recordAll(t, dst, projectObservation("acme/other", "already there"))

	want := recordsIn(t, dst)
	for id, r := range recordsIn(t, src) {
		if r.ScopeRef != "personal/notes" {
			want[id] = r
		}
	}

	exported := exportFrom(t, "--store", src, "--owner", " ACME ", "--owner", "globex")
	if strings.Contains(exported, "stays behind") {
		t.Fatal("the export carries an observation of an owner that was not named")
	}

	var out bytes.Buffer
	if err := runImport(context.Background(), []string{"--store", dst}, strings.NewReader(exported), &out); err != nil {
		t.Fatalf("import: %v", err)
	}
	if got := out.String(); got != "imported 3, already present 0, differing 0\n" {
		t.Errorf("first import reported %q", got)
	}
	got := recordsIn(t, dst)
	if len(got) != len(want) {
		t.Errorf("destination holds %d observations, want %d", len(got), len(want))
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("observation %s arrived as %+v, want %+v", id, got[id], w)
		}
	}
	if !got[predatesID].PredatesModel {
		t.Error("a row predating the model column arrived as one that reported none")
	}

	out.Reset()
	if err := runImport(context.Background(), []string{"--store", dst}, strings.NewReader(exported), &out); err != nil {
		t.Fatalf("second import: %v", err)
	}
	if got := out.String(); got != "imported 0, already present 3, differing 0\n" {
		t.Errorf("a rerun reported %q", got)
	}
	if n := len(recordsIn(t, dst)); n != len(want) {
		t.Errorf("a rerun left %d observations, want %d", n, len(want))
	}
}

// TestExportCountPrintsOnlyTheNumber lets an operator who must not read the
// observations still learn how many match.
func TestExportCountPrintsOnlyTheNumber(t *testing.T) {
	isolate(t)
	src := filepath.Join(t.TempDir(), "src.db")
	recordAll(t, src,
		projectObservation("acme/widgets", "one"),
		projectObservation("acme/gears", "two"),
		projectObservation("globex/tools", "three"))

	if got := exportFrom(t, "--store", src, "--owner", "acme", "--count"); got != "2\n" {
		t.Errorf("count = %q, want 2 alone", got)
	}
	if got := exportFrom(t, "--store", src, "--owner", "nobody", "--count"); got != "0\n" {
		t.Errorf("count = %q, want 0 alone", got)
	}
}

// TestImportRefusesTheStoreTheExportCameFrom covers naming one store at both
// ends. Every observation would be found already present, which is what a
// complete copy looks like, and the originals would be the only ones.
func TestImportRefusesTheStoreTheExportCameFrom(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	recordAll(t, src, projectObservation("acme/widgets", "one"))
	exported := exportFrom(t, "--store", src, "--owner", "acme")

	paths := map[string]string{"same path": src, "another spelling": dir + "/../" + filepath.Base(dir) + "/src.db"}
	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "link.db")
		if err := os.Symlink(src, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		paths["symbolic link"] = link
		hard := filepath.Join(dir, "hard.db")
		if err := os.Link(src, hard); err != nil {
			t.Fatalf("hard link: %v", err)
		}
		paths["hard link"] = hard
	}
	for name, path := range paths {
		var out bytes.Buffer
		err := runImport(context.Background(), []string{"--store", path}, strings.NewReader(exported), &out)
		if err == nil || !strings.Contains(err.Error(), "same store") {
			t.Errorf("%s: import = %v, want a refusal saying it is the same store", name, err)
		}
		if out.Len() != 0 {
			t.Errorf("%s: a refused import reported %q", name, out.String())
		}
	}
	if strings.Contains(exported, src) {
		t.Error("the export carries the path of the store it came from")
	}

	// Machines cloned from one image can hold different stores that look like
	// this one, and the refusal offers a snapshot as the way past it.
	snapshot := filepath.Join(dir, "snapshot.db")
	if err := runSnapshot(context.Background(), []string{"--store", src, snapshot}); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var out bytes.Buffer
	if err := runImport(context.Background(), []string{"--store", src},
		strings.NewReader(exportFrom(t, "--store", snapshot, "--owner", "acme")), &out); err != nil {
		t.Errorf("import of a snapshot's export: %v", err)
	}
}

// TestExportRefusesAnOwnerWithNoObservations covers a mistyped owner. Exported
// as nothing, it would import as nothing and look finished; beside a good
// owner, nothing would show that half the copy is missing. A count of none is
// still an answer, and stays one.
func TestExportRefusesAnOwnerWithNoObservations(t *testing.T) {
	isolate(t)
	src := filepath.Join(t.TempDir(), "src.db")
	recordAll(t, src, projectObservation("acme/widgets", "one"))

	for _, owners := range [][]string{{"--owner", "globx"}, {"--owner", "acme", "--owner", "globx"}} {
		var out bytes.Buffer
		err := runExport(context.Background(), append([]string{"--store", src}, owners...), &out)
		if err == nil || !strings.Contains(err.Error(), "globx") {
			t.Errorf("export %q = %v, want a refusal naming globx", owners, err)
		}
		if out.Len() != 0 {
			t.Errorf("a refused export wrote %q", out.String())
		}
	}
}

// TestImportRefusesBadInputWithoutWriting covers input that is not a complete
// export. A short one matters most: a shell pipeline hides an export that died
// part way, and a copy that looks complete is what licenses deleting the
// original.
func TestImportRefusesBadInputWithoutWriting(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")
	const secret = "sentinel-observation-text"
	recordAll(t, src, projectObservation("acme/widgets", secret), projectObservation("acme/widgets", secret))
	good := exportFrom(t, "--store", src, "--owner", "acme")
	lines := strings.SplitAfter(good, "\n") // header, two rows, and ""
	header, first, second := lines[0], lines[1], lines[2]
	headerTail := header[max(strings.Index(header, `"source"`), 0):]

	id := first[strings.Index(first, `"id":"`)+len(`"id":"`):][:36]
	tests := []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"no header", first + second},
		{"cut between rows", header + first},
		{"cut inside a row", header + first + second[:len(second)/2]},
		{"more rows than the header says", good + first},
		{"not JSON", header + first + secret + "\n"},
		{"blank line between rows", header + first + "\n" + second},
		{"unknown format", strings.Replace(good, "field-docket-export", "something-else", 1)},
		{"unknown version", strings.Replace(good, `"version":1`, `"version":2`, 1)},
		{"header without a count", `{"format":"field-docket-export","version":1,` + headerTail},
		{"header without a source", strings.Replace(good, `"source":"`, `"source_":"`, 1)},
		{"one row standing in for another", header + first + first},
		{"unknown field", header + first + strings.Replace(second, `{`, `{"extra":"x",`, 1)},
		{"missing field", header + first + strings.Replace(second, `"model":"example-model-1"`, `"model_":"example-model-1"`, 1)},
		{"null where text is required", header + first + strings.Replace(second, `"class":"friction"`, `"class":null`, 1)},
		{"blank class", header + first + strings.Replace(second, `"class":"friction"`, `"class":" "`, 1)},
		{"malformed id", strings.Replace(good, id, "not-an-id", 1)},
		{"timestamp in another layout", header + first + strings.Replace(second, `Z","class"`, `+00:00","class"`, 1)},
		{"text that is not UTF-8", header + first + strings.Replace(second, secret, "\xff", 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.input == good {
				t.Fatal("the case left the input unchanged")
			}
			dst := filepath.Join(t.TempDir(), "dst.db")
			seedStore(t, dst)
			var out bytes.Buffer
			err := runImport(context.Background(), []string{"--store", dst}, strings.NewReader(tt.input), &out)
			if err == nil {
				t.Fatal("the input was accepted")
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the refusal repeats observation text: %v", err)
			}
			if out.Len() != 0 {
				t.Errorf("a refused import reported %q", out.String())
			}
			if n := len(recordsIn(t, dst)); n != 0 {
				t.Errorf("a refused import wrote %d observations", n)
			}
		})
	}
}

// TestImportKeepsAStoredObservationThatDiffers covers one id with two
// contents, which means one copy was altered out-of-band. The stored one stands, the rest still arrive, and the command fails so that
// nobody takes the copy for complete.
func TestImportKeepsAStoredObservationThatDiffers(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.db"), filepath.Join(dir, "dst.db")
	recordAll(t, src, projectObservation("acme/widgets", "original"))
	exported := exportFrom(t, "--store", src, "--owner", "acme")
	seedStore(t, dst)
	if err := runImport(context.Background(), []string{"--store", dst}, strings.NewReader(
		strings.Replace(exported, "original", "altered", 1)), &bytes.Buffer{}); err != nil {
		t.Fatalf("first import: %v", err)
	}
	var id string
	for k := range recordsIn(t, dst) {
		id = k
	}

	recordAll(t, src, projectObservation("acme/widgets", "newer"))
	var out bytes.Buffer
	err := runImport(context.Background(), []string{"--store", dst},
		strings.NewReader(exportFrom(t, "--store", src, "--owner", "acme")), &out)
	if err == nil || !strings.Contains(err.Error(), id) {
		t.Errorf("import = %v, want an error naming %s", err, id)
	}
	if got := out.String(); got != "imported 1, already present 0, differing 1\n" {
		t.Errorf("import reported %q", got)
	}
	got := recordsIn(t, dst)
	if len(got) != 2 || got[id].Text != "altered" {
		t.Errorf("destination holds %d observations, the differing one reading %q", len(got), got[id].Text)
	}
}

// TestTransferRejectsPositionalArguments covers a store path given without its
// flag, which must not be ignored.
func TestTransferRejectsPositionalArguments(t *testing.T) {
	isolate(t)
	src := filepath.Join(t.TempDir(), "src.db")
	seedStore(t, src)
	var out bytes.Buffer
	if err := runExport(context.Background(), []string{"--store", src, "--owner", "acme", "globex"}, &out); err == nil {
		t.Error("export ignored a leftover argument")
	}
	if err := runImport(context.Background(), []string{"--store", src, "rows.jsonl"}, strings.NewReader(""), &out); err == nil {
		t.Error("import ignored a leftover argument")
	}
}

// TestHelpNamesEverySubcommand keeps the subcommands discoverable, since the
// server's own flags are all that --help would otherwise list.
func TestHelpNamesEverySubcommand(t *testing.T) {
	var out bytes.Buffer
	fs, _ := newServeFlagSet()
	fs.SetOutput(&out)
	if err := fs.Parse([]string{"--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("--help = %v, want flag.ErrHelp", err)
	}
	for _, sub := range subcommands {
		if !strings.Contains(out.String(), "field-docket "+sub.name) {
			t.Errorf("help does not name %s:\n%s", sub.name, out.String())
		}
	}
	if len(subcommands) == 0 || !strings.Contains(out.String(), "-store") {
		t.Errorf("help lists no subcommands or no server flags:\n%s", out.String())
	}
}
