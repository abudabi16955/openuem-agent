package selfservice

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestBuildMSIUninstallArgs(t *testing.T) {
	got := buildMSIUninstallArgs("{11111111-2222-3333-4444-555555555555}")
	want := []string{"/x", "{11111111-2222-3333-4444-555555555555}", "/quiet", "/norestart"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildMSIUninstallArgs = %v, want %v", got, want)
	}
}

func TestResolveSelfServiceMSIUninstall(t *testing.T) {
	const pkgID = "package-uuid"
	tests := []struct {
		name       string
		catalog    string
		record     InstalledPackageRecord
		found      bool
		cachedCode string
		handled    bool
		wantCode   string
		wantErr    bool
	}{
		{
			name:     "catalog msi with recorded ProductCode",
			catalog:  "msi",
			record:   InstalledPackageRecord{PackageID: pkgID, PackageType: "msi", ProductCode: "{AAA}"},
			found:    true,
			handled:  true,
			wantCode: "{AAA}",
		},
		{
			name:       "catalog msi without record uses cached MSI ProductCode",
			catalog:    "msi",
			cachedCode: "{BBB}",
			handled:    true,
			wantCode:   "{BBB}",
		},
		{
			name:    "catalog msi without any ProductCode fails instead of winget",
			catalog: "msi",
			handled: true,
			wantErr: true,
		},
		{
			name:    "catalog exe keeps the generic uninstall path",
			catalog: "exe",
			record:  InstalledPackageRecord{PackageID: pkgID, PackageType: "exe"},
			found:   true,
			handled: false,
		},
		{
			name:     "legacy record with ProductCode",
			record:   InstalledPackageRecord{PackageID: pkgID, ProductCode: "{CCC}"},
			found:    true,
			handled:  true,
			wantCode: "{CCC}",
		},
		{
			name:    "legacy record without ProductCode keeps the generic path",
			record:  InstalledPackageRecord{PackageID: pkgID},
			found:   true,
			handled: false,
		},
		{
			name:    "unknown package keeps the generic path",
			handled: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cached := func() string { return tc.cachedCode }
			target, handled, err := resolveSelfServiceMSIUninstall(pkgID, tc.catalog, tc.record, tc.found, cached)
			if handled != tc.handled {
				t.Fatalf("handled = %v, want %v (err %v)", handled, tc.handled, err)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got target %+v", target)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantCode != "" && target.ProductCode != tc.wantCode {
				t.Fatalf("ProductCode = %q, want %q", target.ProductCode, tc.wantCode)
			}
		})
	}
}

func TestInstalledStoreRecordsProductCodeAndRemoves(t *testing.T) {
	store, err := NewInstalledStore(filepath.Join(t.TempDir(), "installed_packages.json"))
	if err != nil {
		t.Fatalf("NewInstalledStore: %v", err)
	}
	pkg := PackageItem{ID: "pkg-msi", Name: "7-Zip", Version: "24.09", PackageType: "msi"}
	if err := store.RecordInstalledWithProductCode(pkg, "{AAAA-BBBB}"); err != nil {
		t.Fatalf("RecordInstalledWithProductCode: %v", err)
	}
	record, ok := store.GetInstalled(pkg.ID)
	if !ok {
		t.Fatalf("installed record not found")
	}
	if record.ProductCode != "{AAAA-BBBB}" || record.PackageType != "msi" {
		t.Fatalf("record = %+v", record)
	}
	if err := store.RemoveInstalled(pkg.ID); err != nil {
		t.Fatalf("RemoveInstalled: %v", err)
	}
	if _, ok := store.GetInstalled(pkg.ID); ok {
		t.Fatalf("installed record still present after RemoveInstalled")
	}
}
