package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// schemaVersion is the version the migration ladder brings a store up to. It is
// recorded in SQLite's user_version header field.
const schemaVersion = 2

// applicationID marks a database file as a field-docket store, in the header
// field SQLite designates for a program to say a file is its own
// (https://www.sqlite.org/pragma.html#pragma_application_id); file(1) and
// other tools read it there. It is the ASCII bytes "FDKT". user_version cannot
// serve, since every program numbers its schema from one.
const applicationID = 0x46444B54

// migration is one step of the ladder. Statements run in order, inside the
// single transaction that also bumps user_version, so a partially-applied
// migration cannot be observed.
type migration struct {
	version int
	stmts   []string
}

// migrations is the ordered ladder. Steps are appended, never edited: an
// already-migrated store will not re-run a step whose version it has passed.
//
// The DDL lives here as Go literals rather than embedded .sql files so the
// schema is greppable from the specs that assert against it.
var migrations = []migration{
	{
		version: 1,
		stmts: []string{
			// No column here refers to adjudication, and none ever may. The
			// dependency direction is the invariant: a future adjudication
			// entity references observations; observations never reference it.
			// A column such as adjudicated_at or resolved_at would give a
			// writer something to consult, and "recording is never gated"
			// would then erode by drift rather than by decision.
			//
			// STRICT rejects type confusion at write time instead of returning
			// a surprise at read time.
			//
			// scope_kind deliberately carries no CHECK constraint. The
			// recommended vocabulary (project, user) is published in the tool
			// schema, but constraining it here would hard-code one caller's
			// vocabulary into a general-purpose store, and widening it later
			// would mean SQLite's twelve-step table rebuild in a store whose
			// triggers exist to make rewriting rows impossible.
			`CREATE TABLE observation (
				id          TEXT NOT NULL PRIMARY KEY,
				recorded_at TEXT NOT NULL,
				class       TEXT NOT NULL,
				observation TEXT NOT NULL,
				scope_kind  TEXT NOT NULL,
				scope_ref   TEXT NOT NULL DEFAULT '',
				subject     TEXT NOT NULL DEFAULT '',
				agent       TEXT NOT NULL DEFAULT ''
			) STRICT`,

			// (recorded_at DESC, id DESC) is both the sort order and the keyset
			// cursor's key; the id column is part of it because recorded_at is
			// not unique when several sessions record concurrently.
			`CREATE INDEX observation_by_recorded ON observation(recorded_at DESC, id DESC)`,
			`CREATE INDEX observation_by_class ON observation(class, recorded_at DESC)`,
			`CREATE INDEX observation_by_scope ON observation(scope_kind, scope_ref, recorded_at DESC)`,

			// Append-only, enforced by the engine rather than by discipline.
			// This blocks mutation for every in-band caller; it is not
			// tamper-proofing, since DROP TRIGGER is ordinary SQL. That escape
			// is deliberate — it is the documented redaction path for an
			// observation that captured something sensitive — but it means the
			// guarantee is "no accidental mutation", not "no mutation".
			`CREATE TRIGGER observation_no_update BEFORE UPDATE ON observation
			 BEGIN SELECT RAISE(ABORT, 'observation is append-only'); END`,
			`CREATE TRIGGER observation_no_delete BEFORE DELETE ON observation
			 BEGIN SELECT RAISE(ABORT, 'observation is append-only'); END`,
		},
	},
	{
		version: 2,
		stmts: []string{
			// model is the model the calling agent reports it is running as. It
			// holds that caller's assertion and nothing else: a model identity
			// some other party asserts, such as the client software, is a
			// different claim and belongs in a column of its own, or rows of the
			// two kinds become indistinguishable.
			//
			// Nullable with no default, so the three states a row can be in stay
			// apart for good: NULL is a row written while the column did not
			// exist — before this step, or afterwards by a version-1 binary still
			// running, whose INSERT names its own columns — '' is a caller that
			// omitted the field, and anything else is a reported model.
			`ALTER TABLE observation ADD COLUMN model TEXT`,
		},
	},
}

