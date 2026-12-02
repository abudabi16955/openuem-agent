package selfservice

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func withRegistryScan(t *testing.T, authoritative bool, scan func() (map[string]string, error)) {
	t.Helper()
	origAuthoritative := registryScanAuthoritative
	origScan := scanRegistryInstalled
	t.Cleanup(func() {
		registryScanAuthoritative = origAuthoritative
		scanRegistryInstalled = origScan
	})
	registryScanAuthoritative = authoritative
	scanRegistryInstalled = scan
}

func newUninstallConfirmTestService(t *testing.T) (*Service, *InstalledStore, *InstallationQueue) {
	t.Helper()
	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)
	q := NewInstallationQueue(nil, &mockExecutor{}, &mockReporter{}, "agent-test", "", store)
	t.Cleanup(q.Stop)
	return &Service{installedStore: store, queue: q}, store, q
}

func setQueueStatusForTest(q *InstallationQueue, packageID string, status JobStatus) {
	q.mu.Lock()
	defer q.mu.Unlock()
	task := &InstallationTask{ID: "test-task-" + packageID, PackageID: packageID, Status: status}
	q.packageTasks[packageID] = task
	q.tasks[task.ID] = task
}

// Confirmed removal: a rescan that no longer lists the package must drop the
// durable record and turn the portal status back to available.
func TestConfirmSelfServiceUninstalled_ClearsAfterVerifiedRemoval(t *testing.T) {
	withRegistryScan(t, true, func() (map[string]string, error) {
		return map[string]string{"unrelated app": "1.0"}, nil
	})

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-generic", Name: "Generic App", Version: "1.0", PackageType: "winget"}
	require.NoError(t, store.RecordInstalled(pkg))
	setQueueStatusForTest(q, pkg.ID, StatusInstalled)

	cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
	require.NoError(t, err)
	require.True(t, cleared)

	_, found := store.GetInstalled(pkg.ID)
	require.False(t, found, "confirmed removal must drop the installed record")
	require.Equal(t, StatusAvailable, q.GetStatusByPackageID(pkg.ID),
		"confirmed removal must reset the status to available")
	require.Empty(t, q.GetAllTasks())
}

// The catalog ID and the stored package ID can differ when the record is
// resolved by display name; clearing by name must still drop that record.
func TestConfirmSelfServiceUninstalled_ClearsRecordMatchedByName(t *testing.T) {
	withRegistryScan(t, true, func() (map[string]string, error) {
		return map[string]string{"unrelated app": "1.0"}, nil
	})

	svc, store, q := newUninstallConfirmTestService(t)
	legacy := PackageItem{ID: "legacy-id", Name: "7-Zip", Version: "24.09", PackageType: "winget"}
	require.NoError(t, store.RecordInstalled(legacy))
	setQueueStatusForTest(q, legacy.ID, StatusInstalled)

	cleared, err := svc.ConfirmSelfServiceUninstalled("catalog-id", legacy.Name)
	require.NoError(t, err)
	require.True(t, cleared)

	_, found := store.GetInstalled(legacy.ID)
	require.False(t, found, "a record matched by display name must be removed")
	require.Equal(t, StatusAvailable, q.GetStatusByPackageID(legacy.ID))
}

// A rollback case: the uninstall reported success but the package is still in
// the registry scan (winget 0x8A150014). Both the record and status must stay.
func TestConfirmSelfServiceUninstalled_KeepsStateWhenStillInstalled(t *testing.T) {
	withRegistryScan(t, true, func() (map[string]string, error) {
		return map[string]string{"generic app": "1.0", "unrelated app": "2.0"}, nil
	})

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-generic", Name: "Generic App", Version: "1.0", PackageType: "winget"}
	require.NoError(t, store.RecordInstalled(pkg))
	setQueueStatusForTest(q, pkg.ID, StatusInstalled)

	cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
	require.Error(t, err)
	require.False(t, cleared)

	_, found := store.GetInstalled(pkg.ID)
	require.True(t, found, "an unconfirmed removal must keep the installed record")
	require.Equal(t, StatusInstalled, q.GetStatusByPackageID(pkg.ID),
		"an unconfirmed removal must keep the status")
}

// Absence can only be trusted when the scan itself is authoritative and
// successful. Otherwise the state stays so the operator can retry.
func TestConfirmSelfServiceUninstalled_KeepsStateWhenScanUnreliable(t *testing.T) {
	tests := []struct {
		name          string
		authoritative bool
		scan          func() (map[string]string, error)
	}{
		{
			name:          "scan not available on platform",
			authoritative: false,
			scan: func() (map[string]string, error) {
				return map[string]string{"unrelated app": "1.0"}, nil
			},
		},
		{
			name:          "scan error",
			authoritative: true,
			scan: func() (map[string]string, error) {
				return nil, errors.New("registry unavailable")
			},
		},
		{
			name:          "empty scan",
			authoritative: true,
			scan: func() (map[string]string, error) {
				return map[string]string{}, nil
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withRegistryScan(t, tc.authoritative, tc.scan)

			svc, store, q := newUninstallConfirmTestService(t)
			pkg := PackageItem{ID: "pkg-generic", Name: "Generic App", Version: "1.0", PackageType: "winget"}
			require.NoError(t, store.RecordInstalled(pkg))
			setQueueStatusForTest(q, pkg.ID, StatusInstalled)

			cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
			require.Error(t, err)
			require.False(t, cleared)

			_, found := store.GetInstalled(pkg.ID)
			require.True(t, found, "an unreliable scan must keep the installed record")
			require.Equal(t, StatusInstalled, q.GetStatusByPackageID(pkg.ID),
				"an unreliable scan must keep the status")
		})
	}
}

// In-flight installations must not be cleared even when the rescan cannot see
// the package, matching ClearPackageStatus's active-task guard.
func TestConfirmSelfServiceUninstalled_PreservesActiveTask(t *testing.T) {
	withRegistryScan(t, true, func() (map[string]string, error) {
		return map[string]string{"unrelated app": "1.0"}, nil
	})

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-active", Name: "Active App", Version: "1.0", PackageType: "winget"}
	require.NoError(t, store.RecordInstalled(pkg))
	setQueueStatusForTest(q, pkg.ID, StatusInstalling)

	cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
	require.NoError(t, err)
	require.True(t, cleared)

	require.Equal(t, StatusInstalling, q.GetStatusByPackageID(pkg.ID),
		"an in-flight installation must not be cleared")
	require.Contains(t, packageIDsFromTasks(q.GetAllTasks()), pkg.ID,
		"the active task must stay in the queue")
}

// Generic uninstalls also run for packages the self-service module does not
// track. Those must be a no-op: no scan, no error, no state change.
func TestConfirmSelfServiceUninstalled_UntrackedPackageIsNoOp(t *testing.T) {
	withRegistryScan(t, true, func() (map[string]string, error) {
		return nil, errors.New("scan must not run for an untracked package")
	})

	svc, _, _ := newUninstallConfirmTestService(t)

	cleared, err := svc.ConfirmSelfServiceUninstalled("unknown-id", "Unknown App")
	require.NoError(t, err)
	require.False(t, cleared)
}
