package selfservice

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func withRegistryScanResult(t *testing.T, authoritative bool, result RegistryScanResult, scanErr error) {
	t.Helper()
	origAuthoritative := registryScanAuthoritative
	origScan := scanRegistryInstalledDetailed
	t.Cleanup(func() {
		registryScanAuthoritative = origAuthoritative
		scanRegistryInstalledDetailed = origScan
	})
	registryScanAuthoritative = authoritative
	scanRegistryInstalledDetailed = func() (RegistryScanResult, error) {
		return result, scanErr
	}
}

func newUninstallConfirmTestService(t *testing.T) (*Service, *InstalledStore, *InstallationQueue) {
	t.Helper()
	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)
	q := NewInstallationQueue(nil, &mockExecutor{}, &mockReporter{}, "agent-test", "", store)
	t.Cleanup(q.Stop)
	return &Service{installedStore: store, queue: q}, store, q
}

func recordWithARPEvidence(t *testing.T, store *InstalledStore, pkg PackageItem, keys ...string) {
	t.Helper()
	require.NoError(t, store.RecordInstalledWithEvidence(pkg, "", keys))
}

func setQueueStatusForTest(q *InstallationQueue, packageID string, status JobStatus) {
	q.mu.Lock()
	defer q.mu.Unlock()
	task := &InstallationTask{ID: "test-task-" + packageID, PackageID: packageID, Status: status}
	q.packageTasks[packageID] = task
	q.tasks[task.ID] = task
}

// Confirmed removal: a complete rescan that no longer lists a package whose
// uninstall-registry identity was recorded must drop the durable record and
// turn the portal status back to available.
func TestConfirmSelfServiceUninstalled_ClearsAfterVerifiedRemoval(t *testing.T) {
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"unrelated app": "1.0"},
		Complete: true,
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-generic", Name: "Generic App", Version: "1.0", PackageType: "winget"}
	recordWithARPEvidence(t, store, pkg, "generic app")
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
// resolved by a unique display name; clearing by name must still drop exactly
// that record.
func TestConfirmSelfServiceUninstalled_ClearsRecordMatchedByName(t *testing.T) {
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"unrelated app": "1.0"},
		Complete: true,
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	legacy := PackageItem{ID: "legacy-id", Name: "7-Zip", Version: "24.09", PackageType: "winget"}
	recordWithARPEvidence(t, store, legacy, "7-zip")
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
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"generic app": "1.0", "unrelated app": "2.0"},
		Complete: true,
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-generic", Name: "Generic App", Version: "1.0", PackageType: "winget"}
	recordWithARPEvidence(t, store, pkg, "generic app")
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
		result        RegistryScanResult
		scanErr       error
	}{
		{
			name:          "scan not available on platform",
			authoritative: false,
			result: RegistryScanResult{
				Apps:     map[string]string{"unrelated app": "1.0"},
				Complete: true,
			},
		},
		{
			name:          "scan error",
			authoritative: true,
			scanErr:       errors.New("registry unavailable"),
		},
		{
			name:          "empty scan",
			authoritative: true,
			result:        RegistryScanResult{Apps: map[string]string{}, Complete: true},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			withRegistryScanResult(t, tc.authoritative, tc.result, tc.scanErr)

			svc, store, q := newUninstallConfirmTestService(t)
			pkg := PackageItem{ID: "pkg-generic", Name: "Generic App", Version: "1.0", PackageType: "winget"}
			recordWithARPEvidence(t, store, pkg, "generic app")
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

// A partial scan (for example one unreadable per-user hive) is a limited view,
// never proof of absence, even when it contains unrelated entries.
func TestConfirmSelfServiceUninstalled_PartialScanDoesNotClear(t *testing.T) {
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"unrelated app": "1.0"},
		Complete: false,
		Errors:   []error{errors.New("HKCU uninstall key: access denied")},
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-generic", Name: "Generic App", Version: "1.0", PackageType: "winget"}
	recordWithARPEvidence(t, store, pkg, "generic app")
	setQueueStatusForTest(q, pkg.ID, StatusInstalled)

	cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
	require.Error(t, err)
	require.Contains(t, err.Error(), "incomplete")
	require.False(t, cleared)

	_, found := store.GetInstalled(pkg.ID)
	require.True(t, found, "a partial scan must not clear the installed record")
	require.Equal(t, StatusInstalled, q.GetStatusByPackageID(pkg.ID))
}

// An entry without DisplayVersion is still present; it must not be treated as
// absent just because its version is empty.
func TestConfirmSelfServiceUninstalled_EntryWithoutDisplayVersionIsPresent(t *testing.T) {
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"generic app": "", "unrelated app": "1.0"},
		Complete: true,
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-generic", Name: "Generic App", Version: "1.0", PackageType: "exe"}
	recordWithARPEvidence(t, store, pkg, "generic app")
	setQueueStatusForTest(q, pkg.ID, StatusInstalled)

	cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
	require.Error(t, err)
	require.False(t, cleared)
	require.Contains(t, err.Error(), "still installed")

	_, found := store.GetInstalled(pkg.ID)
	require.True(t, found)
}

