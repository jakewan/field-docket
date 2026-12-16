package store

import (
	"context"
	"database/sql"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fixedStart is the instant the test clock begins at.
var fixedStart = time.Date(2026, 3, 14, 9, 26, 53, 0, time.UTC)

// advancingClock returns a clock that moves forward by step on every call, so
// ordering assertions are deterministic. See WithClock for why the wall clock
// will not do.
//
// Guarded by a mutex because Append calls the clock, and concurrent recorders
// call Append from several goroutines — an unsynchronised counter here trips the
// race detector inside the very specs that exercise concurrency.
func advancingClock(step time.Duration) func() time.Time {
	var mu sync.Mutex
	current := fixedStart
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		t := current
		current = current.Add(step)
		return t
	}
}

// newStore opens a store under t.TempDir() with a deterministic clock.
func newStore(t *testing.T) *Store {
	t.Helper()
	return openAt(t, filepath.Join(t.TempDir(), "field-docket.db"))
}

// openAt opens a store at an explicit path, registering cleanup.
//
// Closing matters beyond tidiness: t.TempDir() fails the test if it cannot
// remove the directory, and an open handle can prevent that.
func openAt(t *testing.T, path string) *Store {
	t.Helper()
	st, err := Open(context.Background(), path, WithClock(advancingClock(time.Second)))
	if err != nil {
		t.Fatalf("open store at %s: %v", path, err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	return st
}

// namedHandle pairs a connection pool with the label a failure should name.
type namedHandle struct {
	name string
	db   *sql.DB
}

// handles exposes both pools so a spec can assert a pragma landed on each. The
// pragmas are carried in the DSN, and the two DSNs differ, so checking only one
// would miss a regression on the other.
func (s *Store) handles() []namedHandle {
	return []namedHandle{{"read", s.readDB}, {"write", s.writeDB}}
}

// sample is a minimal valid observation for specs that only need a row to exist.
func sample(class string) Observation {
	return Observation{
		Class:     class,
		Text:      "An observation.",
		ScopeKind: "project",
		ScopeRef:  "jakewan/field-docket",
	}
}

// closedStoreAt creates a store at path, writes to it, and closes it.
//
// A clean close leaves the database alone on disk: SQLite checkpoints the WAL
// and removes the -wal and -shm sidecars. So this is the shape of a store no
// process is holding, and a spec wanting sidecars needs openStoreAt instead.
//
// This and openStoreAt leave the wall clock in place where openAt injects a
// deterministic one, because they serve specs about the store's shape on disk,
// which assert no timestamp. A spec that asserts ordering wants openAt.
func closedStoreAt(t *testing.T, path string) {
	t.Helper()
	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open store at %s: %v", path, err)
	}
	if _, aerr := st.Append(context.Background(), sample("permissions")); aerr != nil {
		t.Fatalf("append: %v", aerr)
	}
	if cerr := st.Close(); cerr != nil {
		t.Fatalf("close store: %v", cerr)
	}
}

// openStoreAt creates a store at path and leaves it open, so its -wal and -shm
// sidecars exist for the duration of the spec.
//
// That is the real case the sidecar check answers rather than a contrivance:
// this store takes concurrent writes from several sessions, so another process
// holding it open is the normal state, and a session that died without a clean
// close leaves the sidecars behind too.
func openStoreAt(t *testing.T, path string) {
	t.Helper()
	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open store at %s: %v", path, err)
	}
	t.Cleanup(func() {
		if cerr := st.Close(); cerr != nil {
			t.Errorf("close store: %v", cerr)
		}
	})
	if _, aerr := st.Append(context.Background(), sample("permissions")); aerr != nil {
		t.Fatalf("append: %v", aerr)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, serr := os.Lstat(path + suffix); serr != nil {
			t.Fatalf("expected %s sidecar on an open store: %v", suffix, serr)
		}
	}
}

// requirePOSIXModes skips a spec whose subject is a POSIX permission bit.
//
// Windows has no such bits: Go synthesises a mode from the read-only attribute,
// so every writable file reports 0666 and every directory 0777. Asserting
// against that would measure the synthesis rather than anything this package
// does.
func requirePOSIXModes(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are synthesised on Windows")
	}
}

