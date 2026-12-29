package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneRetriesInterruptedDeletesAfterReopen(t *testing.T) {
	for _, format := range []string{FormatParquet, FormatNDJSON} {
		for _, blocked := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/failure_%d", format, blocked+1), func(t *testing.T) {
				root := t.TempDir()
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				open := func() *Exporter {
					t.Helper()
					e, err := NewExporterWithOptions(root, Options{Format: format})
					check(err)
					return e
				}
				e := open()
				start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				var history attemptSlice
				for i := range 5 {
					at := start.AddDate(0, 0, i)
					history = append(history, AttemptEvent{EventID: fmt.Sprintf("evt_%d", i),
						Sequence: uint64(i + 1), StartedAt: at, CompletedAt: at, Status: "success"})
				}
				initial, err := e.Export(history[:3])
				check(err)
				path := func(i int) string { return filepath.Join(root, initial.Files[i].Path) }

				// A non-empty directory in place of the file makes unlink fail even
				// when the test runs as root. Restore the original before retrying.
				block := path(blocked)
				check(os.Rename(block, block+".held"))
				check(os.Mkdir(block, 0o700))
				child := filepath.Join(block, "occupied")
				check(os.WriteFile(child, nil, 0o600))
				if _, err := e.PruneBefore(start.AddDate(0, 0, 2)); err == nil {
					t.Fatal("expected file removal to fail")
				}
				check(os.Remove(child))
				check(os.Remove(block))
				check(os.Rename(block+".held", block))
				if blocked == 1 {
					if _, err := os.Stat(filepath.Dir(path(0))); !os.IsNotExist(err) {
						t.Fatalf("first directory was not removed: %v", err)
					}
				}

				e = open()
				after, err := e.LoadManifest()
				check(err)
				if len(after.Files) != 1 || after.LastSequence != 3 || len(after.PendingDeletes) != 2 {
					t.Fatalf("retained manifest = %+v", after)
				}
				check(e.Verify(history[:3]))
				// Maintenance can export again before its next retention tick.
				_, err = e.Export(history[:4])
				check(err)
				orphan, err := e.publishPartition(history[4].CompletedAt.Format("2006-01-02"), history[4:])
				check(err)
				orphanPath := filepath.Join(root, orphan.Path)
				info, err := os.Stat(orphanPath)
				check(err)

				// The retry must work even if the current cutoff expires nothing.
				e = open()
				report, err := e.PruneBefore(start)
				check(err)
				if report.FilesRemoved != 2 || report.RowsRemoved != 2 {
					t.Fatalf("retry did not finish the interrupted batch: %+v", report)
				}
				for _, i := range []int{0, 1} {
					if _, err := os.Stat(path(i)); !os.IsNotExist(err) {
						t.Fatalf("expired file %d survived: %v", i, err)
					}
				}
				got, err := os.Stat(orphanPath)
				check(err)
				if !os.SameFile(info, got) {
					t.Fatal("interrupted export was replaced")
				}
				last, err := e.Export(history)
				check(err)
				if len(last.Files) != 3 || last.LastSequence != 5 || len(last.PendingDeletes) != 0 {
					t.Fatalf("after orphan adoption = %+v", last)
				}
				check(e.Verify(history))
				repeat, err := open().PruneBefore(start)
				check(err)
				if repeat.FilesRemoved != 0 || repeat.RowsRemoved != 0 {
					t.Fatalf("counted a finished batch twice: %+v", repeat)
				}
			})
		}
	}
}

func TestPruneRefusesPendingDeleteInsideRetainedRange(t *testing.T) {
	e, err := NewExporter(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	history := attemptSlice{{EventID: "kept", Sequence: 5, StartedAt: now, CompletedAt: now}}
	manifest, err := e.Export(history)
	if err != nil {
		t.Fatal(err)
	}
	manifest.PendingDeletes = manifest.Files
	if err := e.commitManifest(manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PruneBefore(now); err == nil {
		t.Fatal("accepted pending removal of a retained partition")
	}
	if err := e.Verify(history); err != nil {
		t.Fatal(err)
	}
}
