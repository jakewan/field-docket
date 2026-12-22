package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"modernc.org/sqlite"
)

// ownerFunction makes OwnerOf callable from SQL. Selection has to agree with
// the owner a caller names on what counts as white space and case, and SQLite's
// own trim and lower know only ASCII: a row they read differently would be
// left out of an export and of the count that checks it alike.
const ownerFunction = "field_docket_owner_of"

func init() {
	// The driver adds the function to every connection opened after this.
	sqlite.MustRegisterDeterministicScalarFunction(ownerFunction, 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			scopeRef, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%s: scope_ref is %T, not text", ownerFunction, args[0])
			}
			return OwnerOf(scopeRef), nil
		})
}

// OwnerOf returns the owner a scope_ref names, the part before its first slash,
// or "" where it names none.
//
// White space around it is dropped. The recorder trims a scope_ref only at its
// ends, so "acme /widgets" is stored as it stands, and reading it as another
// owner would leave it behind without saying so.
func OwnerOf(scopeRef string) string {
	owner, _, found := strings.Cut(scopeRef, "/")
	if !found {
		return ""
	}
	return foldOwner(owner)
}

func foldOwner(owner string) string {
	return strings.ToLower(strings.TrimSpace(owner))
}

// NormalizeOwner returns owner in the form OwnerOf gives, or an error where it
// could not be the owner part of a scope_ref.
//
// A repository or a joined list is refused because it would almost always
// select nothing and say so as a count of zero, which reads as "no
// observations left to move" to whoever is about to delete the originals.
func NormalizeOwner(owner string) (string, error) {
	owner = foldOwner(owner)
	switch {
	case owner == "":
		return "", errors.New("the owner is blank; name the owner part of an owner/repo scope_ref")
	case strings.ContainsAny(owner, "/,"):
		return "", fmt.Errorf("%q is not one owner; pass only the part before the slash, one owner at a time", owner)
	}
	return owner, nil
}

// ownerPredicate selects observations whose scope_ref names one of owners, as
// OwnerOf reads it.
//
// It is separate from Filter because the two read an absent value in opposite
// ways. An empty Filter matches everything, which is right for a review and
// wrong here, where what is selected is bound for another store: no owners is
// an error. The comparison is exact rather than LIKE, in which an owner's
// underscore would match any character.
func ownerPredicate(owners []string) (string, []any, error) {
	if len(owners) == 0 {
		return "", nil, errors.New("no owner was given to select observations by")
	}
	args := make([]any, 0, len(owners))
	for _, o := range owners {
		owner, err := NormalizeOwner(o)
		if err != nil {
			return "", nil, err
		}
		args = append(args, owner)
	}
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(args)), ", ")
	return ` WHERE ` + ownerFunction + `(scope_ref) IN (` + marks + `)`, args, nil
}

// ExportOwners returns every observation belonging to one of owners, oldest
// first. It refuses an empty list or a blank owner; see ownerPredicate.
//
// The result is unbounded, unlike a review's, because a copy that stopped at a
// limit would be an incomplete one.
func (s *Store) ExportOwners(ctx context.Context, owners []string) ([]Record, error) {
	predicate, args, err := ownerPredicate(owners)
	if err != nil {
		return nil, err
	}
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT `+recordColumns+` FROM observation`+predicate+` ORDER BY recorded_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading observations: %w", err)
	}
	return scanRecords(rows, 0)
}

// CountOwners reports how many observations ExportOwners would return, without
// reading any of their text.
func (s *Store) CountOwners(ctx context.Context, owners []string) (int, error) {
	predicate, args, err := ownerPredicate(owners)
	if err != nil {
		return 0, err
	}
	var n int
	if serr := s.readDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM observation`+predicate, args...).Scan(&n); serr != nil {
		return 0, fmt.Errorf("counting observations: %w", serr)
	}
	return n, nil
}

// storedID is the form newUUIDv7 mints.
var storedID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// Validate reports why r could not be an observation read from a store. Its
// errors name the field and never the value, which may be observation text.
//
// The timestamp check is the load-bearing one: ordering, paging and the time
// filters compare recorded_at as a string, so a value in any other layout
// would be misplaced for good.
func (r Record) Validate() error {
	if !storedID.MatchString(r.ID) {
		return errors.New("id is not one a store assigns")
	}
	if at, err := time.Parse(timeLayout, r.RecordedAt); err != nil || formatTime(at) != r.RecordedAt {
		return errors.New("recorded_at is not in the stored timestamp layout")
	}
	for _, f := range []struct {
		name, value string
		required    bool
	}{
		{"class", r.Class, true},
		{"observation", r.Text, true},
		{"scope_kind", r.ScopeKind, true},
		{"scope_ref", r.ScopeRef, false},
		{"subject", r.Subject, false},
		{"agent", r.Agent, false},
		{"model", r.Model, false},
	} {
		if f.required && strings.TrimSpace(f.value) == "" {
			return fmt.Errorf("%s is blank", f.name)
		}
		if !utf8.ValidString(f.value) {
			return fmt.Errorf("%s is not valid UTF-8", f.name)
		}
	}
	return nil
}

// ImportResult says what became of each record given to Import.
type ImportResult struct {
	// Imported counts records written.
	Imported int

	// Present counts records the store already held, identical in every field.
	Present int

	// Differing lists the ids the store already held with other content. The
	// stored observation was kept.
	Differing []string
}

// Import writes records as they stand, keeping the id, timestamp and
// attribution each was given where it was first recorded, in one transaction.
//
// Leaving out an id already present is not a gate on recording. The
// observation is in the store, so nothing is lost, and the result reports it.
// Append remains the only way to record something new, and consults nothing.
//
// A stored observation that differs is kept, since it was altered out-of-band
// by someone and this store is where they did it. One deleted out-of-band
// leaves nothing to compare, so importing an older copy brings it back.
func (s *Store) Import(ctx context.Context, records []Record) (result ImportResult, err error) {
	// All of them before the first write, so the write lock is not taken for
	// input that will be refused.
	for i, r := range records {
		if verr := r.Validate(); verr != nil {
			return ImportResult{}, fmt.Errorf("record %d: %w", i+1, verr)
		}
	}

	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return ImportResult{}, fmt.Errorf("beginning import: %w", err)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("rolling back import: %w", rerr))
		}
	}()

	for _, r := range records {
		// The conflict clause names the id, where INSERT OR IGNORE would also
		// pass over a row that broke some other constraint.
		res, ierr := tx.ExecContext(ctx, insertObservation+` ON CONFLICT(id) DO NOTHING`, r.insertArgs()...)
		if ierr != nil {
			return ImportResult{}, fmt.Errorf("importing observation %s: %w", r.ID, ierr)
		}
		written, aerr := res.RowsAffected()
		if aerr != nil {
			return ImportResult{}, fmt.Errorf("importing observation %s: %w", r.ID, aerr)
		}
		if written > 0 {
			result.Imported++
			continue
		}
		stored, serr := scanRecord(tx.QueryRowContext(ctx,
			`SELECT `+recordColumns+` FROM observation WHERE id = ?`, r.ID))
		if serr != nil {
			return ImportResult{}, fmt.Errorf("comparing observation %s: %w", r.ID, serr)
		}
		if stored == r {
			result.Present++
		} else {
			result.Differing = append(result.Differing, r.ID)
		}
	}

	if cerr := tx.Commit(); cerr != nil {
		return ImportResult{}, fmt.Errorf("committing import: %w", cerr)
	}
	return result, nil
}
