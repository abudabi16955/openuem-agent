package selfservice

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstalledStore(t *testing.T) {
	tmpDir := t.TempDir()
	storePath := filepath.Join(tmpDir, "installed_packages.json")

	store, err := NewInstalledStore(storePath)
	if err != nil {
		t.Fatalf("NewInstalledStore failed: %v", err)
	}

	pkg := PackageItem{
		ID:      "pkg-7zip",
		Name:    "7-Zip",
		Version: "23.01",
	}

	if err := store.RecordInstalled(pkg); err != nil {
		t.Fatalf("RecordInstalled failed: %v", err)
	}

	rec, ok := store.GetInstalled("pkg-7zip")
	if !ok {
		t.Fatalf("expected pkg-7zip to be installed")
	}
	if rec.Version != "23.01" {
		t.Fatalf("expected version 23.01, got %s", rec.Version)
	}

	recByName, ok := store.GetInstalledByName("7-zip")
	if !ok {
		t.Fatalf("expected 7-zip by name to be installed")
	}
	if recByName.Version != "23.01" {
		t.Fatalf("expected version 23.01, got %s", recByName.Version)
	}

	// Verify persistence by reloading
	store2, err := NewInstalledStore(storePath)
	if err != nil {
		t.Fatalf("NewInstalledStore reload failed: %v", err)
	}
	recReloaded, ok := store2.GetInstalled("pkg-7zip")
	if !ok || recReloaded.Version != "23.01" {
		t.Fatalf("reloaded store missing or wrong version")
	}

	// Verify DetectInstalledVersion
	detected := DetectInstalledVersion(pkg, store2)
	if detected != "23.01" {
		t.Fatalf("expected detected version 23.01, got %s", detected)
	}

	pkgUnknown := PackageItem{
		ID:   "unknown",
		Name: "Unknown App",
	}
	detectedUnknown := DetectInstalledVersion(pkgUnknown, store2)
	if detectedUnknown != "" {
		t.Fatalf("expected empty detected version for unknown app, got %s", detectedUnknown)
	}

	_ = os.Remove(storePath)
}

func TestDetectInstalledVersion_S17(t *testing.T) {
	// Backup original scan function and restore after test
	origScan := scanRegistryInstalled
	defer func() {
		scanRegistryInstalled = origScan
	}()

	mockRegistry := map[string]string{
		"go":                        "1.21.4",
		"7":                         "7.0.0",
		"google chrome":             "120.0.6099.109",
		"7-zip 23.01 (x64 edition)": "23.01",
		"mozilla firefox (x64 pl)":  "121.0",
	}

	scanRegistryInstalled = func() (map[string]string, error) {
		return mockRegistry, nil
	}

	// 1. Package "Google Chrome" should NOT match "go"
	// Before S-17: "google chrome" contained "go", causing false positive match to "go" (1.21.4)
	chromePkg := PackageItem{
		ID:   "google-chrome",
		Name: "Google Chrome",
	}
	chromeVer := DetectInstalledVersion(chromePkg, nil)
	assert.Equal(t, "120.0.6099.109", chromeVer)

	// A package named "Go Programming" should NOT match registry key "go" through substring
	// because cleanPkgName len >= 4 and strings.Contains("go", "go programming") is false
	goPkg := PackageItem{
		ID:   "pkg-golang",
		Name: "Go Programming Language",
	}
	goVer := DetectInstalledVersion(goPkg, nil)
	assert.Empty(t, goVer, "package name longer than registry app name must not match falsely")

	// 2. Package "7-Zip" should NOT match single character "7"
	// Before S-17: single char or reverse substring might match
	sevenZipPkg := PackageItem{
		ID:   "org.7zip.7zip",
		Name: "7-Zip",
	}
	sevenZipVer := DetectInstalledVersion(sevenZipPkg, nil)
	assert.Equal(t, "23.01", sevenZipVer, "should match '7-zip 23.01 (x64 edition)' but not '7'")

	// 3. Short package name (< 4 chars) without direct match should not do fuzzy matching
	shortPkg := PackageItem{
		ID:   "pkg-git",
		Name: "Git",
	}
	// Add an entry in registry that contains "git" like "digital signature tool"
	mockRegistry["digital signature tool"] = "1.0.0"
	gitVer := DetectInstalledVersion(shortPkg, nil)
	assert.Empty(t, gitVer, "short package name (< 4 chars) must not match via substring")

	// 4. Proper substring match where registry app contains full package name (>= 4 chars)
	firefoxPkg := PackageItem{
		ID:   "mozilla.firefox",
		Name: "Mozilla Firefox",
	}
	firefoxVer := DetectInstalledVersion(firefoxPkg, nil)
	assert.Equal(t, "121.0", firefoxVer)
}

