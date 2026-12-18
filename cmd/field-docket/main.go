// Command field-docket serves the observation docket over MCP on stdio.
//
// It also carries one non-MCP subcommand, `snapshot`, because a backup tool
// copies files and cannot run SQL — see runSnapshot.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jakewan/field-docket/internal/config"
	"github.com/jakewan/field-docket/internal/server"
	"github.com/jakewan/field-docket/internal/store"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// codeServerClosing is the JSON-RPC error the SDK reports when the peer goes
// away during shutdown. It is not documented as an exported constant, so it is
// named here rather than compared as a bare number at the call site.
const codeServerClosing = -32004

func main() {
	ctx := context.Background()

	// The snapshot subcommand is dispatched before flag parsing so its own
	// argument is not mistaken for a server flag.
	if len(os.Args) > 1 && os.Args[1] == "snapshot" {
		if err := runSnapshot(ctx, os.Args[2:]); err != nil {
			log.Fatalf("field-docket snapshot: %v", err)
		}
		return
	}

	flags, err := parseServeFlags(os.Args[1:])
	if err != nil {
		log.Fatalf("field-docket: %v", err)
	}

	target, err := resolveStore(ctx, flags)
	if err != nil {
		log.Fatalf("field-docket: %v", err)
	}
	log.Printf("field-docket: %s", target.report())

	// A store that should not be served is not opened at all, and the server is
	// started anyway so it can say why. Exiting here instead would put the whole
	// explanation on stderr, which a client captures to a log file — leaving the
	// calling agent to see nothing but two missing tools.
	refusal := target.refusal()
	var st *store.Store
	if refusal != nil {
		log.Printf("field-docket: %v", refusal)
	} else {
		st, refusal, err = openServed(ctx, target)
		if err != nil {
			log.Fatalf("field-docket: %v", err)
		}
		if refusal != nil {
			log.Printf("field-docket: %v", refusal)
		} else {
			defer func() {
				if cerr := st.Close(); cerr != nil {
					log.Printf("field-docket: closing store: %v", cerr)
				}
			}()
		}
	}

	if rerr := run(ctx, server.New(st, refusal), &mcp.StdioTransport{}); rerr != nil {
		log.Fatalf("mcp server: %v", rerr)
	}
}

// openServed opens the store the server will serve. A path holding a file
// that is not a field-docket store comes back as a refusal, not an error: like
// the permission refusal it is a precondition decided from the file's header
// and schema, never from an observation, and served through both tools it
// reaches the calling agent rather than only the client's log. The header
// check in resolveStore refuses what a header alone can show; this refuses what
// only the schema shows. A -wal stranded after resolveStore looked, or files
// that could no longer be inspected, are refused the same way.
func openServed(ctx context.Context, t storeTarget) (*store.Store, error, error) {
	st, err := store.Open(ctx, t.path)
	switch {
	case errors.Is(err, store.ErrNotAStore):
		return nil, t.notAStoreError(err, serveRefusal), nil
	case errors.Is(err, store.ErrStrandedWAL), errors.Is(err, store.ErrWALUnchecked):
		return nil, t.strandedError(err), nil
	}
	return st, nil, err
}

// How a not-a-store refusal says what is being declined, on each entry point.
const (
	serveRefusal    = "this server will not serve"
	snapshotRefusal = "snapshot will not copy"
)

// notAStoreError explains a store path holding a file that is not a store.
//
// It names the path and what named it, since the likeliest cause is a path
// that names the wrong file, and says how to check that path in the terms of
// whatever named it. When the file's modes are also loose it says so: this
// server creates a store 0600 and never loosens a mode, so a looser one traces
// to something outside it, and the file may be a docket that something replaced
// or altered at its own path; reading the refusal as only a wrong path would
// leave that docket unexamined.
func (t storeTarget) notAStoreError(cause error, refusing string) error {
	return fmt.Errorf("the store path %s (%s) holds a file %s (%w); no schema or application ID was written to it; %s.%s",
		shownPath(t.path), t.origin(), refusing, cause, t.pathAdvice(), t.permissionNote())
}

