// Package store persists observations in a local SQLite database.
//
// # Why SQLite
//
// The store takes concurrent writes from several agent sessions on one machine
// — three processes against one file is the normal case, not an edge case. That
// requirement disqualifies the simpler options rather than merely losing to
// them. A flat append-only log survives concurrent appends, but the adjudication
// step this store is built to accept next is a mutation, and mutating a flat
// file across processes means hand-rolling advisory locking and atomic rename:
// a worse SQLite. An embedded key-value store such as bbolt takes an exclusive
// lock for the lifetime of the open handle, and these servers hold their handle
// for a whole session, so the second session would block indefinitely.
//
// SQLite in WAL mode is the option where N long-lived processes each hold an
// open handle, readers never block writers, and exactly one writer proceeds at a
// time with a bounded retry.
//
// # Recording is separated from adjudication
//
// Append takes an observation and returns what was stamped. It accepts no state
// argument and performs no query, so "some stored state caused a write to be
// refused" is not expressible in its signature. The schema carries the other
// half: no column on the observation row refers to any judgment about it.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite" // registers the pure-Go "sqlite" driver
)

// sqliteBusy is SQLITE_BUSY. Declared here rather than imported from the
// driver's generated lib package, which is large and would be pulled in for one
// integer.
const sqliteBusy = 5

// Cold-start retry budget. See initialize.
const (
	initAttempts = 12
	initBackoff  = 25 * time.Millisecond
)

// sqliteNotADB is SQLITE_NOTADB, declared here for the same reason as
// sqliteBusy.
const sqliteNotADB = 26

// isBusy reports whether err is SQLite's "database is locked".
func isBusy(err error) bool {
	serr, ok := errors.AsType[*sqlite.Error](err)
	return ok && serr.Code() == sqliteBusy
}

// notAStoreIfNotADatabase reports a file SQLite cannot read as a database as
// ErrNotAStore, so a store path naming one is refused like another program's
// database rather than failing as though a store were broken. The original
// error stays in the chain, with anything joined to it. Any other error passes
// through unchanged.
func notAStoreIfNotADatabase(err error) error {
	if serr, ok := errors.AsType[*sqlite.Error](err); ok && serr.Code() == sqliteNotADB {
		return notADatabase(err)
	}
	return err
}

// timeLayout is the stored timestamp format: fixed width, always UTC.
//
// Fixed width is what makes lexicographic comparison equal chronological
// comparison, which is what lets the since/before filters be plain string
// comparisons that the indexes can serve. time.RFC3339Nano is unusable here
// because it strips trailing zeros, so its width varies and string ordering
// silently diverges from time ordering.
//
// The trailing Z is a literal character in Go's reference layout, not a zone
// token — Z07:00 is the token. Formatting a non-UTC time with this layout would
// stamp local wall-clock time wearing a UTC label, which is why every write goes
// through formatTime rather than calling Format directly.
const timeLayout = "2006-01-02T15:04:05.000Z"

// defaultLimit bounds a List that does not ask for a size.
const defaultLimit = 50

// formatTime renders t in the stored representation. The UTC conversion is the
// load-bearing half; see timeLayout.
func formatTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

// Observation is a caller-supplied observation, before the store stamps it.
//
// The observation text is Text rather than Observation: Record embeds this
// struct, and a field of the same name as its parent type resolves to the
// embedded struct instead of the string, which the compiler accepts and only
// fails at the database driver.
type Observation struct {
	Class     string
	Text      string
	ScopeKind string
	ScopeRef  string
	Subject   string
	Agent     string

	// Model is the model the caller reports it is running as, or "" when it
	// reported none.
	Model string
}

// Record is a persisted observation, as read back.
type Record struct {
	ID         string
	RecordedAt string
	Observation

	// PredatesModel marks a row written while the store had no model column,
	// so it carries no answer either way; Model is "" on such a row. It is
	// distinct from a caller that omitted the model, which is a recorded "".
	PredatesModel bool
}