func TestInstalledStore_ReconcileDropsStaleMSIRecord(t *testing.T) {
	origAuthoritative := registryScanAuthoritative
	origPresent := msiProductCodePresent
	defer func() {
		registryScanAuthoritative = origAuthoritative
		msiProductCodePresent = origPresent
	}()

	registryScanAuthoritative = true
	msiProductCodePresent = func(code string) (bool, error) {
		return normalizeProductCode(code) == normalizeProductCode("{KEEP-0000}"), nil
	}

	storePath := filepath.Join(t.TempDir(), "installed_packages.json")
	store, err := NewInstalledStore(storePath)
	require.NoError(t, err)

	keep := PackageItem{ID: "pkg-keep", Name: "Keep", Version: "1.0", PackageType: "msi"}
	gone := PackageItem{ID: "pkg-gone", Name: "Gone", Version: "2.0", PackageType: "msi"}
	require.NoError(t, store.RecordInstalledWithProductCode(keep, "{KEEP-0000}"))
	require.NoError(t, store.RecordInstalledWithProductCode(gone, "{GONE-1111}"))

	require.NoError(t, store.ReconcileInstalled())

	_, ok := store.GetInstalled(keep.ID)
	assert.True(t, ok, "record whose product is still in the registry must stay")
	_, ok = store.GetInstalled(gone.ID)
	assert.False(t, ok, "record whose MSI product is gone must be dropped")

	reloaded, err := NewInstalledStore(storePath)
	require.NoError(t, err)
	_, ok = reloaded.GetInstalled(gone.ID)
	assert.False(t, ok, "a stale record must not be recreated after reload")
}

func TestInstalledStore_ReconcileSkipsWhenRegistryNotAuthoritative(t *testing.T) {
	origAuthoritative := registryScanAuthoritative
	defer func() { registryScanAuthoritative = origAuthoritative }()
	registryScanAuthoritative = false

	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)

	pkg := PackageItem{ID: "pkg-msi", Name: "MSI", Version: "1.0", PackageType: "msi"}
	require.NoError(t, store.RecordInstalledWithProductCode(pkg, "{ANY}"))

	require.NoError(t, store.ReconcileInstalled())
	_, ok := store.GetInstalled(pkg.ID)
	assert.True(t, ok, "records must not be pruned when there is no authoritative registry")
}

func TestDetectInstalledVersion_AfterUninstall(t *testing.T) {
	origScan := scanRegistryInstalled
	defer func() { scanRegistryInstalled = origScan }()
	scanRegistryInstalled = func() (map[string]string, error) {
		return map[string]string{}, nil
	}

	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)

	pkg := PackageItem{ID: "pkg-removed", Name: "Removed Package", Version: "1.0", PackageType: "msi"}
	require.NoError(t, store.RecordInstalledWithProductCode(pkg, "{REMOVED}"))

	assert.Equal(t, "1.0", DetectInstalledVersion(pkg, store))

	require.NoError(t, store.RemoveInstalled(pkg.ID))
	assert.Empty(t, DetectInstalledVersion(pkg, store), "an uninstalled package must not be reported as installed")

	reloaded, err := NewInstalledStore(store.filePath)
	require.NoError(t, err)
	assert.Empty(t, DetectInstalledVersion(pkg, reloaded), "reloading the store must not resurrect the package")
}

func TestDetectInstalledVersion_LegacyMSIWithoutProductCode(t *testing.T) {
	origAuthoritative := registryScanAuthoritative
	origScan := scanRegistryInstalled
	origPresent := msiProductCodePresent
	defer func() {
		registryScanAuthoritative = origAuthoritative
		scanRegistryInstalled = origScan
		msiProductCodePresent = origPresent
	}()

	registryScanAuthoritative = true
	scanRegistryInstalled = func() (map[string]string, error) {
		return map[string]string{}, nil
	}
	msiProductCodePresent = func(string) (bool, error) {
		return false, nil
	}

	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)

	// Legacy record from an older agent: same name and version, no ProductCode.
	legacy := PackageItem{ID: "legacy-id", Name: "E2E-SS-7zip-2409", Version: "24.09", PackageType: "msi"}
	require.NoError(t, store.RecordInstalled(legacy))

	catalogPkg := PackageItem{ID: "new-id", Name: "E2E-SS-7zip-2409", Version: "24.09", PackageType: "msi"}
	assert.Empty(t, DetectInstalledVersion(catalogPkg, store),
		"a legacy MSI record without ProductCode must not prove installation when the product is absent from the registry")
}

