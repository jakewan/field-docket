package store

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestRecordedAtIsUTCRegardlessOfLocalZone guards the timestamp layout's
// trailing Z, which is a literal character rather than a zone token.
//
// Formatting a local time with that layout stamps local wall-clock time wearing
// a UTC label. The damage is permanent — the store is append-only — and shows up
// as cross-machine comparisons off by the local offset, plus non-monotonic
// ordering across a DST transition. A spec run in UTC would never catch it, so
// this one forces a zone with a large offset.
func TestRecordedAtIsUTCRegardlessOfLocalZone(t *testing.T) {
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skipf("zone database unavailable: %v", err)
	}

	// An instant whose local rendering differs from its UTC rendering.
	instant := time.Date(2026, 3, 14, 9, 26, 53, 0, time.UTC)
	st, err := Open(context.Background(),
		filepath.Join(t.TempDir(), "field-docket.db"),
		WithClock(func() time.Time { return instant.In(zone) }),
	)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
	})

	rec, err := st.Append(context.Background(), sample("zones"))
	if err != nil {
		t.Fatalf("append: %v", err)
	}

	const want = "2026-03-14T09:26:53.000Z"
	if rec.RecordedAt != want {
		t.Errorf("recorded_at = %q, want %q: the clock's zone leaked into storage",
			rec.RecordedAt, want)
	}

	// Round-trips as the instant it claims to be.
	parsed, perr := time.Parse(time.RFC3339, rec.RecordedAt)
	if perr != nil {
		t.Fatalf("stored timestamp does not parse as RFC 3339: %v", perr)
	}
	if !parsed.Equal(instant) {
		t.Errorf("stored timestamp is %v, want %v", parsed, instant)
	}
}

func TestStoredTimestampsAreFixedWidth(t *testing.T) {
	// Fixed width is what makes lexicographic ordering equal chronological
	// ordering, which the since/before filters rely on. A whole second and a
	// fractional one must render to the same length.
	whole := formatTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	fractional := formatTime(time.Date(2026, 1, 2, 3, 4, 5, 120*int(time.Millisecond), time.UTC))

	if len(whole) != len(fractional) {
		t.Errorf("widths differ: %q (%d) vs %q (%d)", whole, len(whole), fractional, len(fractional))
	}
	if whole >= fractional {
		t.Errorf("%q should sort before %q", whole, fractional)
	}
}