// Filter narrows a List. Every field is optional; set fields combine with AND.
type Filter struct {
	Class     string
	ScopeKind string
	ScopeRef  string

	// Agent is compared byte for byte. The stored value is the client's name as
	// it supplied it, unnormalised, and the agent tally groups on that value,
	// so an exact match selects exactly one tally bucket.
	Agent string

	// Model is compared exactly. Callers normalise it the way the record path
	// does, so it matches the stored value.
	Model string

	// Since restricts to observations recorded at or after this instant.
	Since time.Time

	// Before and BeforeID are the backward-paging cursor and are used together:
	// the pair identifies the last row of the previous page. Before alone acts
	// as a coarse exclusive time bound. See List for why the pair is required
	// for correct paging.
	Before   time.Time
	BeforeID string

	// Limit caps the returned rows. Zero means defaultLimit.
	Limit int
}

// ClassCount is one row of the per-class tally over a filtered match.
type ClassCount struct {
	Class string
	Count int
}

// AgentCount is one row of the per-agent tally over a filtered match. An empty
// Agent is the bucket for observations recorded with no client name.
type AgentCount struct {
	Agent string
	Count int
}

// ModelCount is one row of the per-model tally over a filtered match. An
// empty Model is the bucket for observations whose caller reported none, and
// PredatesModel the bucket for rows written while the store had no model
// column; the two are never merged.
type ModelCount struct {
	Model         string
	PredatesModel bool
	Count         int
}

// Page is the result of a List: one page of observations, plus the size of and
// tallies over the whole match. Total and every tally span the match rather
// than the page, so they stay meaningful when the page is capped.
type Page struct {
	Records []Record
	Total   int
	Classes []ClassCount
	Agents  []AgentCount
	Models  []ModelCount
}

// Store is a handle on the observation database.
type Store struct {
	readDB  *sql.DB
	writeDB *sql.DB
	now     func() time.Time
}

// Option configures a Store at open time.
type Option func(*Store)

// WithClock replaces the wall clock, so specs can make ordering deterministic.
//
// Tests need this rather than merely preferring it: two observations recorded in
// the same millisecond tie on recorded_at, and the id tiebreak within a
// millisecond is random, so "most recent first" would be undefined.
//
// now must be safe for concurrent use. Append calls it, and several agent
// sessions record against one store at once; the default, time.Now, is safe, but
// a counter-based test clock needs its own synchronisation.
func WithClock(now func() time.Time) Option {
	return func(s *Store) { s.now = now }
}

// dsn builds a connection string for path.
//
// The pragmas are carried in the DSN rather than executed after sql.Open so the
// driver applies them to every pooled connection as it is created, and because
// the driver sorts busy_timeout to the front of the list — arming the busy
// handler before journal_mode runs (modernc.org/sqlite sqlite.go, "Push
// 'busy_timeout' first"). That ordering matters on a cold start, where
// several processes can race to flip a brand-new file into WAL and the loser
// needs to wait rather than fail. If the driver ever stopped sorting, a cold
// start under contention would fail outright rather than wait — loudly, not
// silently.
//
// writable selects the one asymmetric parameter, _txlock. See Open.
//
// existing is for OpenExisting, whose path may hold something that is not a
// store, so it must not change the file before the schema check refuses it. It
// adds SQLite's mode=rw, which opens read-write without the create the driver
// otherwise asks for, so a file that vanishes between OpenExisting's check and
// the open fails to open rather than coming back as a new store. And it leaves
// out journal_mode: a real store is already in WAL mode, which SQLite records
// in the file, while setting it would write a header into an empty file and
// switch another program's database to WAL.
func dsn(path string, writable, existing bool) string {
	params := []string{"_pragma=busy_timeout(5000)"}
	if !existing {
		params = append(params, "_pragma=journal_mode(WAL)")
	}
	params = append(params,
		// The standard WAL pairing. Crash-safe against process death; the
		// residual exposure is losing the most recently committed transactions
		// on a power cut, which is accepted because an fsync per observation
		// buys little for a local evidence log.
		"_pragma=synchronous(NORMAL)",
	)
	if writable {
		params = append(params, "_txlock=immediate")
	}
	if existing {
		params = append(params, "mode=rw")
	}
	return "file:" + uriPath(path) + "?" + strings.Join(params, "&")
}