// strandedError explains a store path whose -wal opening would delete, or
// whose files could not be inspected to rule that out. The wording is the
// same on both entry points, since neither opens the store.
func (t storeTarget) strandedError(cause error) error {
	return fmt.Errorf("the store path %s (%s) is not opened: %w.%s",
		shownPath(t.path), t.origin(), cause, t.permissionNote())
}

// permissionNote carries the permission findings into a refusal that stands
// in place of the permission refusal, so what the modes show is not lost
// behind it.
func (t storeTarget) permissionNote() string {
	note := ""
	if t.permErr != nil {
		note = fmt.Sprintf(" Its permissions could not all be checked (%s).", store.ShowText(t.permErr.Error()))
	}
	if len(t.issues) > 0 {
		note += " Its files are also reachable by more than their owner: " + store.DescribeIssues(t.issues) +
			"; field-docket creates a store 0600 and never loosens a mode, so a looser one traces to something " +
			"outside it, and if this path is where your docket was, something outside field-docket replaced or " +
			"altered this file." + store.PathBridge(displayPath(t.path), t.resolved)
	}
	return note
}

// pathAdvice says how to check that the store path names the store the operator
// meant, in the terms of whatever named it.
func (t storeTarget) pathAdvice() string {
	switch t.source {
	case sourceFlag:
		return "check that --store names the store you meant"
	case sourceConfig:
		return "check that the store in the config at " + shownPath(t.configPath) + " names the store you meant"
	}
	return "name the store you meant with --store or with store: in the config, since nothing named one and this is the default location"
}

// storeSource records what named the store path, so a report can tell a store
// the operator chose from one the server fell back to.
type storeSource string

const (
	sourceFlag    storeSource = "flag"
	sourceConfig  storeSource = "config"
	sourceDefault storeSource = "default"
)

// storeTarget is where the store lives, how that was decided, and why it
// should not be served if it should not be.
type storeTarget struct {
	path   string
	source storeSource

	// configPath is the config file consulted and configFound whether one was
	// there, kept so a report or refusal can say where the server looked.
	configPath  string
	configFound bool

	// exists records whether anything was at path when it was resolved.
	// Opening creates a store that is absent, so this is the last point at
	// which a mistyped path can be told apart from the intended store.
	exists bool

	// unnamed is set when --require-store was given and nothing named the
	// store, so resolution reached the default. It is decided before the
	// permission check and stands in place of its result, because that check's
	// advice — exempt the store — is the wrong repair for a store the operator
	// has ruled out.
	unnamed error

	// unusable is set when the store's files are reachable beyond their owner
	// and the operator has not said that is acceptable for this store. It is a
	// reason to refuse rather than a reason to stop: the two entry points do
	// different things with it.
	unusable error

	// notAStore is set when the header of the file at path shows it is not a
	// store, and holds that reason. It is decided before the permission check
	// and stands in place of its result: that check's account of a tampered
	// docket, and its advice to repair or exempt the file, presume a docket.
	notAStore error

	// stranded is set when opening the store would let SQLite delete a -wal
	// that may hold observations (store.ErrStrandedWAL), or when that could
	// not be checked (store.ErrWALUnchecked).
	stranded error

	// header is what the header of the file at path showed, short of refusing
	// it, and headerErr why it could not be read when it could not. The
	// permission refusal is worded by them.
	header    store.HeaderKind
	headerErr error

	// issues are the store files reachable beyond their owner, whether or not
	// the operator has exempted them, so a not-a-store refusal can report them.
	// permErr is why that inspection stopped short, where it did and the
	// header had already refused the file.
	issues  []store.PermissionIssue
	permErr error

	// resolved is the database the store path led to when its files were
	// inspected, which the issues name files beside, or empty where none was.
	// A refusal naming the issues says where that is.
	resolved string
}

// refusal is why the store must not be opened, or nil when it may be.
func (t storeTarget) refusal() error {
	if t.unnamed != nil {
		return t.unnamed
	}
	if t.stranded != nil {
		return t.strandedError(t.stranded)
	}
	if t.notAStore != nil {
		return t.notAStoreError(t.notAStore, serveRefusal)
	}
	return t.unusable
}

