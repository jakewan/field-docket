package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// HeaderKind is what ReadHeader concluded about the file at a store path, when
// the header did not show it to be something other than a store.
type HeaderKind int

// The conclusions a header read can reach short of refusing the file.
const (
	// HeaderAbsent: nothing is at the path.
	HeaderAbsent HeaderKind = iota
	// HeaderEmpty: an empty file, which Open makes into a new store.
	HeaderEmpty
	// HeaderUnmarked: an SQLite database whose header carries no application
	// ID. That is no evidence either way: it is the header of a store in use,
	// of one written before stores carried the ID, and of most other programs'
	// databases.
	HeaderUnmarked
	// HeaderMarked: an SQLite database whose header carries this store's
	// application ID.
	HeaderMarked
	// HeaderUnknown: the header could not be read, or read differently twice.
	HeaderUnknown
)

// String names a kind for test failures and diagnostics.
func (k HeaderKind) String() string {
	switch k {
	case HeaderAbsent:
		return "absent"
	case HeaderEmpty:
		return "empty"
	case HeaderUnmarked:
		return "unmarked"
	case HeaderMarked:
		return "marked"
	case HeaderUnknown:
		return "unknown"
	}
	return fmt.Sprintf("HeaderKind(%d)", int(k))
}

// The SQLite database header, per https://www.sqlite.org/fileformat2.html §1.3:
// every database begins with this 16-byte string, the header is the first 100
// bytes, and the application ID is the big-endian integer at offset 68. These
// are a published file format, stable across SQLite 3; were they to move, the
// header read would refuse real stores as not being databases, which the
// agreement spec in read_header_test.go would catch.
var sqliteMagic = []byte("SQLite format 3\x00")

const (
	headerSize          = 100
	applicationIDOffset = 68
)

// notADatabase reports a file that is not an SQLite database as ErrNotAStore,
// with cause saying how that was found.
func notADatabase(cause error) error {
	return fmt.Errorf("%w: it is not an SQLite database (%w)", ErrNotAStore, cause)
}

// foreignApplicationID reports a database carrying an application ID other
// than this store's. It says the file carries the ID rather than that another
// program owns it: an outside hand can overwrite a docket in place, and the ID
// is all a header shows.
func foreignApplicationID(id int64) error {
	return fmt.Errorf("%w: it carries another program's application ID (%#x)", ErrNotAStore, id)
}

// ReadHeader reads the first bytes of the file at path, without SQLite, and
// says what they show: that it is not a store, or a HeaderKind when they cannot
// show that. It exists so a store whose permissions are in question can be
// identified before anything opens it through SQLite, which would create its
// -wal and -shm files.
//
// Never call it in a process holding an SQLite connection to the same file.
// Closing any descriptor on a file drops every POSIX lock the process holds on
// it, so the close at the end of this read would silently release that
// connection's locks, and another process could then corrupt the database
// (https://www.sqlite.org/howtocorrupt.html §2.2). The server and snapshot call
// it before opening any store.
//
// Only a header that proves the file is not a store is refused, never one
// that merely lacks this store's mark. While any connection has a WAL-mode
// database open, the current copy of the header's page can live in the -wal
// rather than the file (fileformat2 §4.5), so a store in use reads as
// unmarked here until a checkpoint, and so does a copy taken from it.
//
// A path that is not a regular file is refused without being opened: opening a
// named pipe for reading blocks until something writes to it, which would hang
// startup with nothing said.
func ReadHeader(path string) (HeaderKind, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return HeaderAbsent, nil
	}
	if err != nil {
		return HeaderUnknown, fmt.Errorf("inspecting %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return HeaderUnknown, fmt.Errorf("%w: it is %s, not a regular file", ErrNotAStore, describeType(info.Mode()))
	}

	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return HeaderAbsent, nil
	}
	if err != nil {
		return HeaderUnknown, fmt.Errorf("reading the header of %s: %w", path, err)
	}
	kind, rerr := readHeader(f)
	if cerr := f.Close(); cerr != nil && rerr == nil {
		return HeaderUnknown, fmt.Errorf("reading the header of %s: %w", path, cerr)
	}
	if rerr != nil && !errors.Is(rerr, ErrNotAStore) {
		return HeaderUnknown, fmt.Errorf("reading the header of %s: %w", path, rerr)
	}
	return kind, rerr
}

// readHeader classifies the header read from f.
func readHeader(f *os.File) (HeaderKind, error) {
	header := make([]byte, headerSize)
	n, err := io.ReadFull(f, header)
	switch {
	case n == 0 && (err == nil || errors.Is(err, io.EOF)):
		return HeaderEmpty, nil
	case errors.Is(err, io.ErrUnexpectedEOF):
		return HeaderUnknown, notADatabase(fmt.Errorf("it is %d bytes long, shorter than an SQLite header", n))
	case err != nil:
		return HeaderUnknown, err
	}
	if !bytes.Equal(header[:len(sqliteMagic)], sqliteMagic) {
		return HeaderUnknown, notADatabase(errors.New("it does not begin with SQLite's header string"))
	}

	id := applicationIDAt(header)
	switch id {
	case applicationID:
		return HeaderMarked, nil
	case 0:
		return HeaderUnmarked, nil
	}

	// The ID is written only when a checkpoint copies the header's page into
	// the file, and this read takes none of SQLite's locks, so it could see the
	// four bytes part-written. A foreign ID is acted on only when a second read
	// agrees; otherwise SQLite, which reads under its locks, decides.
	again := make([]byte, 4)
	if _, aerr := f.ReadAt(again, applicationIDOffset); aerr != nil {
		return HeaderUnknown, aerr
	}
	if !bytes.Equal(again, header[applicationIDOffset:applicationIDOffset+4]) {
		return HeaderUnknown, errors.New("its application ID changed while it was read")
	}
	return HeaderUnknown, foreignApplicationID(int64(id))
}

// describeType names the kind of a path that is not a regular file, for an
// operator reading why it was refused.
func describeType(mode os.FileMode) string {
	switch {
	case mode.IsDir():
		return "a directory"
	case mode&os.ModeNamedPipe != 0:
		return "a named pipe"
	case mode&os.ModeSocket != 0:
		return "a socket"
	case mode&os.ModeDevice != 0:
		return "a device"
	}
	return fmt.Sprintf("a file of type %s", mode.Type())
}

// applicationIDAt decodes the application ID from a database header as SQLite's
// pragma reports it: a signed 32-bit integer.
func applicationIDAt(header []byte) int32 {
	return int32(binary.BigEndian.Uint32(header[applicationIDOffset:]))
}