// chmod sets mode, failing the test rather than returning an error, so a spec's
// setup stays a single line.
func chmod(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

// versionOneStoreAt builds the store a binary from before migration 2 left
// behind: schema version 1, holding rows rows written with that version's
// column list.
//
// It runs the version-1 step of the ladder itself rather than going through
// Open, which would carry the store past version 1. The file is created 0600
// first, as Open does, so the store matches what a real one looks like on disk.
func versionOneStoreAt(t *testing.T, path string, rows int) {
	t.Helper()
	ctx := context.Background()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("create store file: %v", err)
	}
	if cerr := f.Close(); cerr != nil {
		t.Fatalf("close store file: %v", cerr)
	}

	db, err := sql.Open("sqlite", dsn(path, true, false))
	if err != nil {
		t.Fatalf("open raw handle: %v", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil {
			t.Errorf("close raw handle: %v", cerr)
		}
	}()
	for _, stmt := range migrations[0].stmts {
		if _, eerr := db.ExecContext(ctx, stmt); eerr != nil {
			t.Fatalf("apply version 1: %v", eerr)
		}
	}
	if _, eerr := db.ExecContext(ctx, "PRAGMA user_version = 1"); eerr != nil {
		t.Fatalf("set version 1: %v", eerr)
	}
	for i := range rows {
		insertVersionOneRow(t, db, "v1-"+strconv.Itoa(i))
	}
}

// insertVersionOneRow writes a row the way a version-1 binary does: naming
// exactly the version-1 columns, so a column added later takes whatever the
// schema gives a row that does not mention it.
func insertVersionOneRow(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), `INSERT INTO observation
		(id, recorded_at, class, observation, scope_kind, scope_ref, subject, agent)
		VALUES (?, '2026-01-01T00:00:00.000Z', 'legacy', 'Written by a version-1 binary.', 'user', '', '', 'old-client')`,
		id); err != nil {
		t.Fatalf("insert version-1 row: %v", err)
	}
}

// TestOpenMigratesAVersion1Store pins the store's first migration against a
// store that holds rows, which is the case every existing installation is in.
//
// The model column distinguishes three states, and the distinction is what
// makes the field's history readable in a store that can never be rewritten:
// a row written before the field existed, or by a version-1 binary still
// running after the upgrade, reads as predating it; a caller that omitted the
// field reads as an empty model; and a reported model reads as itself.
func TestOpenMigratesAVersion1Store(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")
	versionOneStoreAt(t, path, 1)
	ctx := context.Background()

	st := openAt(t, path)

	var version int
	if err := st.readDB.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != schemaVersion {
		t.Errorf("user_version = %d, want %d", version, schemaVersion)
	}

	reported := sample("reported")
	reported.Model = "example-model-1"
	if _, err := st.Append(ctx, reported); err != nil {
		t.Fatalf("append with a model: %v", err)
	}
	if _, err := st.Append(ctx, sample("omitted")); err != nil {
		t.Fatalf("append without a model: %v", err)
	}
	// A version-1 binary that was already running when the upgrade happened
	// keeps writing with its own column list.
	insertVersionOneRow(t, st.writeDB, "v1-straggler")

	page, err := st.List(ctx, Filter{Limit: 10})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if page.Total != 4 {
		t.Fatalf("total = %d, want 4: the migration must keep every existing row", page.Total)
	}

	for _, r := range page.Records {
		switch r.Class {
		case "legacy":
			if !r.PredatesModel || r.Model != "" {
				t.Errorf("row %s: PredatesModel = %v, Model = %q; want a row predating the field", r.ID, r.PredatesModel, r.Model)
			}
		case "omitted":
			if r.PredatesModel || r.Model != "" {
				t.Errorf("omitted row: PredatesModel = %v, Model = %q; want an empty reported model", r.PredatesModel, r.Model)
			}
		case "reported":
			if r.PredatesModel || r.Model != "example-model-1" {
				t.Errorf("reported row: PredatesModel = %v, Model = %q; want example-model-1", r.PredatesModel, r.Model)
			}
		}
	}

	type bucket struct {
		model    string
		predates bool
	}
	counts := map[bucket]int{}
	for _, m := range page.Models {
		counts[bucket{m.Model, m.PredatesModel}] = m.Count
	}
	want := map[bucket]int{
		{"", true}:                 2,
		{"", false}:                1,
		{"example-model-1", false}: 1,
	}
	if !maps.Equal(counts, want) {
		t.Errorf("model tally = %v, want %v: rows predating the field and rows that omitted it are separate buckets", counts, want)
	}
}