// origin says what named the store path, in the words a report or refusal
// puts in front of an operator.
func (t storeTarget) origin() string {
	switch {
	case t.source == sourceFlag:
		return "named by --store"
	case t.source == sourceConfig:
		return "named by the config at " + shownPath(t.configPath)
	case t.configFound:
		return "the default location; the config at " + shownPath(t.configPath) + " names no store"
	default:
		return "the default location; there is no config file at " + shownPath(t.configPath)
	}
}

// displayPath makes a path absolute for an operator to read. A relative path
// resolves against whatever directory the client started the server in, so the
// spelling the operator wrote does not say which file was meant. An empty path
// is a default store that could not be located, which only a refusal reports.
//
// The working directory is prefixed rather than the path cleaned, as
// filepath.Abs would: cleaning removes "a/.." lexically, but the kernel resolves
// ".." from wherever a symbolic link "a" points, so a cleaned path can name a
// different file from the one checked and opened.
func displayPath(p string) string {
	if p == "" {
		return "(the default location could not be resolved)"
	}
	if filepath.IsAbs(p) {
		return p
	}
	if wd, err := os.Getwd(); err == nil {
		return wd + string(filepath.Separator) + p
	}
	return p
}

// shownPath is displayPath as a refusal prints it, escaped where the name is
// not valid UTF-8 (store.ShowPath). Only for text: a path compared or passed on
// takes displayPath, since an escaped one names nothing.
func shownPath(p string) string {
	return store.ShowPath(displayPath(p))
}

// report is the startup line naming the store and where its path came from.
//
// It exists because a fallback to the default store is otherwise silent. It is
// visibility rather than a guard: stderr reaches the client's server log, not
// the agent, and a mistyped path is reported as about to be created only on
// its first use — after that a store exists there like any other.
func (t storeTarget) report() string {
	line := fmt.Sprintf("store %s (%s)", displayPath(t.path), t.origin())
	switch {
	case t.refusal() != nil:
		return line + ", not opened"
	case !t.exists:
		return line + ", which does not exist yet and will be created"
	}
	return line
}

// resolveStore resolves the store location and decides whether it can be served.
//
// --store supplies the path when given, then the config when it names one;
// otherwise the XDG default applies. Resolving that default lives here rather
// than in the config package so config stays ignorant of the store.
//
// The permission check runs before anything opens the store, which is what lets
// the serve path decline without touching it — opening in WAL mode creates the
// -wal and -shm sidecars, and a store whose provenance is in question should not
// be altered by the program that noticed.
func resolveStore(ctx context.Context, flags storeFlags) (storeTarget, error) {
	cfg, err := config.Load(ctx, flags.config)
	if err != nil {
		return storeTarget{}, err
	}

	target := storeTarget{configPath: cfg.Path, configFound: cfg.Found}
	switch {
	case flags.store != "":
		target.path, target.source = flags.store, sourceFlag
	case cfg.Store != "":
		target.path, target.source = cfg.Store, sourceConfig
	default:
		target.source = sourceDefault
		path, derr := store.DefaultPath()
		// A named config that has lost its store line loads cleanly, so this is
		// the one point at which the fallback can be refused. It comes before
		// anything inspects the default store: the operator has ruled that store
		// out, so failing to locate or read it must not turn this refusal into a
		// startup exit about a store they never asked for.
		if flags.requireStore {
			target.path = path // empty when the default could not be located
			target.unnamed = unnamedStoreError(target)
			return target, nil
		}
		if derr != nil {
			return storeTarget{}, derr
		}
		target.path = path
	}

	if _, serr := os.Stat(target.path); serr == nil {
		target.exists = true
	} else if !errors.Is(serr, os.ErrNotExist) {
		return storeTarget{}, fmt.Errorf("checking store %s: %w", target.path, serr)
	}

	// What the file is comes before whether its modes are sound, because the
	// permission refusal presumes a docket. Only the header is read, without
	// SQLite, so this alters nothing; and no SQLite connection is open in this
	// process yet, which store.ReadHeader requires. A header that cannot be read
	// leaves the permission check to decide, so its refusal still reaches the
	// agent rather than ending startup with a reason only stderr carries.
	target.header = store.HeaderAbsent
	if target.exists {
		kind, herr := store.ReadHeader(target.path)
		switch {
		case errors.Is(herr, store.ErrNotAStore):
			target.notAStore = herr
		case herr != nil:
			target.header, target.headerErr = store.HeaderUnknown, herr
		default:
			target.header = kind
		}
	}

	// Opening a database with no pages deletes a -wal beside it, so a -wal
	// that may hold observations is refused before anything opens the path,
	// and ahead of the header refusal: a one-byte file is both too short to
	// be a store and, to SQLite, a database with no pages, and the operator's
	// next step, opening it to see what it is, would delete the -wal. Files
	// that merely could not be inspected add nothing to a header refusal,
	// since that file is not opened either way.
	target.stranded = store.StrandedWAL(target.path)
	if target.notAStore != nil && errors.Is(target.stranded, store.ErrWALUnchecked) {
		target.stranded = nil
	}
	refused := target.notAStore != nil || target.stranded != nil

	// A file refused already is not served whatever its modes are, so an
	// inspection that stops short changes nothing about it and is reported
	// with it. For any other file it leaves the modes unknown, which is no
	// basis to serve it.
	// Where the -wal guard could not inspect the files either, the refusal
	// already says so, and the permission check failing on the same path is
	// not reported as a second fault: both resolve the path the same way, so
	// it is commonly one cause, and the store stays refused whatever the
	// other was.
	database, issues, err := store.InspectPermissions(target.path)
	if err != nil {
		if !refused {
			return storeTarget{}, err
		}
		if !errors.Is(target.stranded, store.ErrWALUnchecked) {
			target.permErr = err
		}
	}
	target.issues, target.resolved = issues, database
	// The exemption says a store's loose modes are acceptable, which is no
	// reason to serve a file refused for something else, so it is not
	// consulted for one.
	if len(issues) == 0 || refused {
		return target, nil
	}

	exempt, err := allowlisted(target.path, cfg.AllowUnsafePermissions)
	if err != nil {
		return storeTarget{}, err
	}
	if !exempt {
		target.unusable = store.UnsafeStoreError(store.UnsafeStore{
			Path:       displayPath(target.path),
			Resolved:   target.resolved,
			Header:     target.header,
			HeaderErr:  target.headerErr,
			PathAdvice: target.pathAdvice(),
			Issues:     issues,
		})
	}
	return target, nil
}

