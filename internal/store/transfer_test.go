package store

import (
	"context"
	"slices"
	"testing"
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
		"other/acme", "a_me/x", "%/x", "acme", "/acme", "",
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

// TestImportWritesAllOrNothing covers a caller handing Import a record it
// would not itself have read: nothing before the bad one is kept.
func TestImportWritesAllOrNothing(t *testing.T) {
	src, dst := newStore(t), newStore(t)
	for range 2 {
		if _, err := src.Append(context.Background(), sample("any")); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	recs, err := src.ExportOwners(context.Background(), []string{"jakewan"})
	if err != nil || len(recs) != 2 {
		t.Fatalf("export = %d records, %v", len(recs), err)
	}
	recs[1].RecordedAt = "yesterday"
	if _, ierr := dst.Import(context.Background(), recs); ierr == nil {
		t.Error("a malformed record was imported")
	}
	page, err := dst.List(context.Background(), Filter{})
	if err != nil || page.Total != 0 {
		t.Errorf("a refused import left %d observations (%v)", page.Total, err)
	}
}