func TestListOrdersMostRecentFirst(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	for i := range 5 {
		if _, err := st.Append(ctx, sample("ordering")); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	page, err := st.List(ctx, Filter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	recs := page.Records
	for i := 1; i < len(recs); i++ {
		if recs[i-1].RecordedAt < recs[i].RecordedAt {
			t.Errorf("record %d is older than %d", i-1, i)
		}
	}
}

func TestListDefaultsItsLimit(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	for range defaultLimit + 10 {
		if _, err := st.Append(ctx, sample("capping")); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	page, err := st.List(ctx, Filter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	recs, total := page.Records, page.Total
	if len(recs) != defaultLimit {
		t.Errorf("returned %d records, want the default limit of %d", len(recs), defaultLimit)
	}
	if total != defaultLimit+10 {
		t.Errorf("total = %d, want %d: total spans the match, not the page", total, defaultLimit+10)
	}
}

func TestStoreFileIsNotWorldReadable(t *testing.T) {
	// The store directory must be one the store creates, not one t.TempDir()
	// hands over: MkdirAll is a no-op on an existing directory and does not
	// chmod it, so asserting against t.TempDir() would measure the harness's
	// mode (0700 masked by the runner's umask) rather than the store's.
	dir := filepath.Join(t.TempDir(), "state", "field-docket")
	path := filepath.Join(dir, "field-docket.db")
	st := openAt(t, path)

	if _, err := st.Append(context.Background(), sample("permissions")); err != nil {
		t.Fatalf("append: %v", err)
	}

	// Observations are free text composed from session context, so the mode has
	// to be right at creation — SQLite stamps the WAL sidecars with the main
	// file's mode when it creates them, before any later chmod could run.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat store: %v", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("store mode = %04o, want no group or other access", perm)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat directory: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("store directory mode = %04o, want no group or other access", perm)
	}
}

// TestSnapshotIsNotWorldReadable guards the one path designed to carry this data
// off the machine.
//
// The mode is not inherited: VACUUM INTO opens its destination as a main
// database, which SQLite creates at its own default (0644) rather than at the
// source's mode — so a snapshot is world-readable unless the store sets the mode
// itself. That makes the backup, not the store, the widest exposure of a corpus
// whose only confidentiality boundary is filesystem permissions.
func TestSnapshotIsNotWorldReadable(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	if _, err := st.Append(ctx, sample("permissions")); err != nil {
		t.Fatalf("append: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "snapshot.db")
	if err := st.Snapshot(ctx, dest); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat snapshot: %v", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("snapshot mode = %04o, want no group or other access", perm)
	}
}

// TestFailedSnapshotLeavesNoTemporaryBehind covers the error path, where the
// intermediate's unique name stops being a pure win: nothing later comes along
// and clears it, so each failure would otherwise orphan a copy of the
// observations in the destination directory.
//
// The failure has to land *after* VACUUM INTO has written the intermediate,
// which is the only point at which there is anything to leak — a failure before
// that leaves nothing behind whether the cleanup runs or not. Renaming onto an
// existing directory is the deterministic way to get there: the copy is written
// and settled, and only the publish step fails.
func TestFailedSnapshotLeavesNoTemporaryBehind(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	if _, err := st.Append(ctx, sample("doomed")); err != nil {
		t.Fatalf("append: %v", err)
	}

	dir := t.TempDir()
	// A directory where the snapshot file should go: VACUUM INTO succeeds, the
	// rename onto it does not.
	dest := filepath.Join(dir, "snapshot.db")
	if err := os.Mkdir(dest, 0o700); err != nil {
		t.Fatalf("create blocking directory: %v", err)
	}

	if err := st.Snapshot(ctx, dest); err == nil {
		t.Fatal("snapshot onto an existing directory succeeded, want failure")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read destination directory: %v", err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("failed snapshot left %v behind, want only the blocking directory", names)
	}
}

// TestSnapshotLeavesNoTemporaryBehind pins that a snapshot publishes exactly one
// file. The intermediate carries the same observations at the same sensitivity,
// so one left in the destination directory is a second copy nothing will clean
// up — and, in a directory a backup tool watches, one it may well ship.
func TestSnapshotLeavesNoTemporaryBehind(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	if _, err := st.Append(ctx, sample("leftovers")); err != nil {
		t.Fatalf("append: %v", err)
	}

	dir := t.TempDir()
	dest := filepath.Join(dir, "snapshot.db")
	if err := st.Snapshot(ctx, dest); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read destination directory: %v", err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("snapshot left %d files (%v), want only the snapshot", len(entries), names)
	}
}

// TestOpenUsesTheFileItWasGiven covers store paths holding characters a SQLite
// "file:" URI gives meaning to. The permission check, the startup report and
// the file creation all act on the path as written, so if SQLite decoded it to
// another name the observations would land in a file none of them looked at.
func TestOpenUsesTheFileItWasGiven(t *testing.T) {
	for _, name := range []string{
		"team%20one.db", // decoded, %20 would name "team one.db"
		"what?.db",      // a ? would end the path and start the query
		"hash#1.db",     // a # would end the path and start a fragment
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			closedStoreAt(t, path)

			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read store directory: %v", err)
			}
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if !slices.Equal(names, []string{name}) {
				t.Errorf("store directory holds %v, want only %q", names, name)
			}

			page, err := openAt(t, path).List(context.Background(), Filter{})
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if page.Total != 1 {
				t.Errorf("reopening %s finds %d observations, want the 1 recorded there", name, page.Total)
			}
		})
	}
}