// unnamedStoreError explains a --require-store refusal. It names where the
// server looked for a store, since the likeliest cause is a config the
// operator believes is in place: one missing its store line, or one the
// client reads from a different location than the operator's shell does.
func unnamedStoreError(t storeTarget) error {
	looked := "the config at " + shownPath(t.configPath) + " sets no store"
	if !t.configFound {
		looked = "there is no config file at " + shownPath(t.configPath)
	}
	fallback := "the default store"
	if t.path != "" {
		fallback += " " + shownPath(t.path)
	}
	return fmt.Errorf("--require-store is set, but nothing names the store: --store was not passed and %s, "+
		"so it would fall back to %s; name the store with store: in the config or with --store",
		looked, fallback)
}

// allowlisted reports whether any entry names the same file as path.
//
// Compared as paths rather than as strings. The two spellings reach this from
// different directions — the store path from the config's store key or the XDG
// default, the entry typed by an operator reading a refusal — so requiring them
// to match character for character would make an exemption fail on a relative
// spelling against an absolute one, silently. That is the worst way for the one
// mechanism that exists for when this guard is wrong to break.
//
// Compared through exemptionKey, which makes each spelling absolute without
// following the link the store path names: a store reached by a link still
// needs its own entry. Following that link would mean failing on a path that
// does not resolve, which is a new way for the escape hatch to stop working in
// exchange for a case nothing has asked for.
func allowlisted(path string, entries []string) (bool, error) {
	if len(entries) == 0 {
		return false, nil
	}
	want, err := exemptionKey(path)
	if err != nil {
		return false, fmt.Errorf("resolving store path %s: %w", path, err)
	}
	for _, entry := range entries {
		got, aerr := exemptionKey(entry)
		if aerr != nil {
			return false, fmt.Errorf("resolving allow_unsafe_permissions entry %s: %w", entry, aerr)
		}
		if got == want {
			return true, nil
		}
	}
	return false, nil
}

