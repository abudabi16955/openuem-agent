package selfservice

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// An unreadable store must be moved aside, not silently replaced by the next
// save: the original bytes stay available for recovery and the fresh map can
// still be written.
func TestInstalledStore_CorruptFileIsQuarantined(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "installed_packages.json")
	corrupt := []byte(`{"corrupt":`)
	require.NoError(t, os.WriteFile(storePath, corrupt, 0600))

	store, err := NewInstalledStore(storePath)
	require.NoError(t, err, "a corrupt store must not stop the service from starting")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var quarantined string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "installed_packages.json.corrupt-") {
			quarantined = filepath.Join(dir, entry.Name())
		}
	}
	require.NotEmpty(t, quarantined, "the corrupt file must be quarantined")

	saved, err := os.ReadFile(quarantined)
	require.NoError(t, err)
	require.Equal(t, corrupt, saved, "quarantine must keep the original bytes")

	_, err = os.Stat(storePath)
	require.ErrorIs(t, err, os.ErrNotExist, "the corrupt file must be moved, not copied")

	// A forced save after the quarantine writes a valid store and must not
	// touch the quarantined copy.
	require.NoError(t, store.RecordInstalled(PackageItem{
		ID:      "new-package",
		Name:    "New Package",
		Version: "1.0",
	}))

	reloaded, err := NewInstalledStore(storePath)
	require.NoError(t, err)
	_, found := reloaded.GetInstalled("new-package")
	require.True(t, found)

	savedAfter, err := os.ReadFile(quarantined)
	require.NoError(t, err)
	require.Equal(t, corrupt, savedAfter, "the quarantined bytes must survive a later save")
}

// A failed quarantine must be reported instead of allowing the next save to
// overwrite the only copy.
func TestInstalledStore_QuarantineFailureIsReported(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "installed_packages.json")
	require.NoError(t, os.WriteFile(storePath, []byte(`{"corrupt":`), 0600))

	// Make the directory read-only so the rename cannot succeed. Root ignores
	// permission bits, so skip this negative case in that environment.
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	require.NoError(t, os.Chmod(dir, 0500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })

	store := &InstalledStore{filePath: storePath, records: map[string]InstalledPackageRecord{}}
	err := store.load()
	require.Error(t, err)
	require.Contains(t, err.Error(), "quarantine failed")
}
