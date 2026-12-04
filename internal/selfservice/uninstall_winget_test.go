package selfservice

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func newWingetTargetTestService(t *testing.T, packages []PackageItem) *Service {
	t.Helper()

	cm, err := NewCatalogManager(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, cm.UpdatePackages(packages))

	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)

	return &Service{catalogMgr: cm, installedStore: store}
}

// A self-service winget record is keyed by the catalog UUID. The uninstall
// command must target the catalog source instead, never the UUID.
func TestWingetUninstallTarget_UsesCatalogSourceURL(t *testing.T) {
	const catalogID = "9d69cb29-368c-47c1-92e1-927f67bfec25"
	svc := newWingetTargetTestService(t, []PackageItem{{
		ID:          catalogID,
		Name:        "E2E-WINGET",
		PackageType: "winget",
		SourceURL:   "Notepad++.Notepad++",
		Enabled:     true,
	}})
	require.NoError(t, svc.installedStore.RecordInstalled(PackageItem{
		ID:          catalogID,
		Name:        "E2E-WINGET",
		PackageType: "winget",
		SourceURL:   "Notepad++.Notepad++",
	}))

	target, ok := svc.WingetUninstallTarget(catalogID, "E2E-WINGET")
	require.True(t, ok)
	require.Equal(t, "Notepad++.Notepad++", target)
}

// The installed record keeps the winget identifier so uninstall still works
// after the catalog entry is gone.
func TestWingetUninstallTarget_FallsBackToInstalledRecord(t *testing.T) {
	const catalogID = "pkg-winget-record"
	svc := newWingetTargetTestService(t, nil)
	require.NoError(t, svc.installedStore.RecordInstalled(PackageItem{
		ID:          catalogID,
		Name:        "Recorded Winget",
		PackageType: "winget",
		SourceURL:   "Publisher.App",
	}))

	record, found := svc.installedStore.GetInstalled(catalogID)
	require.True(t, found)
	require.Equal(t, "Publisher.App", record.WingetID)

	target, ok := svc.WingetUninstallTarget(catalogID, "Recorded Winget")
	require.True(t, ok)
	require.Equal(t, "Publisher.App", target)
}

// Non-winget packages must keep their existing uninstall path.
func TestWingetUninstallTarget_NonWingetNotResolved(t *testing.T) {
	const catalogID = "pkg-msi"
	svc := newWingetTargetTestService(t, []PackageItem{{
		ID:          catalogID,
		Name:        "MSI App",
		PackageType: "msi",
	}})

	_, ok := svc.WingetUninstallTarget(catalogID, "MSI App")
	require.False(t, ok)
}

// An ambiguous display name with no known catalog ID must not select a winget
// identifier for some other record.
func TestWingetUninstallTarget_AmbiguousNameNotResolved(t *testing.T) {
	svc := newWingetTargetTestService(t, nil)
	for _, id := range []string{"pkg-a", "pkg-b"} {
		require.NoError(t, svc.installedStore.RecordInstalled(PackageItem{
			ID:          id,
			Name:        "Shared Winget",
			PackageType: "winget",
			SourceURL:   "Publisher." + id,
		}))
	}

	_, ok := svc.WingetUninstallTarget("missing-id", "Shared Winget")
	require.False(t, ok)
}

// Only winget records store a winget identifier; the catalog UUID stays the
// deployment row key.
func TestRecordInstalled_StoresWingetIDOnlyForWinget(t *testing.T) {
	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)

	require.NoError(t, store.RecordInstalled(PackageItem{
		ID:          "uuid-winget",
		Name:        "Winget App",
		PackageType: "winget",
		SourceURL:   "Publisher.App",
	}))
	require.NoError(t, store.RecordInstalled(PackageItem{
		ID:          "uuid-msi",
		Name:        "MSI App",
		PackageType: "msi",
		SourceURL:   "https://example.test/app.msi",
	}))

	winget, found := store.GetInstalled("uuid-winget")
	require.True(t, found)
	require.Equal(t, "Publisher.App", winget.WingetID)

	msi, found := store.GetInstalled("uuid-msi")
	require.True(t, found)
	require.Empty(t, msi.WingetID)
}