// exemptionKey is the spelling allowlisted compares: absolute, and cleaned
// wherever cleaning names the same file the kernel reaches. Cleaning removes
// "alias/.." lexically, but the kernel takes the ".." from wherever a link
// "alias" leads, so there the cleaned spelling can name another docket, whose
// entry would then exempt this one. A path holding a ".." is cleaned only
// where its directory resolves to the same place spelled either way; where it
// does not, or cannot be resolved, it is compared as written, made absolute
// as displayPath prints it, so the entry a refusal names still matches.
func exemptionKey(p string) (string, error) {
	if !slices.Contains(strings.Split(filepath.ToSlash(p), "/"), "..") {
		return filepath.Abs(p)
	}
	raw := p
	if !filepath.IsAbs(raw) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		raw = wd + string(filepath.Separator) + p
	}
	// Split at the last separator rather than with filepath.Dir, which would
	// clean the ".." away before it could be compared.
	dir := raw[:strings.LastIndexFunc(raw, func(r rune) bool { return r < 0x80 && os.IsPathSeparator(uint8(r)) })+1]
	asWritten, werr := filepath.EvalSymlinks(dir)
	cleaned, cerr := filepath.EvalSymlinks(filepath.Clean(dir))
	if werr == nil && cerr == nil && asWritten == cleaned {
		return filepath.Clean(raw), nil
	}
	return raw, nil
}

// runSnapshot writes a consistent copy of the store to the given destination.
//
// This exists because the store is backed up by a file-copying tool, and copying
// a live WAL database can capture a mid-transaction state that will not open. A
// snapshot is a single settled file with no sidecars, so the backup is
// restorable.
func runSnapshot(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	flags := addStoreFlags(fs)
	fs.Usage = func() {
		// If the usage stream is unwritable there is nothing useful to do about
		// it and nothing gained by printing the flag defaults into it either, so
		// the error short-circuits rather than being discarded.
		if _, werr := fmt.Fprintln(fs.Output(), "usage: field-docket snapshot [--config path] [--store path] [--require-store] <destination>"); werr != nil {
			return
		}
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return errors.New("expected exactly one destination path")
	}

	target, err := resolveStore(ctx, *flags)
	if err != nil {
		return err
	}
	// There are no tools here to carry a refusal, so it is the command's error.
	if target.unnamed != nil {
		return target.unnamed
	}
	// Before the absent-store check: a -wal beside a missing database is what
	// the operator most needs to hear about, and the open below would not get
	// that far.
	if target.stranded != nil {
		return target.strandedError(target.stranded)
	}
	// Opening an absent store creates an empty one, and the snapshot would then
	// replace whatever is at the destination — commonly the last good backup —
	// with a copy of it.
	if !target.exists {
		return fmt.Errorf("no store exists at %s (%s); nothing was written, "+
			"since snapshotting it would create an empty store and replace the destination with a copy of it",
			displayPath(target.path), target.origin())
	}
	if target.notAStore != nil {
		return target.notAStoreError(target.notAStore, snapshotRefusal)
	}

	// OpenExisting rather than Open, because the check above is only a check:
	// a file that exists can still hold no store (an empty file left by an
	// interrupted first open), or vanish before the open, and Open would make
	// either into an empty store whose copy then replaces the destination.
	st, err := store.OpenExisting(ctx, target.path)
	switch {
	case errors.Is(err, store.ErrNotAStore):
		return target.notAStoreError(err, snapshotRefusal)
	case errors.Is(err, store.ErrStrandedWAL), errors.Is(err, store.ErrWALUnchecked):
		return target.strandedError(err)
	}

	// Unlike the serve path, a snapshot of a suspect store still runs. Capturing
	// it is how an operator gets a copy to examine before deciding whether to
	// trust the record, and the copy is written at 0600 regardless of the
	// source's mode — so this is the repair path, not a way to spread the
	// problem. Warning here reaches someone: this subcommand is run from a
	// terminal, where stderr is read.
	//
	// Its own wording rather than the served message, which offers taking a
	// snapshot as the way forward — advice that reads as a loop to someone who
	// is already taking one. It follows the open, so a file the open shows is
	// not a store gets no warning. A failure for any other reason, such as a
	// newer schema, still reports the permission finding, since such a file may
	// well be a docket, but not the record and the copy that only an open that
	// succeeded shows; the open's own error, returned after it, says why.
	if target.unusable != nil {
		// Through a link the loose files are beside the file it leads to, so
		// the warning names that file too, as the served refusal does.
		subject := target.path
		if store.LeadsElsewhere(displayPath(target.path), target.resolved) {
			subject = fmt.Sprintf("%s, which leads to %s,", target.path, target.resolved)
		}
		if err != nil {
			log.Printf("field-docket snapshot: %s is reachable by more than its owner, and it could not be opened; "+
				"no copy was taken", subject)
		} else {
			log.Printf("field-docket snapshot: %s is reachable by more than its owner, "+
				"so the record it holds may have been modified; this copy is consistent but not untouched: taking it opens the docket",
				subject)
		}
	}
	if err != nil {
		return err
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			log.Printf("field-docket: closing store: %v", cerr)
		}
	}()

	return st.Snapshot(ctx, fs.Arg(0))
}

