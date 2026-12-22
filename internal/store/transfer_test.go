package store

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// TestOwnerSelectionRefusesNoOwner holds the store's own methods to the guard,
// not only the command in front of them. Elsewhere in this package an empty
// filter means every row.
func TestOwnerSelectionRefusesNoOwner(t *testing.T) {
	st := newStore(t)
	if _, err := st.Append(context.Background(), sample("any")); err != nil {
		t.Fatalf("append: %v", err)
	}
	for _, owners := range [][]string{nil, {}, {""}, {" "}, {"jakewan", ""}} {
		if recs, err := st.ExportOwners(context.Background(), owners); err == nil || len(recs) != 0 {
			t.Errorf("ExportOwners(%q) = %d records, %v; want a refusal", owners, len(recs), err)
		}
		if n, err := st.CountOwners(context.Background(), owners); err == nil || n != 0 {
			t.Errorf("CountOwners(%q) = %d, %v; want a refusal", owners, n, err)
		}
	}
}

// TestOwnerSelectionMatchesTheWholeOwner covers the near misses that a prefix
// or pattern match would let through, and the refs that name no owner.
func TestOwnerSelectionMatchesTheWholeOwner(t *testing.T) {
	st := newStore(t)
	refs := []string{
		"acme/widgets", "acme/nested/path", "acme-labs/x", "acmecorp/x", "acxme/x",
		"other/acme", "a_me/x", "%/x", "acme", "/acme", "", "spaced /x", "spaced/y", "\tspaced\t/z", "spaced\u00a0/nbsp",
	}
	for _, ref := range refs {
		o := sample("any")
		o.ScopeRef = ref
		if _, err := st.Append(context.Background(), o); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	// scope_ref alone decides, so a user-scoped observation carrying one is
	// selected with the rest.
	userScoped := sample("any")
	userScoped.ScopeKind, userScoped.ScopeRef = "user", "acme/user-scoped"
	if _, err := st.Append(context.Background(), userScoped); err != nil {
		t.Fatalf("append: %v", err)
	}

	tests := []struct {
		owners []string
		want   []string
	}{
		{[]string{"acme"}, []string{"acme/widgets", "acme/nested/path", "acme/user-scoped"}},
		{[]string{" Acme "}, []string{"acme/widgets", "acme/nested/path", "acme/user-scoped"}},
		{[]string{"a_me"}, []string{"a_me/x"}},
		{[]string{"%"}, []string{"%/x"}},
		{[]string{"acme-labs", "other"}, []string{"acme-labs/x", "other/acme"}},
		// The recorder trims a scope_ref only at its ends, so space before the
		// slash is stored. It is the same owner, and leaving the row behind would
		// say nothing.
		{[]string{"spaced"}, []string{"spaced /x", "spaced/y", "\tspaced\t/z", "spaced\u00a0/nbsp"}},
		{[]string{"spaced "}, []string{"spaced /x", "spaced/y", "\tspaced\t/z", "spaced\u00a0/nbsp"}},
		{[]string{"nobody"}, nil},
	}
	for _, tt := range tests {
		recs, err := st.ExportOwners(context.Background(), tt.owners)
		if err != nil {
			t.Fatalf("ExportOwners(%q): %v", tt.owners, err)
		}
		var got []string
		for _, r := range recs {
			got = append(got, r.ScopeRef)
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("ExportOwners(%q) = %q, want %q, oldest first", tt.owners, got, tt.want)
		}
		n, err := st.CountOwners(context.Background(), tt.owners)
		if err != nil || n != len(tt.want) {
			t.Errorf("CountOwners(%q) = %d, %v; want %d", tt.owners, n, err, len(tt.want))
		}
	}
}

// importable records n observations in a store of their own and returns them.
func importable(t *testing.T, n int) []Record {
	t.Helper()
	src := newStore(t)
	for range n {
		if _, err := src.Append(context.Background(), sample("imported")); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	recs, err := src.ExportOwners(context.Background(), []string{"jakewan"})
	if err != nil || len(recs) != n {
		t.Fatalf("export = %d records, %v; want %d", len(recs), err, n)
	}
	return recs
}

// TestImportFailingPartWayWritesNothing covers a failure after rows have been
// written, which only the transaction can undo.
func TestImportFailingPartWayWritesNothing(t *testing.T) {
	recs, dst := importable(t, 3), newStore(t)
	if _, err := dst.writeDB.ExecContext(context.Background(),
		`CREATE TRIGGER fail_last BEFORE INSERT ON observation WHEN NEW.id = '`+recs[2].ID+`'
		 BEGIN SELECT RAISE(ABORT, 'refused by the spec'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, err := dst.Import(context.Background(), recs); err == nil {
		t.Fatal("the import succeeded past a failing row")
	}
	page, err := dst.List(context.Background(), Filter{})
	if err != nil || page.Total != 0 {
		t.Errorf("a failed import left %d observations (%v)", page.Total, err)
	}
}

// TestImportBesideAnotherRecordingProcess covers a store that a session is
// recording to, which is the ordinary state of the store being copied into.
func TestImportBesideAnotherRecordingProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a child process")
	}
	const imported, recorded = 200, 60
	recs := importable(t, imported)
	path := filepath.Join(t.TempDir(), "field-docket.db")
	dst := openAt(t, path)

	cmd := exec.CommandContext(context.Background(), os.Args[0])
	cmd.Env = append(childEnv(), envWriterDB+"="+path, envWriterTag+"=recorded",
		envWriterCount+"="+strconv.Itoa(recorded))
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start writer: %v", err)
	}
	go func() { done <- cmd.Wait() }()
	// Until the child has recorded something, an import would run alone.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		page, err := dst.List(context.Background(), Filter{Limit: 1})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if page.Total > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the writer recorded nothing")
		}
	}

	// Several transactions rather than one, so they interleave with the
	// child's writes instead of landing wholly before or after them.
	for batch := range slices.Chunk(recs, 10) {
		result, err := dst.Import(context.Background(), batch)
		if err != nil || result.Imported != len(batch) {
			t.Errorf("import beside a recorder = %+v, %v", result, err)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("writer: %v", err)
	}

	page, err := dst.List(context.Background(), Filter{Limit: imported + recorded + 1})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := map[string]int{}
	for _, c := range page.Classes {
		got[c.Class] = c.Count
	}
	if page.Total != imported+recorded || got["imported"] != imported || got["recorded"] != recorded {
		t.Errorf("store holds %d observations, %v; want %d imported and %d recorded", page.Total, got, imported, recorded)
	}
}

// TestImportRefusesAMalformedRecord covers a caller handing Import a record no
// store could have held: nothing is written, whatever came before it.
func TestImportRefusesAMalformedRecord(t *testing.T) {
	recs, dst := importable(t, 2), newStore(t)
	recs[1].RecordedAt = "yesterday"
	if _, ierr := dst.Import(context.Background(), recs); ierr == nil {
		t.Error("a malformed record was imported")
	}
	page, err := dst.List(context.Background(), Filter{})
	if err != nil || page.Total != 0 {
		t.Errorf("a refused import left %d observations (%v)", page.Total, err)
	}
}