func TestOpenCreatesSchemaOnFirstRun(t *testing.T) {
	st := newStore(t)

	var version int
	if err := st.readDB.QueryRowContext(context.Background(), `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != schemaVersion {
		t.Errorf("user_version = %d, want %d", version, schemaVersion)
	}

	if _, err := st.Append(context.Background(), sample("smoke")); err != nil {
		t.Errorf("append against a freshly created schema: %v", err)
	}
}

func TestOpenIsIdempotentOnAnExistingStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")

	first := openAt(t, path)
	if _, err := first.Append(context.Background(), sample("first")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	second := openAt(t, path)
	page, err := second.List(context.Background(), Filter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	total := page.Total
	if total != 1 {
		t.Errorf("total = %d, want 1: reopening must not recreate or clear the schema", total)
	}
}

// TestOpenRefusesAStoreFromANewerBinary covers the one direction the migration
// ladder cannot handle by skipping steps.
//
// A store is per-machine and long-lived while binaries are not: an older copy
// lingering in ~/.local/bin can be launched against a store a newer one has
// already migrated. Reading forward is not possible, so the only safe response
// is to refuse with a message naming both versions. Without the guard the older
// binary opens the store as if nothing were wrong and fails later, at query
// time, with an opaque SQL error about a column it does not know about.
func TestOpenRefusesAStoreFromANewerBinary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "field-docket.db")

	st := openAt(t, path)
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Stand in for a store written by a future binary.
	future := schemaVersion + 1
	db, err := sql.Open("sqlite", dsn(path, true, false))
	if err != nil {
		t.Fatalf("open raw handle: %v", err)
	}
	if _, eerr := db.ExecContext(context.Background(),
		"PRAGMA user_version = "+strconv.Itoa(future)); eerr != nil {
		t.Fatalf("set future schema version: %v", eerr)
	}
	if cerr := db.Close(); cerr != nil {
		t.Fatalf("close raw handle: %v", cerr)
	}

	reopened, err := Open(context.Background(), path)
	if err == nil {
		if cerr := reopened.Close(); cerr != nil {
			t.Errorf("close: %v", cerr)
		}
		t.Fatal("opening a store from a newer binary succeeded, want refusal")
	}
	// The message has to name both versions: the operator's fix is to find the
	// newer binary, and a bare "unsupported schema" does not say which way the
	// mismatch runs.
	for _, want := range []string{strconv.Itoa(future), strconv.Itoa(schemaVersion)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name version %s", err, want)
		}
	}
}

// TestOpenEnablesWriteAheadLogging and TestOpenAppliesBusyTimeout look like
// implementation tests but are not: both claims are load-bearing for concurrent
// access, and a silent regression in either would surface as data unavailability
// under load rather than as an obvious failure.
func TestOpenEnablesWriteAheadLogging(t *testing.T) {
	st := newStore(t)

	for _, h := range st.handles() {
		var mode string
		if err := h.db.QueryRowContext(context.Background(), `PRAGMA journal_mode`).Scan(&mode); err != nil {
			t.Fatalf("%s handle: read journal_mode: %v", h.name, err)
		}
		if !strings.EqualFold(mode, "wal") {
			t.Errorf("%s handle journal_mode = %q, want wal", h.name, mode)
		}
	}
}

func TestOpenAppliesBusyTimeout(t *testing.T) {
	st := newStore(t)

	for _, h := range st.handles() {
		var ms int
		if err := h.db.QueryRowContext(context.Background(), `PRAGMA busy_timeout`).Scan(&ms); err != nil {
			t.Fatalf("%s handle: read busy_timeout: %v", h.name, err)
		}
		if ms != 5000 {
			t.Errorf("%s handle busy_timeout = %d, want 5000", h.name, ms)
		}
	}
}

// TestObservationCarriesNoAdjudicationState is the schema half of the
// recording/adjudication separation.
//
// The assertion is set-equality against the recording columns, so adding any
// column — adjudicated_at, resolved_at, a disposition — fails here. That is the
// intended outcome: adjudication state belongs on a future adjudication entity
// which references observations, never on the observation row itself.
func TestObservationCarriesNoAdjudicationState(t *testing.T) {
	st := newStore(t)

	rows, err := st.readDB.QueryContext(context.Background(), `PRAGMA table_info(observation)`)
	if err != nil {
		t.Fatalf("read table_info: %v", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			t.Errorf("close table_info rows: %v", cerr)
		}
	}()

	var got []string
	for rows.Next() {
		var (
			cid        int
			name, typ  string
			notNull    int
			defaultVal any
			pk         int
		)
		if serr := rows.Scan(&cid, &name, &typ, &notNull, &defaultVal, &pk); serr != nil {
			t.Fatalf("scan table_info: %v", serr)
		}
		got = append(got, name)
	}
	if rerr := rows.Err(); rerr != nil {
		t.Fatalf("iterate table_info: %v", rerr)
	}

	want := []string{
		"id", "recorded_at", "class", "observation",
		"scope_kind", "scope_ref", "subject", "agent", "model",
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("observation columns = %v, want %v\n"+
			"A column referring to any judgment about an observation breaks the "+
			"recording/adjudication separation; adjudication references "+
			"observations, never the reverse.", got, want)
	}
}

func TestRecordedObservationsCannotBeUpdated(t *testing.T) {
	st := newStore(t)
	rec, err := st.Append(context.Background(), sample("immutable"))
	if err != nil {
		t.Fatalf("append: %v", err)
	}

	_, uerr := st.writeDB.ExecContext(context.Background(),
		`UPDATE observation SET class = ? WHERE id = ?`, "rewritten", rec.ID)
	if uerr == nil {
		t.Fatal("an observation was updated; the append-only trigger did not fire")
	}
	if !strings.Contains(uerr.Error(), "append-only") {
		t.Errorf("update failed for the wrong reason: %v", uerr)
	}
}

func TestRecordedObservationsCannotBeDeleted(t *testing.T) {
	st := newStore(t)
	rec, err := st.Append(context.Background(), sample("immutable"))
	if err != nil {
		t.Fatalf("append: %v", err)
	}

	_, derr := st.writeDB.ExecContext(context.Background(),
		`DELETE FROM observation WHERE id = ?`, rec.ID)
	if derr == nil {
		t.Fatal("an observation was deleted; the append-only trigger did not fire")
	}
	if !strings.Contains(derr.Error(), "append-only") {
		t.Errorf("delete failed for the wrong reason: %v", derr)
	}
}
