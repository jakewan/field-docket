package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jakewan/field-docket/internal/store"
)

// The first line of an export says what it is. A field added to the lines
// after it needs a new version, so that an older import refuses the input
// rather than dropping what it does not know.
const (
	transferFormat  = "field-docket-export"
	transferVersion = 1
)

// transferHeader is an export's first line. Count is how many observations
// follow: a shell pipeline goes on when the command feeding it fails, so
// without it an export that died part way would import as though complete.
// Source is the exporting store's storeIdentity, so that import can refuse to
// copy a store onto itself.
type transferHeader struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	Count   *int   `json:"count"`
	Source  string `json:"source"`
}

// transferRow is one observation as an export line. Model is null for a row
// written while the store had no model column.
type transferRow struct {
	ID          string  `json:"id"`
	RecordedAt  string  `json:"recorded_at"`
	Class       string  `json:"class"`
	Observation string  `json:"observation"`
	ScopeKind   string  `json:"scope_kind"`
	ScopeRef    string  `json:"scope_ref"`
	Subject     string  `json:"subject"`
	Agent       string  `json:"agent"`
	Model       *string `json:"model"`
}

// runExport writes the observations of the named owners to stdout, in the form
// runImport reads.
//
// It is meant to be piped straight into import. Nothing is written to a file
// here, since one would hold observation text at whatever mode and in whatever
// directory it landed.
func runExport(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	flags := addPathFlags(fs, "path to the store to read; required")
	var owners []string
	fs.Func("owner", "owner whose observations to export, the part of scope_ref before the slash; required, and may be repeated", func(v string) error {
		// The flag parser hands over the next argument whatever it is, so an
		// unset variable dropped by a shell would make a flag the owner.
		if strings.HasPrefix(strings.TrimSpace(v), "-") {
			return errors.New("looks like a flag, not an owner")
		}
		owner, err := store.NormalizeOwner(v)
		if err != nil {
			return err
		}
		owners = append(owners, owner)
		return nil
	})
	count := fs.Bool("count", false, "print only how many observations match")
	setUsage(fs, "usage: field-docket export --store path --owner owner [--owner owner ...] [--count] [--config path]")
	if err := parseWithoutArguments(fs, args); err != nil {
		return err
	}
	if len(owners) == 0 {
		return errors.New("--owner is required; without one there is nothing to select by, and every observation would be exported")
	}

	target, err := resolveNamedStore(ctx, *flags, "export will not read")
	if err != nil {
		return err
	}
	return withNamedStore(ctx, target, "export will not read", func(st *store.Store) error {
		if *count {
			n, cerr := st.CountOwners(ctx, owners)
			if cerr != nil {
				return cerr
			}
			_, werr := fmt.Fprintln(stdout, n)
			return werr
		}

		records, rerr := st.ExportOwners(ctx, owners)
		if rerr != nil {
			return rerr
		}
		tally, terr := tallyOwners(owners, records)
		if terr != nil {
			return terr
		}
		source, serr := storeIdentity(target.path)
		if serr != nil {
			return serr
		}
		encoded, eerr := encodeTransfer(source, records)
		if eerr != nil {
			return eerr
		}
		if _, werr := stdout.Write(encoded); werr != nil {
			return fmt.Errorf("writing export: %w", werr)
		}
		log.Printf("field-docket export: %d observations from %s (%s)", len(records), shownPath(target.path), tally)
		return nil
	})
}

// runImport adds the observations of an export read from stdin to a store.
//
// It is a command rather than an MCP tool so that no agent recording through
// the server can write an observation with a date, id or client name of its own
// choosing. Here those come from the input and are trusted.
func runImport(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	flags := addPathFlags(fs, "path to the store to add to, which must exist; required")
	setUsage(fs, "usage: field-docket export ... | field-docket import --store path [--config path]")
	if err := parseWithoutArguments(fs, args); err != nil {
		return err
	}
	target, err := resolveNamedStore(ctx, *flags, "import will not write to")
	if err != nil {
		return err
	}

	// Before the store is opened, since opening one can upgrade its schema and
	// refused input should change nothing.
	input, err := io.ReadAll(stdin)
	if err != nil {
		return fmt.Errorf("reading the export: %w", err)
	}
	source, records, err := decodeTransfer(input)
	if err != nil {
		return fmt.Errorf("%w; nothing was imported", err)
	}
	// Every observation would be found already present, which is how a finished
	// copy looks to whoever is about to delete the originals.
	destination, err := storeIdentity(target.path)
	if err != nil {
		return err
	}
	if source == destination {
		return fmt.Errorf("the export came from %s, the same store --store names here; nothing was imported "+
			"(if they are different stores on machines cloned from one image, export from a snapshot of the source instead)", shownPath(target.path))
	}

	return withNamedStore(ctx, target, "import will not write to", func(st *store.Store) error {
		result, ierr := st.Import(ctx, records)
		if ierr != nil {
			return ierr
		}
		if _, werr := fmt.Fprintf(stdout, "imported %d, already present %d, differing %d\n",
			result.Imported, result.Present, len(result.Differing)); werr != nil {
			return werr
		}
		log.Printf("field-docket import: into %s", shownPath(target.path))
		if len(result.Differing) > 0 {
			return fmt.Errorf("the store already holds these ids with different content, and kept its own; "+
				"the rest of the import stands: %s", strings.Join(result.Differing, ", "))
		}
		return nil
	})
}