// uriPath escapes path for the path component of a SQLite "file:" URI.
//
// Everything else that touches the store — the permission check, file creation,
// the startup report — acts on the path as written, so the URI must name that
// same file. SQLite decodes %HH escapes in a URI's path, ends the path at ? or #
// (https://sqlite.org/uri.html), reads a leading // as an authority, and reads
// the bare name :memory: as an in-memory database; the driver also splits the
// DSN at its first ? to find its own parameters. Left unescaped, any of those
// would open something other than the file checked, and the observations
// would go there instead.
func uriPath(path string) string {
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(path)
	if strings.HasPrefix(escaped, "//") {
		escaped = "/%2F" + escaped[2:]
	}
	// SQLite reads this exact name as its private in-memory database rather
	// than a file; spelled as a path into the working directory, it names the
	// file Open created.
	if escaped == ":memory:" {
		escaped = "./:memory:"
	}
	return escaped
}

// Open connects to the store at path, creating and migrating it if needed.
//
// Two handles, with two different DSNs. The split is not a micro-optimisation:
//
// Reads and writes are separated because issuing a second query while a *sql.Rows
// is still open would wait on a connection that the open Rows holds. On a single
// pooled handle that is a permanent deadlock, not a timeout, and List does
// exactly that when it tallies classes.
//
// _txlock=immediate is on the write handle only. The driver consumes it in
// exactly one place — the BeginTx path, gated on the transaction not being
// read-only (modernc.org/sqlite tx.go, newTx — the sole reader of beginMode) —
// so it governs the migration transaction and nothing else. An autocommit
// INSERT never reaches that path; it takes the write lock directly, so the
// deferred-lock-upgrade hazard the parameter exists to avoid does not arise on
// the record path at all. Putting it on the read handle would be
// actively harmful: any read transaction would then issue BEGIN IMMEDIATE, take
// a write lock, and serialise reviews against records — the opposite of what
// WAL is here to provide.
func Open(ctx context.Context, path string, opts ...Option) (*Store, error) {
	return open(ctx, path, false, opts)
}

// OpenExisting connects to a store that already exists at path, creating
// nothing: no directory, no file, and no schema. It is for reading a store
// that must not be made up on the spot — a snapshot source, whose copy replaces
// its destination — so a path holding no store, or a file whose schema was
// never created, is refused. A store written by an older binary is still
// migrated, as Open would migrate it.
func OpenExisting(ctx context.Context, path string, opts ...Option) (*Store, error) {
	return open(ctx, path, true, opts)
}