// Packages that never wrote an uninstall-registry entry (portable zip/exe,
// winget without ARP) cannot be confirmed from the registry; cleanup must fail
// closed even when a complete scan does not list them.
func TestConfirmSelfServiceUninstalled_PortableWithoutEvidenceFailsClosed(t *testing.T) {
	for _, pkgType := range []string{"zip", "exe", "winget", ""} {
		t.Run(pkgType, func(t *testing.T) {
			withRegistryScanResult(t, true, RegistryScanResult{
				Apps:     map[string]string{"unrelated app": "1.0"},
				Complete: true,
			}, nil)

			svc, store, q := newUninstallConfirmTestService(t)
			pkg := PackageItem{ID: "pkg-" + pkgType, Name: "Portable App", Version: "1.0", PackageType: pkgType}
			require.NoError(t, store.RecordInstalled(pkg))
			setQueueStatusForTest(q, pkg.ID, StatusInstalled)

			cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
			require.Error(t, err)
			require.Contains(t, err.Error(), "no verifiable installation evidence")
			require.False(t, cleared)

			_, found := store.GetInstalled(pkg.ID)
			require.True(t, found, "a package without registry evidence must not be cleared")
			require.Equal(t, StatusInstalled, q.GetStatusByPackageID(pkg.ID))
		})
	}
}

// Two installed records that share a display name must not make a request for
// one of them clear the other (generic path).
func TestConfirmSelfServiceUninstalled_SameNameCollisionKeepsForeignRecord(t *testing.T) {
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"unrelated app": "1.0"},
		Complete: true,
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	a := PackageItem{ID: "pkg-a", Name: "Shared Name", Version: "1.0", PackageType: "exe"}
	b := PackageItem{ID: "pkg-b", Name: "Shared Name", Version: "2.0", PackageType: "exe"}
	recordWithARPEvidence(t, store, a, "shared name")
	recordWithARPEvidence(t, store, b, "shared name")
	setQueueStatusForTest(q, a.ID, StatusInstalled)
	setQueueStatusForTest(q, b.ID, StatusInstalled)

	for i := 0; i < 50; i++ {
		cleared, err := svc.ConfirmSelfServiceUninstalled(a.ID, a.Name)
		require.NoError(t, err)
		require.True(t, cleared)

		_, found := store.GetInstalled(b.ID)
		require.True(t, found, "an unrelated same-named record must never be removed")
		require.Equal(t, StatusInstalled, q.GetStatusByPackageID(b.ID),
			"an unrelated same-named status must never be cleared")

		// Re-create the target for the next iteration.
		recordWithARPEvidence(t, store, a, "shared name")
		setQueueStatusForTest(q, a.ID, StatusInstalled)
	}
}

