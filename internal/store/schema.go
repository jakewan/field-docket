package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// schemaVersion is the version the migration ladder brings a store up to. It is
// recorded in SQLite's user_version header field.
const schemaVersion = 2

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

	var current int
	if serr := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current); serr != nil {
		return fmt.Errorf("reading schema version: %w", serr)
	}

	// The ladder only climbs, so a store already past this binary's version is
	// the one case it cannot handle by skipping steps. Refusing here is what
	// makes that a legible error rather than an opaque failure at query time
	// about a column this binary has never heard of. Reachable in normal use: a
	// store outlives the binaries that open it, and an older copy lingering in
	// ~/.local/bin can be launched against a store a newer one has migrated.
	// Checked before any migration step runs, so a database another program
	// keeps is refused untouched. The version alone is no evidence: every
	// program numbers its schema from one.
	if existing {
		if current == 0 {
			return errNotAStore
		}
		has, herr := holdsObservations(ctx, tx)
		if herr != nil {
			return herr
		}
		if !has {
			return errNotAStore
		}
	}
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

	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("committing schema migration: %w", cerr)
	}
	return nil
}

// rowQueryer is what holdsObservations needs, satisfied by both a transaction
// and a connection pool.
type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// holdsObservations reports whether db has this store's observation table,
// the evidence that a database is a docket rather than one that merely shares
// a schema version number with it.
func holdsObservations(ctx context.Context, db rowQueryer) (bool, error) {
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'observation'`).Scan(&n); err != nil {
		return false, fmt.Errorf("reading schema: %w", err)
	}
	return n == 1, nil
}