func open(ctx context.Context, path string, existing bool, opts []Option) (s *Store, err error) {
	// Fixed once, so every handle reaches the file that was checked: the read
	// handle connects on first use, and a relative path would then resolve
	// against whatever directory the caller had moved to by then.
	path, aerr := absolutePath(path)
	if aerr != nil {
		return nil, fmt.Errorf("resolving store path: %w", aerr)
	}
	// Before anything else touches the path: creating the file or connecting
	// to it is what would let SQLite delete a -wal it strands.
	if serr := StrandedWAL(path); serr != nil {
		return nil, serr
	}
	if existing {
		if _, serr := os.Stat(path); serr != nil {
			if errors.Is(serr, os.ErrNotExist) {
				return nil, fmt.Errorf("no store exists at %s", path)
			}
			return nil, fmt.Errorf("checking store %s: %w", path, serr)
		}
	} else {
		created, cerr := createStoreFile(path)
		if cerr != nil {
			return nil, cerr
		}
		// A file this open did not create may be another program's database.
		// It is admitted through a connection that changes nothing before the
		// store's own handles connect, because their DSN switches the file
		// into WAL mode on connecting — a lasting change to someone else's
		// file, made before migrate could refuse it.
		if !created {
			if perr := probe(ctx, path); perr != nil {
				return nil, fmt.Errorf("opening %s: %w", path, notAStoreIfNotADatabase(perr))
			}
		}
	}

	st := &Store{now: time.Now}
	for _, opt := range opts {
		opt(st)
	}

	// From here on a failure must close whatever is already open, or the caller
	// gets an error and a leaked handle.
	defer func() {
		if err != nil {
			err = errors.Join(err, st.Close())
			s = nil
		}
	}()

	writeDB, werr := sql.Open("sqlite", dsn(path, true, existing))
	if werr != nil {
		return nil, fmt.Errorf("opening store for writing: %w", werr)
	}
	st.writeDB = writeDB
	// One connection, so writes from this process serialise here rather than
	// contending in SQLite. That leaves the busy handler responsible only for
	// cross-process contention, which is what it is good at.
	writeDB.SetMaxOpenConns(1)

	readDB, rerr := sql.Open("sqlite", dsn(path, false, existing))
	if rerr != nil {
		return nil, fmt.Errorf("opening store for reading: %w", rerr)
	}
	st.readDB = readDB

	if ierr := initialize(ctx, writeDB, existing); ierr != nil {
		// A refusal names the path, since the operator has to find the file
		// that is not a store; on the creating path that is a file replaced
		// after the probe.
		ierr = notAStoreIfNotADatabase(ierr)
		if existing || errors.Is(ierr, ErrNotAStore) {
			return nil, fmt.Errorf("opening %s: %w", path, ierr)
		}
		return nil, ierr
	}

	return st, nil
}

// createStoreFile makes the store's directory and an empty store file, leaving
// an existing file alone.
//
// The file is created with restrictive permissions before the driver can.
// SQLite stamps the -wal and -shm sidecars with the main file's mode when it
// creates them, during the first WAL-mode open — earlier than any chmod could
// run. Observations can carry project detail, so the mode has to be right at
// creation rather than corrected afterwards.
//
// created reports whether this call made the file, as opposed to finding one.
func createStoreFile(path string) (created bool, err error) {
	_, lerr := os.Lstat(path)
	return prepareStoreFile(path, !errors.Is(lerr, os.ErrNotExist))
}

// prepareStoreFile is createStoreFile once whether anything was at path
// before the directory was made is known: foundBefore.
//
// Where nothing was, the permission check found nothing to inspect, so a file
// found now is one nothing has looked at. Usually that is another session's
// store, created as this one started, and it sits in the directory made for
// it. But the directory made is path's lexical parent, which filepath.Dir
// cleans, while the kernel takes a ".." from wherever a link before it leads;
// a missing component that the directory supplies can then turn path toward
// a store elsewhere, and that one is refused rather than opened unchecked.
func prepareStoreFile(path string, foundBefore bool) (created bool, err error) {
	if merr := os.MkdirAll(filepath.Dir(path), 0o700); merr != nil {
		return false, fmt.Errorf("creating store directory: %w", merr)
	}
	// Making a directory can change where the path leads: a component that
	// was missing now exists, and a link and ".." after it can then reach a
	// -wal the first check could not see. So the check is made again before
	// the file it would protect is created.
	if serr := StrandedWAL(path); serr != nil {
		return false, serr
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	switch {
	case err == nil:
		if cerr := f.Close(); cerr != nil {
			return false, fmt.Errorf("closing newly created store file: %w", cerr)
		}
		return true, nil
	case !errors.Is(err, os.ErrExist):
		return false, fmt.Errorf("creating store file: %w", err)
	}
	if !foundBefore {
		if merr := movedOnMaking(path); merr != nil {
			return false, merr
		}
	}
	return false, nil
}

// movedOnMaking refuses a path whose file is not in the directory made for
// it.
func movedOnMaking(path string) error {
	made, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("resolving store directory: %w", err)
	}
	db, err := resolveDatabasePath(path)
	if err != nil {
		return fmt.Errorf("resolving store path: %w", err)
	}
	if filepath.Dir(db) == made {
		return nil
	}
	return fmt.Errorf("%w: it now leads to %s, whose permissions were not checked; "+
		"to use that store, name it as the store path so they are checked before it is opened",
		ErrPathMoved, db)
}

