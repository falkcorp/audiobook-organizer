// file: internal/server/library_scan_subjects_test.go
// guid: ce9a510b-d0e7-47b5-acb0-28cd657c1e06

package server

import (
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/mediacore/tasks"
)

// A running scan must not hold other jobs in the queue: its dispatch write set
// is only the scan's own claim, which no apply, merge or maintenance kind names
// (only books.operations.revert, which writes every resource).
func TestLibraryScanSubjects_DoNotOverlapBookWriters(t *testing.T) {
	subjects, err := libraryScanSubjects(nil)
	if err != nil {
		t.Fatalf("libraryScanSubjects: %v", err)
	}
	if len(subjects) != 1 || subjects[0] != tasks.Res("books", string(ops.ResLibraryScan)) {
		t.Fatalf("subjects = %v, want only books/library_scan", subjects)
	}

	// The executor refuses a subject outside Effects.Writes, and the run-time
	// fence checks writes against Effects.Writes, so the full table list stays.
	declared := libraryScanEffects().WriteSet()
	if !tasks.Covers(declared, subjects[0]) {
		t.Fatalf("Effects.Writes %v does not cover the scan subject", declared)
	}
	for _, r := range []ops.Resource{ops.ResBooks, ops.ResBookFiles, ops.ResAuthors, ops.ResSeries, ops.ResFiles, ops.ResActivity, ops.ResEmbeddings} {
		if !tasks.Covers(declared, tasks.Res("books", string(r))) {
			t.Errorf("Effects.Writes lost %s: the write fence would refuse the scan's own writes", r)
		}
	}

	// A typical book writer (metadata apply, dedup merge, organize) declares
	// whole tables; none of them may overlap the scan's dispatch set.
	others := t7Res(ops.ResBooks, ops.ResBookFiles, ops.ResAuthors, ops.ResSeries, ops.ResFiles,
		ops.ResEmbeddings, ops.ResMetadataCache, ops.ResExternalIDs, ops.ResUserState, ops.ResOperations, ops.ResIndexes)
	for _, s := range subjects {
		for _, o := range others {
			if tasks.Overlaps(s, o) {
				t.Errorf("scan subject %s overlaps %s: a scan would block that job again", tasks.FormatRef(s), tasks.FormatRef(o))
			}
		}
	}

	// Two scans still serialize with each other.
	if !tasks.Overlaps(subjects[0], subjects[0]) {
		t.Error("two scans no longer conflict")
	}
}

// Every scan kind carries the narrowed dispatch set. library.import is not a
// scan of the library and keeps its full write set.
func TestLibraryScanKinds_UseScanSubjects(t *testing.T) {
	s := &Server{}
	for _, def := range []tasks.Definition{
		s.libraryScanNative(t7Deps{}, nil),
		s.libraryScanFullNative(t7Deps{}, nil),
		s.folderAutoScanNative(t7Deps{}, nil),
	} {
		c := tasks.CommonOf(def)
		if c.Subjects == nil {
			t.Errorf("%s: no Subjects, so its dispatch write set is every table it writes", def.Kind())
			continue
		}
		got, err := c.Subjects(nil)
		want := 2
		if def.Kind() == "books.library.folder-auto-scan" {
			want = 1
		}
		if err != nil || len(got) != want || got[0] != tasks.Res("books", string(ops.ResLibraryScan)) || (want == 2 && got[1] != tasks.Res("books", string(ops.ResScanPending))) {
			t.Errorf("%s: Subjects = %v, %v; want scan and discovery claims", def.Kind(), got, err)
		}
		if !tasks.Covers(c.Effects.WriteSet(), tasks.Res("books", string(ops.ResLibraryScan))) {
			t.Errorf("%s: Effects.Writes does not declare library_scan; the executor would refuse the run", def.Kind())
		}
	}
}

func TestLibraryScanEnqueuesEveryFolder(t *testing.T) {
	var got []string
	err := enqueueScanFolders([]string{"a", "b", "c", "d", "e"}, 2, func(p processParams) error {
		if len(p.IDs) > 2 {
			t.Fatal("batch too large")
		}
		got = append(got, p.IDs...)
		return nil
	})
	if err != nil || !slices.Equal(got, []string{"a", "b", "c", "d", "e"}) {
		t.Fatalf("got %v err %v", got, err)
	}
}