// The MSI path must resolve cleanup by the exact record ID; a shared display
// name must not select or delete a different MSI record.
func TestUninstalledStateIDs_SameNameCollisionKeepsForeignMSIRecord(t *testing.T) {
	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)
	svc := &Service{installedStore: store}

	a := PackageItem{ID: "msi-a", Name: "Shared MSI", Version: "1.0", PackageType: "msi"}
	b := PackageItem{ID: "msi-b", Name: "Shared MSI", Version: "1.0", PackageType: "msi"}
	require.NoError(t, store.RecordInstalledWithProductCode(a, "{A}"))
	require.NoError(t, store.RecordInstalledWithProductCode(b, "{B}"))

	for i := 0; i < 50; i++ {
		resolved := svc.resolveInstalledRecord(a.ID, a.Name)
		require.False(t, resolved.ambiguous)
		require.True(t, resolved.found)
		require.Equal(t, a.ID, resolved.record.PackageID)

		svc.forgetInstalledPackage(uninstalledStateIDs(a.ID, resolved)...)

		_, found := store.GetInstalled(b.ID)
		require.True(t, found, "an unrelated same-named MSI record must never be removed")

		require.NoError(t, store.RecordInstalledWithProductCode(a, "{A}"))
	}
}

// A display name shared by several records is ambiguous: a request that cannot
// be tied to an exact catalog ID must fail closed and clear nothing.
func TestConfirmSelfServiceUninstalled_AmbiguousNameFailsClosed(t *testing.T) {
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"unrelated app": "1.0"},
		Complete: true,
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	a := PackageItem{ID: "pkg-a", Name: "Shared Name", Version: "1.0", PackageType: "exe"}
	b := PackageItem{ID: "pkg-b", Name: "Shared Name", Version: "2.0", PackageType: "exe"}
	recordWithARPEvidence(t, store, a, "shared name")
	recordWithARPEvidence(t, store, b, "shared name")
	setQueueStatusForTest(q, a.ID, StatusInstalled)
	setQueueStatusForTest(q, b.ID, StatusInstalled)

	cleared, err := svc.ConfirmSelfServiceUninstalled("catalog-missing", "Shared Name")
	require.Error(t, err)
	require.Contains(t, err.Error(), "share the display name")
	require.False(t, cleared)

	for _, id := range []string{a.ID, b.ID} {
		_, found := store.GetInstalled(id)
		require.True(t, found)
		require.Equal(t, StatusInstalled, q.GetStatusByPackageID(id))
	}
}

// Unicode and case differences must match the same registry entry.
func TestConfirmSelfServiceUninstalled_UnicodeCaseInsensitive(t *testing.T) {
	present := func(t *testing.T) {
		withRegistryScanResult(t, true, RegistryScanResult{
			Apps:     map[string]string{"ünïcode app": "", "unrelated": "1.0"},
			Complete: true,
		}, nil)

		svc, store, q := newUninstallConfirmTestService(t)
		pkg := PackageItem{ID: "pkg-unicode", Name: "Ünïcode App", Version: "1.0", PackageType: "exe"}
		recordWithARPEvidence(t, store, pkg, "ünïcode app")
		setQueueStatusForTest(q, pkg.ID, StatusInstalled)

		cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
		require.Error(t, err)
		require.False(t, cleared)
	}

	absent := func(t *testing.T) {
		withRegistryScanResult(t, true, RegistryScanResult{
			Apps:     map[string]string{"unrelated": "1.0"},
			Complete: true,
		}, nil)

		svc, store, q := newUninstallConfirmTestService(t)
		pkg := PackageItem{ID: "pkg-unicode", Name: "Ünïcode App", Version: "1.0", PackageType: "exe"}
		recordWithARPEvidence(t, store, pkg, "ünïcode app")
		setQueueStatusForTest(q, pkg.ID, StatusInstalled)

		cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
		require.NoError(t, err)
		require.True(t, cleared)
	}

	t.Run("present with different case", present)
	t.Run("absent", absent)
}