// probe admits the database at path as Open would, through a connection that
// creates nothing and sets no journal mode, inside a read-only transaction, so
// a database refused here is left exactly as it was found.
func probe(ctx context.Context, path string) (err error) {
	db, err := sql.Open("sqlite", dsn(path, false, true))
	if err != nil {
		return fmt.Errorf("opening for inspection: %w", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("closing inspection: %w", cerr))
		}
	}()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("beginning inspection: %w", err)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("ending inspection: %w", rerr))
		}
	}()
	_, _, err = admit(ctx, tx, false)
	return err
}

// initialize establishes the connection and brings the schema up to date,
// retrying while SQLite reports the database as locked.
//
// The retry exists for one specific race, and it is not one busy_timeout covers.
// Switching a database into WAL mode needs a brief exclusive lock, and SQLite
// returns SQLITE_BUSY for that transition immediately rather than invoking the
// busy handler — so when several sessions start against a store that does not
// exist yet, the losers fail outright instead of waiting. Every other contended
// operation is handled by busy_timeout.
//
// This only ever bites on a genuinely new store: WAL mode is recorded in the
// database header, so once any process has set it, later opens see it already
// set and the pragma becomes a lock-free no-op. The budget is therefore sized
// for a cold-start stampede, not for steady-state contention.
//
// The SQLITE_BUSY claim above is empirical rather than read off a specification,
// and TestSeparateProcessesRecordConcurrentlyWithoutLoss is the evidence:
// shrinking the budget to one attempt makes it fail with SQLITE_BUSY well inside
// the busy_timeout window. It fails only under repetition, though — a single run
// passes with the retry gone — so do not read one green run as showing this is
// dead code.
func initialize(ctx context.Context, writeDB *sql.DB, existing bool) error {
	var err error
	for attempt := range initAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(ctx.Err(), err)
			case <-time.After(time.Duration(attempt) * initBackoff):
			}
		}

		if err = writeDB.PingContext(ctx); err != nil {
			if isBusy(err) {
				continue
			}
			return fmt.Errorf("connecting to store: %w", err)
		}
		if err = migrate(ctx, writeDB, existing); err != nil {
			if isBusy(err) {
				continue
			}
			return err
		}
		return nil
	}
	return fmt.Errorf("store stayed locked through %d attempts: %w", initAttempts, err)
}

// Close releases both handles, reporting any failure from either.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil {
			errs = append(errs, fmt.Errorf("closing store read handle: %w", err))
		}
		s.readDB = nil
	}
	if s.writeDB != nil {
		if err := s.writeDB.Close(); err != nil {
			errs = append(errs, fmt.Errorf("closing store write handle: %w", err))
		}
		s.writeDB = nil
	}
	return errors.Join(errs...)
}

