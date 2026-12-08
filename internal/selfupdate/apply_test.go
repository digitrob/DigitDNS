package selfupdate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPruneBackupsKeepsNewest(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"pre-update-20260101-000000",
		"pre-update-20260102-000000",
		"pre-update-20260103-000000",
	} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "not-a-backup"), 0o700); err != nil {
		t.Fatal(err)
	}

	u := &Updater{backupDir: dir}
	u.pruneBackups(2)

	if _, err := os.Stat(filepath.Join(dir, "pre-update-20260101-000000")); !os.IsNotExist(err) {
		t.Error("the oldest backup survived pruning")
	}
	for _, name := range []string{
		"pre-update-20260102-000000",
		"pre-update-20260103-000000",
		"not-a-backup",
	} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("kept entry %s is missing: %v", name, err)
		}
	}
}