// setUsage gives fs a usage line above its flag list.
func setUsage(fs *flag.FlagSet, line string) {
	fs.Usage = func() {
		if _, werr := fmt.Fprintln(fs.Output(), line); werr != nil {
			return
		}
		fs.PrintDefaults()
	}
}

// parseWithoutArguments parses args and refuses anything that is not a flag,
// such as a store path given without --store.
func parseWithoutArguments(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return nil
}

// resolveNamedStore resolves the store --store names, and refuses one the
// server would not serve.
//
// The config's store and the default are not used, unlike everywhere else.
// Copying between stores means more than one is in play, and one resolved by
// fallback could be the wrong end of the copy. The config is still read, for
// its permission exemptions.
func resolveNamedStore(ctx context.Context, flags storeFlags, refusing string) (storeTarget, error) {
	if flags.store == "" {
		return storeTarget{}, errors.New("--store is required; this command uses neither the config's store nor the default")
	}
	target, err := resolveStore(ctx, flags)
	if err != nil {
		return storeTarget{}, err
	}
	switch {
	case target.stranded != nil:
		return storeTarget{}, target.strandedError(target.stranded)
	case !target.exists:
		return storeTarget{}, fmt.Errorf("no store exists at %s", shownPath(target.path))
	case target.notAStore != nil:
		return storeTarget{}, target.notAStoreError(target.notAStore, refusing)
	}
	return target, target.refusal()
}

// storeIdentity names the database at path without revealing where it is, so
// an export does not carry a path from the machine it was made on. The host is
// part of it because an export can be piped to another machine, whose files are
// numbered separately. Machines cloned from one image can still agree on all
// of it, which refuses a copy that was safe rather than passing one that was
// not; a snapshot is a new file, and so gets past it.
func storeIdentity(path string) (string, error) {
	file, err := fileIdentity(path)
	if err != nil {
		return "", fmt.Errorf("identifying the store: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("reading the host name: %w", err)
	}
	sum := sha256.Sum256([]byte(host + "\x00" + file))
	return hex.EncodeToString(sum[:]), nil
}

// tallyOwners says how many of records belong to each of owners, refusing one
// with none. It is most likely a misspelling, and exporting the rest would
// leave its observations behind with nothing to show it.
func tallyOwners(owners []string, records []store.Record) (string, error) {
	counts := map[string]int{}
	for _, r := range records {
		counts[store.OwnerOf(r.ScopeRef)]++
	}
	unique := slices.Compact(slices.Sorted(slices.Values(owners)))
	parts := make([]string, 0, len(unique))
	for _, owner := range unique {
		if counts[owner] == 0 {
			return "", fmt.Errorf("no observation belongs to owner %q, so nothing was exported; correct it or leave it out", owner)
		}
		parts = append(parts, fmt.Sprintf("%s %d", owner, counts[owner]))
	}
	return strings.Join(parts, ", "), nil
}

// withNamedStore opens the store at target, which must already be one, and
// closes it after use.
func withNamedStore(ctx context.Context, target storeTarget, refusing string, use func(*store.Store) error) (err error) {
	st, err := store.OpenExisting(ctx, target.path)
	switch {
	case errors.Is(err, store.ErrNotAStore):
		return target.notAStoreError(err, refusing)
	case errors.Is(err, store.ErrStrandedWAL), errors.Is(err, store.ErrWALUnchecked):
		return target.strandedError(err)
	case err != nil:
		return err
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("closing store: %w", cerr))
		}
	}()
	return use(st)
}