// The old substring rule treated package "Code" as still installed whenever
// "Visual Studio Code" was present. The anchored rule must not confuse them.
func TestConfirmSelfServiceUninstalled_NoSubstringFalseMatch(t *testing.T) {
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"visual studio code": "1.90.0"},
		Complete: true,
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-code", Name: "Code", Version: "1.0", PackageType: "exe"}
	recordWithARPEvidence(t, store, pkg, "code")
	setQueueStatusForTest(q, pkg.ID, StatusInstalled)

	cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
	require.NoError(t, err)
	require.True(t, cleared)

	_, found := store.GetInstalled(pkg.ID)
	require.False(t, found)
}

// A leading prefix that is not a word boundary must not match either.
func TestConfirmSelfServiceUninstalled_NoPrefixWordFalseMatch(t *testing.T) {
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"codeviewer": "1.0"},
		Complete: true,
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-code", Name: "Code", Version: "1.0", PackageType: "exe"}
	recordWithARPEvidence(t, store, pkg, "code")
	setQueueStatusForTest(q, pkg.ID, StatusInstalled)

	cleared, err := svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
	require.NoError(t, err)
	require.True(t, cleared)
}

// In-flight installations must not be cleared even when the rescan cannot see
// the package, matching ClearPackageStatus's active-task guard.
func TestConfirmSelfServiceUninstalled_PreservesActiveTask(t *testing.T) {
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     map[string]string{"unrelated app": "1.0"},
		Complete: true,
	}, nil)

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-active", Name: "Active App", Version: "1.0", PackageType: "winget"}
	recordWithARPEvidence(t, store, pkg, "active app")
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
	withRegistryScanResult(t, true, RegistryScanResult{
		Apps:     nil,
		Complete: false,
	}, errors.New("scan must not run for an untracked package"))

	svc, _, _ := newUninstallConfirmTestService(t)

	cleared, err := svc.ConfirmSelfServiceUninstalled("unknown-id", "Unknown App")
	require.NoError(t, err)
	require.False(t, cleared)
}

// Install completion and removal confirmation share a state lock, so an install
// that finishes during a confirmation scan cannot be erased by the cleanup.
func TestConfirmSelfServiceUninstalled_SerializesWithInstallCompletion(t *testing.T) {
	origAuthoritative := registryScanAuthoritative
	origScan := scanRegistryInstalledDetailed
	t.Cleanup(func() {
		registryScanAuthoritative = origAuthoritative
		scanRegistryInstalledDetailed = origScan
	})
	registryScanAuthoritative = true

	scanStarted := make(chan struct{})
	releaseScan := make(chan struct{})
	var startOnce sync.Once
	scanRegistryInstalledDetailed = func() (RegistryScanResult, error) {
		startOnce.Do(func() { close(scanStarted) })
		<-releaseScan
		return RegistryScanResult{Apps: map[string]string{"unrelated app": "1.0"}, Complete: true}, nil
	}

	svc, store, q := newUninstallConfirmTestService(t)
	pkg := PackageItem{ID: "pkg-race", Name: "Race App", Version: "1.0", PackageType: "exe"}
	recordWithARPEvidence(t, store, pkg, "race app")
	setQueueStatusForTest(q, pkg.ID, StatusInstalled)

	task := &InstallationTask{ID: "task-race", PackageID: pkg.ID, Package: pkg, Status: StatusInstalling}

	confirmDone := make(chan struct{})
	go func() {
		defer close(confirmDone)
		_, _ = svc.ConfirmSelfServiceUninstalled(pkg.ID, pkg.Name)
	}()

	select {
	case <-scanStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("confirmation scan did not start")
	}

	finishDone := make(chan struct{})
	go func() {
		defer close(finishDone)
		q.finishTask(task, StatusInstalled, "ok", "")
	}()

	select {
	case <-finishDone:
		t.Fatal("install completion must not run while removal confirmation holds the state lock")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseScan)
	<-confirmDone

	select {
	case <-finishDone:
	case <-time.After(2 * time.Second):
		t.Fatal("install completion did not run after the confirmation released the lock")
	}

	_, found := store.GetInstalled(pkg.ID)
	require.True(t, found, "a completed install must be recorded after the confirmation finishes")
}