// TestOpenUsesAFileNamedLikeSQLitesMemoryDatabase covers the one relative name
// SQLite reserves: ":memory:" is its private in-memory database, so a store
// named that would take records that vanish on close, while the file created
// and reported beside it stayed empty.
func TestOpenUsesAFileNamedLikeSQLitesMemoryDatabase(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	closedStoreAt(t, ":memory:")

	if _, err := os.Stat(filepath.Join(dir, ":memory:")); err != nil {
		t.Fatalf("no file named :memory: was created: %v", err)
	}
	page, err := openAt(t, ":memory:").List(context.Background(), Filter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if page.Total != 1 {
		t.Errorf("reopening :memory: finds %d observations, want the 1 recorded there", page.Total)
	}
}

// TestURIPathKeepsALeadingDoubleSlashAPath covers the one case the spec above
// cannot reach through a temporary directory: a path beginning with //, which a
// URI would read as naming a host rather than a file.
func TestURIPathKeepsALeadingDoubleSlashAPath(t *testing.T) {
	if got, want := uriPath("//data/field-docket.db"), "/%2Fdata/field-docket.db"; got != want {
		t.Errorf("uriPath(//data/field-docket.db) = %q, want %q", got, want)
	}
}

func TestSnapshotProducesAnOpenableCopy(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	for range 5 {
		if _, err := st.Append(ctx, sample("snapshot")); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	dest := filepath.Join(t.TempDir(), "snapshot.db")
	if err := st.Snapshot(ctx, dest); err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	// Checked before anything opens the copy: opening it in WAL mode would
	// create the sidecars itself and the assertion would be meaningless.
	// VACUUM INTO writes a single settled file, which is what makes the result
	// safe to hand to a file-copying backup tool.
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, serr := os.Stat(dest + suffix); serr == nil {
			t.Errorf("snapshot left a %s sidecar", suffix)
		}
	}

	// The point of the snapshot is that a backup tool can move it and it will
	// still open. Copying the live database can capture a mid-transaction state
	// that will not.
	copied := openAt(t, dest)
	page, err := copied.List(ctx, Filter{})
	if err != nil {
		t.Fatalf("list from snapshot: %v", err)
	}
	total := page.Total
	if total != 5 {
		t.Errorf("snapshot holds %d observations, want 5", total)
	}
}

func TestSnapshotOverwritesAnEarlierSnapshot(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	dest := filepath.Join(t.TempDir(), "snapshot.db")

	if _, err := st.Append(ctx, sample("first")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := st.Snapshot(ctx, dest); err != nil {
		t.Fatalf("first snapshot: %v", err)
	}

	if _, err := st.Append(ctx, sample("second")); err != nil {
		t.Fatalf("append: %v", err)
	}
	// VACUUM INTO refuses an existing destination, so a scheduled backup would
	// fail from the second run onward without the write-and-rename.
	if err := st.Snapshot(ctx, dest); err != nil {
		t.Fatalf("second snapshot over an existing file: %v", err)
	}

	copied := openAt(t, dest)
	page, err := copied.List(ctx, Filter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	total := page.Total
	if total != 2 {
		t.Errorf("re-snapshot holds %d observations, want 2", total)
	}
}

func TestAppendRejectsNothingOnAPopulatedStore(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	for range 100 {
		if _, err := st.Append(ctx, sample("bulk")); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	// The store half of the recording/adjudication separation: Append takes no
	// state argument and runs no query, so contents cannot influence writability.
	if _, err := st.Append(ctx, sample("bulk")); err != nil {
		t.Errorf("append against a populated store: %v", err)
	}
}

func TestFilterCombinesPredicatesWithAnd(t *testing.T) {
	f := Filter{Class: "correctness", ScopeKind: "project", ScopeRef: "jakewan/field-docket", Agent: "claude-code"}
	clause, args := f.where()

	if strings.Count(clause, " AND ") != 3 {
		t.Errorf("clause = %q, want three AND joins", clause)
	}
	if len(args) != 4 {
		t.Errorf("bound %d args, want 4", len(args))
	}
}

func TestListTalliesAgentsAcrossTheWholeMatch(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	// An empty agent is a client that supplied no name. It must still be
	// counted, as its own bucket, rather than dropping out of the tally.
	for _, agent := range []string{"client-a", "client-a", "client-b", ""} {
		o := sample("tally")
		o.Agent = agent
		if _, err := st.Append(ctx, o); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	page, err := st.List(ctx, Filter{Limit: 1})
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	got := map[string]int{}
	for _, ac := range page.Agents {
		got[ac.Agent] = ac.Count
	}
	want := map[string]int{"client-a": 2, "client-b": 1, "": 1}
	if len(got) != len(want) {
		t.Errorf("agent tally = %v, want %v", got, want)
	}
	for agent, n := range want {
		if got[agent] != n {
			t.Errorf("agent %q counted %d, want %d", agent, got[agent], n)
		}
	}

	// Most frequent first, then by value, so the order is stable between
	// calls: the tie between "" and client-b resolves by value.
	var order []string
	for _, ac := range page.Agents {
		order = append(order, ac.Agent)
	}
	if want := []string{"client-a", "", "client-b"}; !slices.Equal(order, want) {
		t.Errorf("agent tally order = %q, want %q", order, want)
	}
}

func TestEmptyFilterBindsNothing(t *testing.T) {
	clause, args := Filter{}.where()
	if clause != "" {
		t.Errorf("clause = %q, want empty", clause)
	}
	if len(args) != 0 {
		t.Errorf("bound %d args, want 0", len(args))
	}
}
