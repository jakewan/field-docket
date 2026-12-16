package store

import (
	"errors"
	"strings"
	"testing"
)

// TestUnsafeStoreErrorSaysOnlyWhatTheHeaderShows covers the permission refusal
// for each thing a header read can conclude about the file at the store path.
//
// The refusal's account of a docket — that its record may have been modified,
// and how to repair and copy it — is right only for a docket. A file whose
// header carries no field-docket mark may be another program's database at a
// mistyped path, and for that, advice to chmod or exempt it points the operator
// at a file that is not theirs to change; but a docket in use keeps its mark
// only in its -wal until a checkpoint, so the absent mark is no proof either
// way, and the message has to carry both readings.
func TestUnsafeStoreErrorSaysOnlyWhatTheHeaderShows(t *testing.T) {
	path := "/state/field-docket/field-docket.db"
	advice := "check that --store names the store you meant"
	loose := []PermissionIssue{{Path: path, Mode: 0o644}}
	// Opening a database with no pages deletes a -wal beside it, so where no
	// docket header is there to protect, the advice to copy first is what keeps
	// a stray -wal's observations from going with it.
	copyFirst := "copy the files at and beside this path"

	tests := []struct {
		name    string
		store   UnsafeStore
		want    []string
		wantNot []string
	}{
		{
			name:    "a marked docket",
			store:   UnsafeStore{Path: path, Header: HeaderMarked, PathAdvice: advice, Issues: loose},
			want:    []string{"this docket is not being served", "may have been modified"},
			wantNot: []string{"application ID", advice},
		},
		{
			name:  "an unmarked file",
			store: UnsafeStore{Path: path, Header: HeaderUnmarked, PathAdvice: advice, Issues: loose},
			want: []string{
				"does not carry field-docket's application ID",
				"a newly made one carries it only in its -wal",
				"written before field-docket marked its dockets",
				"may not be a docket at all",
				advice,
				"leave this file's permissions alone",
				"If it is a docket",
				"may have been modified",
				"If it is a docket, repair its permissions",
				"allow_unsafe_permissions",
			},
			wantNot: []string{"this docket is not being served"},
		},
		{
			name: "a file whose header could not be read",
			store: UnsafeStore{
				Path: path, Header: HeaderUnknown, HeaderErr: errors.New("permission denied"),
				PathAdvice: advice, Issues: loose,
			},
			want: []string{
				"could not be read (permission denied)", "may not be a docket at all", advice,
				"If it is a docket", "If it is a docket, repair its permissions",
			},
			wantNot: []string{"this docket is not being served", "does not carry"},
		},
		{
			name:  "an empty file",
			store: UnsafeStore{Path: path, Header: HeaderEmpty, PathAdvice: advice, Issues: loose},
			want: []string{
				"empty", copyFirst, "deletes a -wal left beside it",
				"chmod 0600 " + path, "allow_unsafe_permissions",
			},
			wantNot: []string{"this docket is not being served", "modified", "snapshot", "no store has been made"},
		},
		{
			name: "loose files beside a path with no database",
			store: UnsafeStore{
				Path: path, Header: HeaderAbsent, PathAdvice: advice,
				Issues: []PermissionIssue{{Path: path + "-wal", Mode: 0o644}},
			},
			want: []string{
				"no database at the path", path + "-wal", copyFirst, "deletes a -wal left beside it",
				"chmod 0600 " + path + "-wal",
			},
			wantNot: []string{"this docket is not being served", "modified", "snapshot", "does not carry", "left them there"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := UnsafeStoreError(tt.store).Error()
			for _, w := range tt.want {
				if !strings.Contains(msg, w) {
					t.Errorf("message does not say %q:\n%s", w, msg)
				}
			}
			for _, w := range tt.wantNot {
				if strings.Contains(msg, w) {
					t.Errorf("message says %q, which this file does not warrant:\n%s", w, msg)
				}
			}
		})
	}
}