// storeFlags are the command-line flags that decide which store is opened.
type storeFlags struct {
	config       string
	store        string
	requireStore bool
}

// addStoreFlags registers the store-selecting flags on fs. The server and
// snapshot both use it, so the two cannot come to resolve the store
// differently.
//
// A --store with no path is an error rather than an absent flag. A client
// registration rendering an unset variable produces one of two shapes: an
// empty argument, or — through a shell, where the empty word drops out — the
// next flag taken as the path, since the flag parser hands a string flag the
// following argument whatever it starts with. Accepting either would send the
// server to some other store without a word, the silent misroute the flag
// exists to rule out. A real path beginning with a dash can be written with a
// directory part, as ./-name.
func addStoreFlags(fs *flag.FlagSet) *storeFlags {
	f := &storeFlags{}
	fs.StringVar(&f.config, "config", "", "path to the config file")
	fs.Func("store", "path to the store, taking precedence over the config's store and the default", func(v string) error {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return errors.New("blank; pass a store path or omit --store")
		}
		if strings.HasPrefix(trimmed, "-") {
			return errors.New("looks like a flag, not a path; --store needs a path " +
				"(write one beginning with a dash as ./-name)")
		}
		expanded, err := config.ExpandTilde(trimmed, "--store path")
		if err != nil {
			return err
		}
		f.store = expanded
		return nil
	})
	fs.BoolVar(&f.requireStore, "require-store", false,
		"refuse the default store unless --store or the config names a store")
	return f
}

// parseServeFlags extracts the server's flags from args, rejecting anything
// left over.
//
// A leftover argument is how a mistyped subcommand arrives: it does not match
// the snapshot dispatch in main, so it falls through to here, and accepting it
// would start a server instead — doing nothing the operator asked for, and
// saying nothing about it.
//
// It uses its own FlagSet rather than the package-level flag functions so this
// stays a pure function over its arguments and can be exercised directly,
// without a test mutating global flag state or os.Args.
func parseServeFlags(args []string) (storeFlags, error) {
	fs := flag.NewFlagSet("field-docket", flag.ContinueOnError)
	flags := addStoreFlags(fs)
	if err := fs.Parse(args); err != nil {
		return storeFlags{}, err
	}
	if fs.NArg() != 0 {
		return storeFlags{}, fmt.Errorf("unexpected argument %q (the only subcommand is snapshot)", fs.Arg(0))
	}
	return *flags, nil
}

// run serves until the peer disconnects, treating a clean shutdown as success.
func run(ctx context.Context, srv *mcp.Server, transport mcp.Transport) error {
	if err := srv.Run(ctx, transport); err != nil && !isCleanShutdown(err) {
		return err
	}
	return nil
}

// isCleanShutdown reports whether err is the ordinary end of a session rather
// than a failure.
//
// An MCP client closes stdin when it is done, which surfaces as EOF or as the
// SDK's server-closing JSON-RPC error. Treating either as a failure would make
// every normal exit log an error.
func isCleanShutdown(err error) bool {
	if err == nil || errors.Is(err, io.EOF) {
		return true
	}
	wire, ok := errors.AsType[*jsonrpc.Error](err)
	return ok && wire.Code == codeServerClosing
}