func TestDetectInstalledVersion_LegacyMSIConfirmedByRegistry(t *testing.T) {
	origAuthoritative := registryScanAuthoritative
	origScan := scanRegistryInstalled
	origPresent := msiProductCodePresent
	defer func() {
		registryScanAuthoritative = origAuthoritative
		scanRegistryInstalled = origScan
		msiProductCodePresent = origPresent
	}()

	registryScanAuthoritative = true
	scanRegistryInstalled = func() (map[string]string, error) {
		return map[string]string{"e2e-ss-7zip-2409": "24.09"}, nil
	}
	msiProductCodePresent = func(string) (bool, error) {
		return false, nil
	}

	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)

	legacy := PackageItem{ID: "legacy-id", Name: "E2E-SS-7zip-2409", Version: "24.09", PackageType: "msi"}
	require.NoError(t, store.RecordInstalled(legacy))

	catalogPkg := PackageItem{ID: "new-id", Name: "E2E-SS-7zip-2409", Version: "24.09", PackageType: "msi"}
	assert.Equal(t, "24.09", DetectInstalledVersion(catalogPkg, store),
		"a legacy record confirmed by the registry DisplayName must still be detected")
}

func TestDetectInstalledVersion_LegacyMSIRegistryScanErrorFailSafe(t *testing.T) {
	origAuthoritative := registryScanAuthoritative
	origScan := scanRegistryInstalled
	origPresent := msiProductCodePresent
	defer func() {
		registryScanAuthoritative = origAuthoritative
		scanRegistryInstalled = origScan
		msiProductCodePresent = origPresent
	}()

	registryScanAuthoritative = true
	scanRegistryInstalled = func() (map[string]string, error) {
		return nil, errors.New("access denied while scanning the uninstall registry")
	}
	msiProductCodePresent = func(string) (bool, error) {
		return false, errors.New("access denied")
	}

	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)

	legacy := PackageItem{ID: "legacy-id", Name: "Unverifiable MSI", Version: "1.0", PackageType: "msi"}
	require.NoError(t, store.RecordInstalled(legacy))

	catalogPkg := PackageItem{ID: "new-id", Name: "Unverifiable MSI", Version: "1.0", PackageType: "msi"}
	assert.Empty(t, DetectInstalledVersion(catalogPkg, store),
		"an unverifiable legacy MSI record must not report a false installed version")

	require.NoError(t, store.ReconcileInstalled())
	_, ok := store.GetInstalled(legacy.ID)
	assert.True(t, ok, "reconciliation must not destroy records when the registry scan fails")
}

func TestDetectInstalledVersion_NonMSILegacyRecordKeepsStoreFallback(t *testing.T) {
	origAuthoritative := registryScanAuthoritative
	origScan := scanRegistryInstalled
	defer func() {
		registryScanAuthoritative = origAuthoritative
		scanRegistryInstalled = origScan
	}()

	registryScanAuthoritative = true
	scanRegistryInstalled = func() (map[string]string, error) {
		return map[string]string{}, nil
	}

	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)

	legacy := PackageItem{ID: "legacy-exe", Name: "Legacy EXE App", Version: "2.0", PackageType: "exe"}
	require.NoError(t, store.RecordInstalled(legacy))

	catalogPkg := PackageItem{ID: "legacy-exe", Name: "Legacy EXE App", Version: "2.0", PackageType: "exe"}
	assert.Equal(t, "2.0", DetectInstalledVersion(catalogPkg, store),
		"non-MSI package types must keep the installed store fallback")
}

func TestInstalledStore_ReconcileKeepsRecordsWhenRegistryScanFails(t *testing.T) {
	origAuthoritative := registryScanAuthoritative
	origPresent := msiProductCodePresent
	defer func() {
		registryScanAuthoritative = origAuthoritative
		msiProductCodePresent = origPresent
	}()

	registryScanAuthoritative = true
	msiProductCodePresent = func(string) (bool, error) {
		return false, errors.New("access denied")
	}

	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	require.NoError(t, err)

	pkg := PackageItem{ID: "pkg-msi", Name: "MSI App", Version: "1.0", PackageType: "msi"}
	require.NoError(t, store.RecordInstalledWithProductCode(pkg, "{PRODUCT-0001}"))

	err = store.ReconcileInstalled()
	require.Error(t, err, "a failed registry scan must be reported")
	_, ok := store.GetInstalled(pkg.ID)
	assert.True(t, ok, "a failed registry scan must not prune installed records")
}