// Append records o and returns it as stamped.
//
// This is the whole write path. It takes no state argument, reads nothing, and
// can fail only on a storage error — there is no branch on which stored data
// could cause an observation to be dropped.
func (s *Store) Append(ctx context.Context, o Observation) (Record, error) {
	at := s.now()
	id, err := newUUIDv7(at)
	if err != nil {
		return Record{}, err
	}
	rec := Record{ID: id, RecordedAt: formatTime(at), Observation: o}

	const insert = `INSERT INTO observation
		(id, recorded_at, class, observation, scope_kind, scope_ref, subject, agent, model)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

	if _, ierr := s.writeDB.ExecContext(ctx, insert,
		rec.ID, rec.RecordedAt, o.Class, o.Text,
		o.ScopeKind, o.ScopeRef, o.Subject, o.Agent, o.Model,
	); ierr != nil {
		return Record{}, fmt.Errorf("recording observation: %w", ierr)
	}
	return rec, nil
}

// where renders f as a SQL predicate and its bind arguments.
func (f Filter) where() (string, []any) {
	var clauses []string
	var args []any

	if f.Class != "" {
		clauses = append(clauses, "class = ?")
		args = append(args, f.Class)
	}
	if f.ScopeKind != "" {
		clauses = append(clauses, "scope_kind = ?")
		args = append(args, f.ScopeKind)
	}
	if f.ScopeRef != "" {
		clauses = append(clauses, "scope_ref = ?")
		args = append(args, f.ScopeRef)
	}
	if f.Agent != "" {
		clauses = append(clauses, "agent = ?")
		args = append(args, f.Agent)
	}
	if f.Model != "" {
		clauses = append(clauses, "model = ?")
		args = append(args, f.Model)
	}
	if !f.Since.IsZero() {
		clauses = append(clauses, "recorded_at >= ?")
		args = append(args, formatTime(f.Since))
	}

	switch {
	case !f.Before.IsZero() && f.BeforeID != "":
		// The paging cursor. Row-value comparison against the full sort key, so
		// a page boundary that lands inside a cluster of same-millisecond
		// observations resumes within that cluster instead of skipping the rest
		// of it. The observation_by_recorded index serves this directly.
		clauses = append(clauses, "(recorded_at, id) < (?, ?)")
		args = append(args, formatTime(f.Before), f.BeforeID)
	case !f.Before.IsZero():
		// Coarse time bound with no cursor. Correct as a filter; not sufficient
		// for paging, which is why the tools require the pair.
		clauses = append(clauses, "recorded_at < ?")
		args = append(args, formatTime(f.Before))
	}

	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// List returns a page of observations newest first, with the total size of the
// match and every tally over that whole match.
//
// Every read runs in one read-only transaction. Without it each query would be
// its own autocommit read and so read its own WAL snapshot — whichever pooled
// connection it ran on — and a concurrent write landing between them would
// produce a total that disagrees with the page: a caller reasoning over numbers
// no single state of the store ever held. The transaction is opened read-only
// explicitly so it begins with a plain BEGIN rather than acquiring a write lock.
func (s *Store) List(ctx context.Context, f Filter) (page Page, err error) {
	limit := f.Limit
	if limit <= 0 {
		limit = defaultLimit
	}

	tx, err := s.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Page{}, fmt.Errorf("beginning review: %w", err)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("closing review: %w", rerr))
		}
	}()

	predicate, args := f.where()

	const columns = `id, recorded_at, class, observation, scope_kind, scope_ref, subject, agent, model`
	pageQuery := `SELECT ` + columns + ` FROM observation` + predicate +
		` ORDER BY recorded_at DESC, id DESC LIMIT ?`

	rows, qerr := tx.QueryContext(ctx, pageQuery, append(append([]any{}, args...), limit)...)
	if qerr != nil {
		return Page{}, fmt.Errorf("reading observations: %w", qerr)
	}

	recs := make([]Record, 0, limit)
	for rows.Next() {
		var r Record
		var model sql.NullString
		if serr := rows.Scan(
			&r.ID, &r.RecordedAt, &r.Class, &r.Text,
			&r.ScopeKind, &r.ScopeRef, &r.Subject, &r.Agent, &model,
		); serr != nil {
			return Page{}, errors.Join(
				fmt.Errorf("decoding observation: %w", serr), rows.Close())
		}
		r.Model, r.PredatesModel = model.String, !model.Valid
		recs = append(recs, r)
	}
	// rows.Err() reports a failure that ended iteration early. Skipping it would
	// silently return a short page, which under concurrency is indistinguishable
	// from data loss.
	if rerr := rows.Err(); rerr != nil {
		return Page{}, errors.Join(
			fmt.Errorf("reading observations: %w", rerr), rows.Close())
	}
	// The page is fully materialised above, so the rows can be released before
	// the aggregate queries run on the same pinned connection.
	if cerr := rows.Close(); cerr != nil {
		return Page{}, fmt.Errorf("closing observation rows: %w", cerr)
	}

	var total int
	countQuery := `SELECT COUNT(*) FROM observation` + predicate
	if cerr := tx.QueryRowContext(ctx, countQuery, args...).Scan(&total); cerr != nil {
		return Page{}, fmt.Errorf("counting observations: %w", cerr)
	}

	classRows, classErr := tally(ctx, tx, tallyByClass, predicate, args)
	if classErr != nil {
		return Page{}, classErr
	}
	classes := make([]ClassCount, 0, len(classRows))
	for _, r := range classRows {
		classes = append(classes, ClassCount{Class: r.value.String, Count: r.count})
	}

	agentRows, agentErr := tally(ctx, tx, tallyByAgent, predicate, args)
	if agentErr != nil {
		return Page{}, agentErr
	}
	agents := make([]AgentCount, 0, len(agentRows))
	for _, r := range agentRows {
		agents = append(agents, AgentCount{Agent: r.value.String, Count: r.count})
	}

	modelRows, modelErr := tally(ctx, tx, tallyByModel, predicate, args)
	if modelErr != nil {
		return Page{}, modelErr
	}
	models := make([]ModelCount, 0, len(modelRows))
	for _, r := range modelRows {
		models = append(models, ModelCount{
			Model: r.value.String, PredatesModel: !r.value.Valid, Count: r.count,
		})
	}

	return Page{Records: recs, Total: total, Classes: classes, Agents: agents, Models: models}, nil
}

// tallyColumn names a column a review tallies by. It is interpolated into SQL,
// because SQL cannot bind an identifier, so it is a distinct type with fixed
// values: a caller-supplied string would need a visible conversion to reach
// the query.
type tallyColumn string

const (
	tallyByClass tallyColumn = "class"
	tallyByAgent tallyColumn = "agent"
	tallyByModel tallyColumn = "model"
)

// tallyRow is one group of a tally: a column value and how many rows hold it.
// The value is nullable because a column added by a later migration is NULL on
// rows written before it, and GROUP BY keeps those as a group of their own.
type tallyRow struct {
	value sql.NullString
	count int
}

// tally counts the rows matching predicate by the value of column, most
// frequent first and then by value, so the order is stable between calls.
//
// It takes the review's transaction rather than a handle so every tally reads
// the same snapshot as the page and the count.
func tally(ctx context.Context, tx *sql.Tx, column tallyColumn, predicate string, args []any) ([]tallyRow, error) {
	col := string(column)
	query := `SELECT ` + col + `, COUNT(*) FROM observation` + predicate +
		` GROUP BY ` + col + ` ORDER BY COUNT(*) DESC, ` + col + ` ASC`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("tallying by %s: %w", column, err)
	}
	out := make([]tallyRow, 0, 8)
	for rows.Next() {
		var r tallyRow
		if serr := rows.Scan(&r.value, &r.count); serr != nil {
			return nil, errors.Join(
				fmt.Errorf("decoding %s tally: %w", column, serr), rows.Close())
		}
		out = append(out, r)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, errors.Join(
			fmt.Errorf("tallying by %s: %w", column, rerr), rows.Close())
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("closing %s tally rows: %w", column, cerr)
	}
	return out, nil
}

// Snapshot writes a consistent single-file copy of the store to dest.
//
// VACUUM INTO runs against a live database and produces a copy with no WAL
// sidecars, which is what makes the result safe to hand to a file-copying backup
// tool. Copying the database file directly can capture a mid-transaction state
// that will not open.
func (s *Store) Snapshot(ctx context.Context, dest string) (err error) {
	// VACUUM INTO refuses to overwrite, so write beside the target and rename.
	// The rename also means a reader of dest never sees a partial snapshot.
	//
	// The intermediate is staged inside its own directory rather than directly
	// beside dest, because the mode SQLite gives it cannot be set in advance.
	// VACUUM INTO creates its destination itself, at SQLITE_DEFAULT_FILE_PERMISSIONS
	// adjusted by the umask — 0644 under the common umask 022 — and the chmod
	// below cannot run until the copy is finished. Staging in a directory
	// os.MkdirTemp creates without group or other access means that interval is
	// unreachable rather than merely brief, which matters because the file
	// holds the whole corpus. The directory's generated name also keeps two
	// overlapping runs — a scheduled one and a manual one, say — from
	// colliding, and putting it in dest's own directory keeps the rename on one
	// filesystem and therefore atomic.
	stage, serr := os.MkdirTemp(filepath.Dir(dest), ".field-docket-snapshot-*")
	if serr != nil {
		return fmt.Errorf("reserving snapshot staging directory: %w", serr)
	}
	tmpPath := filepath.Join(stage, "snapshot.db")

	// Unconditional, unlike a cleanup that only fires on failure: on the success
	// path the intermediate is renamed away but its staging directory is not,
	// and leaving those behind would litter a directory a backup tool may well
	// be watching. On the failure path the directory still holds a partial copy
	// of the observations, which nothing else will clear.
	defer func() {
		if rerr := os.RemoveAll(stage); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("clearing snapshot staging directory: %w", rerr))
		}
	}()

	if _, verr := s.readDB.ExecContext(ctx, `VACUUM INTO ?`, tmpPath); verr != nil {
		return fmt.Errorf("writing snapshot: %w", verr)
	}

	// The copy is checked, not only the source, because the two are read on
	// different connections: the read handle opens the path afresh when the
	// copy runs, so a source replaced since the store was opened — a
	// re-pointed directory link, say — is what VACUUM INTO copies. Checking
	// the bytes about to replace dest covers that window whatever opened it.
	if cerr := checkCopy(ctx, tmpPath); cerr != nil {
		return cerr
	}

	// The mode is not inherited from the source: VACUUM INTO opens its
	// destination as a main database, which SQLite creates at its own default
	// rather than at the source's mode — unlike the -wal/-shm sidecars, which do
	// inherit. Without this the backup, the one path designed to carry
	// observations off the machine, would be the widest exposure of a corpus
	// whose only confidentiality boundary is filesystem permissions. Applied
	// before the rename so dest is never briefly readable by anyone else.
	if cerr := os.Chmod(tmpPath, 0o600); cerr != nil {
		return fmt.Errorf("securing snapshot: %w", cerr)
	}
	if rerr := os.Rename(tmpPath, dest); rerr != nil {
		return fmt.Errorf("moving snapshot into place: %w", rerr)
	}
	return nil
}

// checkCopy refuses a snapshot copy that is not a docket, before it can
// replace the destination.
//
// The application ID is all it needs: opening the source stamps an unmarked
// store once its schema shows it to be one, and VACUUM INTO carries the
// header's application ID into the copy, so the copy of a store always has it.
//
// The copy is opened immutable and read-only: it is a file this process has
// just written and nothing else holds, so SQLite needs no locks and creates no
// sidecars beside it in the staging directory.
func checkCopy(ctx context.Context, path string) (err error) {
	db, err := sql.Open("sqlite", "file:"+uriPath(path)+"?mode=ro&immutable=1")
	if err != nil {
		return fmt.Errorf("opening snapshot copy: %w", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("closing snapshot copy: %w", cerr))
		}
	}()
	var appID int
	if serr := db.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&appID); serr != nil {
		return fmt.Errorf("reading snapshot copy's application ID: %w", serr)
	}
	if appID != applicationID {
		return fmt.Errorf("checking snapshot copy, which is %w; the source changed after it was opened, and the destination was left as it was", ErrNotAStore)
	}
	return nil
}