// migrate brings db up to schemaVersion, applying only the steps it has not
// already passed.
//
// The whole ladder runs inside one BEGIN IMMEDIATE transaction, which is what
// makes concurrent first-runs safe: several agent sessions starting at once
// would otherwise each read user_version 0 and each try to create the table.
// An immediate transaction takes the write lock up front, so the losers block
// on the busy handler and then observe the winner's committed user_version.
//
// existing refuses a database whose schema was never created rather than
// creating it, for OpenExisting.
func migrate(ctx context.Context, db *sql.DB, existing bool) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning schema migration: %w", err)
	}
	defer func() {
		// A rollback after a successful commit reports ErrTxDone. That is the
		// normal path here, so it is tolerated explicitly rather than blanked —
		// errcheck runs with check-blank, and silencing it would also silence a
		// real rollback failure.
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("rolling back schema migration: %w", rerr))
		}
	}()

	// Admitted before any migration step runs, so a database another program
	// keeps is refused before the store's schema or application ID is written
	// to it. Open has already probed a file it did not create, leaving it
	// untouched; this repeats the check under the write lock, for a file
	// replaced in between, which the store's connection has by then switched
	// into WAL mode — a change this check comes too late to prevent.
	current, appID, err := admit(ctx, tx, existing)
	if err != nil {
		return err
	}

	// The ladder only climbs, so a store already past this binary's version is
	// the one case it cannot handle by skipping steps. Refusing here is what
	// makes that a legible error rather than an opaque failure at query time
	// about a column this binary has never heard of. Reachable in normal use: a
	// store outlives the binaries that open it, and an older copy lingering in
	// ~/.local/bin can be launched against a store a newer one has migrated.
	if current > schemaVersion {
		return fmt.Errorf(
			"store schema version %d is newer than this binary supports (%d); upgrade field-docket",
			current, schemaVersion)
	}

	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		for _, stmt := range m.stmts {
			if _, eerr := tx.ExecContext(ctx, stmt); eerr != nil {
				return fmt.Errorf("applying schema version %d: %w", m.version, eerr)
			}
		}
	}

	if current < schemaVersion {
		// PRAGMA does not accept bind parameters, so the version is
		// interpolated. It is an untainted package constant, never caller
		// input.
		setVersion := fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)
		if _, eerr := tx.ExecContext(ctx, setVersion); eerr != nil {
			return fmt.Errorf("recording schema version %d: %w", schemaVersion, eerr)
		}
	}

	// Stamped only where unset: an ID some other program wrote is left as it
	// is, and a store opened under that claim is not one OpenExisting accepts.
	if appID == 0 {
		setID := fmt.Sprintf(`PRAGMA application_id = %d`, applicationID)
		if _, eerr := tx.ExecContext(ctx, setID); eerr != nil {
			return fmt.Errorf("recording application ID: %w", eerr)
		}
	}

	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("committing schema migration: %w", cerr)
	}
	return nil
}

// ErrNotAStore reports a file that is not a field-docket store: an empty
// file left by an interrupted first open, a database another program keeps,
// or a file that is not an SQLite database at all.
var ErrNotAStore = errors.New("not a field-docket store")

