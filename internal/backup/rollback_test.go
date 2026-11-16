// In-package test: the force restore's rollback — moving the old
// store back when the install fails — must be reported, never
// swallowed. The rename seam is unexported, so this test lives in
// package backup, not backup_test.
package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/StefVanG/memorai/internal/store"
)

// TestRestoreReportsMoveBackFailure: the install of the staged store
// fails and the move of the old store back fails too; the error then
// names both directories, and the old store is kept where it is —
// in the replaced- directory, never deleted.
func TestRestoreReportsMoveBackFailure(t *testing.T) {
	tmp := t.TempDir()
	homeA := filepath.Join(tmp, "a")
	if err := store.Init(homeA); err != nil {
		t.Fatalf("init A: %v", err)
	}
	out := filepath.Join(tmp, "backup.age")
	if err := Write(homeA, out, "correct-horse-battery-staple"); err != nil {
		t.Fatalf("backup.Write: %v", err)
	}
	homeB := filepath.Join(tmp, "b")
	if err := store.Init(homeB); err != nil {
		t.Fatalf("init B: %v", err)
	}
	// Fail the install (staging -> home) and the move back
	// (replaced- -> home); let the move into replaced- pass.
	orig := rename
	rename = func(src, dst string) error {
		if dst == filepath.Join(homeB, "memorai.db") {
			return errors.New("injected install failure")
		}
		if strings.HasPrefix(filepath.Dir(src), filepath.Join(homeB, "replaced-")) {
			return errors.New("injected move-back failure")
		}
		return orig(src, dst)
	}
	t.Cleanup(func() { rename = orig })
	_, err := Restore(out, homeB, "correct-horse-battery-staple", true)
	if err == nil {
		t.Fatal("restore with a failed rollback: want an error, got nil")
	}
	// The replaced- directory: find it in the home, the error must
	// name it exactly.
	entries, rerr := os.ReadDir(homeB)
	if rerr != nil {
		t.Fatal(rerr)
	}
	var replaced string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "replaced-") {
			if replaced != "" {
				t.Fatalf("several replaced- directories: %s and %s", replaced, e.Name())
			}
			replaced = e.Name()
		}
	}
	if replaced == "" {
		t.Fatalf("no replaced-<timestamp> directory in %s", homeB)
	}
	replacedPath := filepath.Join(homeB, replaced)
	want := "memorai: restore failed and the old store could not be put back; " +
		"it is kept in " + replacedPath +
		": move its files back into " + homeB + " by hand"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
	// The old store is kept, complete, in the replaced- directory.
	if _, err := os.Stat(filepath.Join(replacedPath, "memorai.db")); err != nil {
		t.Fatalf("the old store is not kept in %s: %v", replacedPath, err)
	}
	// And the home does not have a half-installed database: the
	// staged one was not installed, the old one was moved out.
	if _, err := os.Stat(filepath.Join(homeB, "memorai.db")); err == nil {
		t.Fatal("the home still has a memorai.db after a failed restore")
	}
}