// encodeTransfer renders records as an export of the store source identifies. It is built whole before any of
// it is written, so a record that cannot be exported leaves no partial output.
func encodeTransfer(source string, records []store.Record) ([]byte, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	count := len(records)
	if err := enc.Encode(transferHeader{Format: transferFormat, Version: transferVersion, Count: &count, Source: source}); err != nil {
		return nil, fmt.Errorf("encoding header: %w", err)
	}
	for _, r := range records {
		// Import would refuse the record anyway, and encoding/json replaces
		// bytes that are not valid UTF-8 without an error.
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("observation %q cannot be exported: %w", r.ID, err)
		}
		row := transferRow{
			ID: r.ID, RecordedAt: r.RecordedAt, Class: r.Class, Observation: r.Text,
			ScopeKind: r.ScopeKind, ScopeRef: r.ScopeRef, Subject: r.Subject, Agent: r.Agent,
		}
		if !r.PredatesModel {
			row.Model = &r.Model
		}
		if err := enc.Encode(row); err != nil {
			return nil, fmt.Errorf("encoding observation %s: %w", r.ID, err)
		}
	}
	return out.Bytes(), nil
}

// decodeTransfer reads an export, refusing anything but a complete one. Its
// errors name a line and a field but never a value, which may be observation
// text. It returns the storeIdentity the export came from with its records.
func decodeTransfer(input []byte) (source string, records []store.Record, err error) {
	if len(input) == 0 {
		return "", nil, errors.New("the input is empty; the export feeding it may have failed")
	}
	lines := bytes.Split(bytes.TrimSuffix(input, []byte("\n")), []byte("\n"))

	var header transferHeader
	if err := json.Unmarshal(lines[0], &header); err != nil || header.Format != transferFormat {
		return "", nil, errors.New("line 1 is not the header of a field-docket export")
	}
	if header.Version != transferVersion {
		return "", nil, fmt.Errorf("the export is format version %d, and this binary reads version %d", header.Version, transferVersion)
	}
	rows := lines[1:]
	if header.Count == nil {
		return "", nil, errors.New("line 1 does not say how many observations follow")
	}
	if header.Source == "" {
		return "", nil, errors.New("line 1 does not say which store the export came from")
	}
	if *header.Count != len(rows) {
		return "", nil, fmt.Errorf("the export says it holds %d observations, but %d lines follow; it is incomplete",
			*header.Count, len(rows))
	}

	records = make([]store.Record, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for i, line := range rows {
		r, rerr := decodeRow(line)
		if rerr == nil {
			rerr = r.Validate()
		}
		// A repeated row would make up the count for one that is missing.
		if rerr == nil && seen[r.ID] {
			rerr = errors.New("it repeats an id from an earlier line")
		}
		if rerr != nil {
			return "", nil, fmt.Errorf("line %d: %w", i+2, rerr)
		}
		seen[r.ID] = true
		records = append(records, r)
	}
	return header.Source, records, nil
}

// decodeRow reads one observation line, requiring exactly the fields export
// writes. It decodes to a map because a struct cannot tell a missing model
// from a null one, and the store keeps those meanings apart.
func decodeRow(line []byte) (store.Record, error) {
	// Checked here because encoding/json would replace the invalid bytes.
	if !utf8.Valid(line) {
		return store.Record{}, errors.New("not valid UTF-8")
	}
	var fields map[string]*string
	if err := json.Unmarshal(line, &fields); err != nil {
		return store.Record{}, errors.New("not a JSON object of text fields")
	}

	var r store.Record
	for _, f := range []struct {
		name string
		dest *string
	}{
		{"id", &r.ID},
		{"recorded_at", &r.RecordedAt},
		{"class", &r.Class},
		{"observation", &r.Text},
		{"scope_kind", &r.ScopeKind},
		{"scope_ref", &r.ScopeRef},
		{"subject", &r.Subject},
		{"agent", &r.Agent},
		{"model", &r.Model},
	} {
		value, ok := fields[f.name]
		switch {
		case !ok:
			return store.Record{}, fmt.Errorf("%s is missing", f.name)
		case value != nil:
			*f.dest = *value
		case f.name == "model":
			r.PredatesModel = true
		default:
			return store.Record{}, fmt.Errorf("%s is null", f.name)
		}
		delete(fields, f.name)
	}
	if len(fields) != 0 {
		return store.Record{}, errors.New("it has a field this version does not know")
	}
	return r, nil
}