// admit reads the database's schema version and application ID and decides
// whether it may be opened as a store, before anything is written to it.
//
// A database with no schema version and no schema objects at all is a store
// not yet made — a file Open just created, or one an interrupted first open
// left empty — and Open may make it one. OpenExisting never may, since a
// snapshot of a store just made would be an empty docket copied over a
// backup. Anything else must be identified as a store.
func admit(ctx context.Context, tx *sql.Tx, existing bool) (version, appID int, err error) {
	if serr := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); serr != nil {
		return 0, 0, fmt.Errorf("reading schema version: %w", serr)
	}
	if serr := tx.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&appID); serr != nil {
		return 0, 0, fmt.Errorf("reading application ID: %w", serr)
	}
	if !existing && version == 0 && appID == 0 {
		var objects int
		if serr := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master`).Scan(&objects); serr != nil {
			return 0, 0, fmt.Errorf("reading schema: %w", serr)
		}
		if objects == 0 {
			return version, appID, nil
		}
	}
	if ierr := identify(ctx, tx, version, appID); ierr != nil {
		return 0, 0, ierr
	}
	return version, appID, nil
}

// identify decides whether the database a transaction is open on is a
// field-docket store, before anything is written to it.
//
// The application ID is the evidence SQLite designates, so it decides where it
// is set: this store's ID accepts, another program's refuses. A store written
// before stores carried the ID has none, and for it the schema is the only
// evidence left: its observation columns must be exactly those the migration
// ladder produces at the version it declares. A version alone proves nothing,
// since every program numbers its schema from one, and nor does a table name.
// Only columns are compared, not the whole schema: dropping the append-only
// triggers is the documented way to redact an observation, and a store that
// has been redacted is still a store.
func identify(ctx context.Context, tx *sql.Tx, version, appID int) error {
	switch {
	case appID == applicationID:
		return nil
	case appID != 0:
		return fmt.Errorf("%w: it belongs to another program (application ID %#x)", ErrNotAStore, appID)
	case version == 0:
		return fmt.Errorf("%w: it has no field-docket schema", ErrNotAStore)
	case version < 0:
		// No store has one, and below the first migration the reference
		// schema is empty, so an empty observation table would match it.
		return fmt.Errorf("%w: its schema version %d is one no store has", ErrNotAStore, version)
	}

	want, err := ladderColumns(ctx, version)
	if err != nil {
		return err
	}
	got, err := observationColumns(ctx, tx)
	if err != nil {
		return err
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("%w: its observation table is not the one schema version %d defines", ErrNotAStore, version)
	}
	return nil
}

// column is one row of SQLite's table_info for the observation table.
type column struct {
	name    string
	typ     string
	notNull bool
	dflt    sql.NullString
	pk      int
}

// rowsQueryer is what observationColumns needs, satisfied by both a
// transaction and a connection pool.
type rowsQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// observationColumns lists the observation table's columns in declaration
// order, empty where the database has no such table.
func observationColumns(ctx context.Context, db rowsQueryer) (cols []column, err error) {
	rows, err := db.QueryContext(ctx,
		`SELECT name, type, "notnull", dflt_value, pk FROM pragma_table_info('observation') ORDER BY cid`)
	if err != nil {
		return nil, fmt.Errorf("reading the observation table's columns: %w", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("closing column listing: %w", cerr))
		}
	}()
	for rows.Next() {
		var c column
		if serr := rows.Scan(&c.name, &c.typ, &c.notNull, &c.dflt, &c.pk); serr != nil {
			return nil, fmt.Errorf("reading a column: %w", serr)
		}
		cols = append(cols, c)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("listing columns: %w", rerr)
	}
	return cols, nil
}

// ladderColumns builds the observation table the migration ladder produces at
// version in a private in-memory database, and lists its columns. Deriving the
// expected shape from the ladder itself, rather than from a list kept beside
// it, means a later migration is covered without anyone remembering to update
// the check.
func ladderColumns(ctx context.Context, version int) (cols []column, err error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, fmt.Errorf("opening reference schema: %w", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("closing reference schema: %w", cerr))
		}
	}()
	// Each connection to :memory: is a database of its own, so the pool is
	// held to one for the statements and the listing to see the same one.
	db.SetMaxOpenConns(1)

	for _, m := range migrations {
		if m.version > version {
			break
		}
		for _, stmt := range m.stmts {
			if _, eerr := db.ExecContext(ctx, stmt); eerr != nil {
				return nil, fmt.Errorf("building reference schema version %d: %w", m.version, eerr)
			}
		}
	}
	return observationColumns(ctx, db)
}
