package selfservice

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var scanRegistryInstalled = ScanRegistryInstalled

// InstalledPackageRecord stores metadata about an installed package.
type InstalledPackageRecord struct {
	PackageID   string    `json:"package_id"`
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	PackageType string    `json:"package_type,omitempty"`
	ProductCode string    `json:"product_code,omitempty"`
	InstalledAt time.Time `json:"installed_at"`
}

// InstalledStore manages persistent storage of installed packages in installed_packages.json.
type InstalledStore struct {
	mu       sync.RWMutex
	filePath string
	records  map[string]InstalledPackageRecord // key: PackageID
}

// NewInstalledStore creates or opens an existing installed packages store.
func NewInstalledStore(filePath string) (*InstalledStore, error) {
	if filePath == "" {
		filePath = filepath.Join(GetSelfServiceDir(), "installed_packages.json")
	}

	store := &InstalledStore{
		filePath: filePath,
		records:  make(map[string]InstalledPackageRecord),
	}

	if err := store.load(); err != nil && !os.IsNotExist(err) {
		log.Printf("[WARN]: failed to load installed packages from %s: %v", filePath, err)
	}

	return store, nil
}

func (s *InstalledStore) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.filePath)
	if err != nil {
		return err
	}

	var recs map[string]InstalledPackageRecord
	if err := json.Unmarshal(data, &recs); err != nil {
		// Try unmarshaling as slice for backward compatibility
		var list []InstalledPackageRecord
		if errSlice := json.Unmarshal(data, &list); errSlice == nil {
			s.records = make(map[string]InstalledPackageRecord)
			for _, item := range list {
				s.records[item.PackageID] = item
			}
			return nil
		}
		return fmt.Errorf("failed to unmarshal installed packages: %w", err)
	}

	s.records = recs
	return nil
}

func (s *InstalledStore) saveLocked() error {
	dir := filepath.Dir(s.filePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create directory for installed packages store: %w", err)
	}

	data, err := json.MarshalIndent(s.records, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal installed packages: %w", err)
	}

	tmpFile := fmt.Sprintf("%s.tmp.%d", s.filePath, time.Now().UnixNano())
	if err := os.WriteFile(tmpFile, data, 0600); err != nil {
		return fmt.Errorf("failed to write tmp installed packages: %w", err)
	}

	_ = SetStrictSystemAdminPermissions(tmpFile)

	if err := os.Rename(tmpFile, s.filePath); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("failed to commit installed packages store: %w", err)
	}

	_ = SetStrictSystemAdminPermissions(s.filePath)
	return nil
}

// RecordInstalled records or updates an installed package in the store.
func (s *InstalledStore) RecordInstalled(pkg PackageItem) error {
	return s.RecordInstalledWithProductCode(pkg, "")
}

// RecordInstalledWithProductCode records an installed package together with the
// MSI ProductCode used later by console initiated uninstalls.
func (s *InstalledStore) RecordInstalledWithProductCode(pkg PackageItem, productCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.records[pkg.ID] = InstalledPackageRecord{
		PackageID:   pkg.ID,
		Name:        pkg.Name,
		Version:     pkg.Version,
		PackageType: pkg.PackageType,
		ProductCode: strings.TrimSpace(productCode),
		InstalledAt: time.Now(),
	}

	return s.saveLocked()
}

// RemoveInstalled removes an installed package record.
func (s *InstalledStore) RemoveInstalled(packageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.records[packageID]; !ok {
		return nil
	}
	delete(s.records, packageID)
	return s.saveLocked()
}

// normalizeProductCode returns a comparable form of an MSI ProductCode so that
// values read from the registry and from the store match regardless of case or
// surrounding braces.
func normalizeProductCode(productCode string) string {
	code := strings.ToLower(strings.TrimSpace(productCode))
	code = strings.TrimPrefix(code, "{")
	code = strings.TrimSuffix(code, "}")
	return code
}

// ReconcileInstalled drops records whose MSI product is no longer present in
// the Windows uninstall registry, then persists the pruned store. The registry
// is authoritative for MSI packages: a record left behind after an uninstall
// (for example one performed outside OpenUEM) must not keep reporting the
// package as installed. Records without a ProductCode are legacy entries that
// cannot be verified reliably and are kept untouched.
func (s *InstalledStore) ReconcileInstalled() error {
	if !registryScanAuthoritative {
		return nil
	}

	s.mu.RLock()
	codes := make(map[string]struct{})
	for _, rec := range s.records {
		if code := strings.TrimSpace(rec.ProductCode); code != "" {
			codes[code] = struct{}{}
		}
	}
	s.mu.RUnlock()

	if len(codes) == 0 {
		return nil
	}

	present := make(map[string]bool, len(codes))
	for code := range codes {
		found, err := msiProductCodePresent(code)
		if err != nil {
			return fmt.Errorf("failed to check MSI product code %s in the registry: %w", code, err)
		}
		present[code] = found
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	changed := false
	for id, rec := range s.records {
		code := strings.TrimSpace(rec.ProductCode)
		if code == "" {
			continue
		}
		found, checked := present[code]
		if !checked {
			// The record was added after the snapshot; leave it for the next
			// reconciliation instead of treating an unchecked code as missing.
			continue
		}
		if found {
			continue
		}
		log.Printf("[INFO]: dropping stale installed record %q (%s): MSI product %s is not present in the registry", rec.Name, id, code)
		delete(s.records, id)
		changed = true
	}

	if !changed {
		return nil
	}
	return s.saveLocked()
}

// GetInstalled retrieves the record for a specific package ID.
func (s *InstalledStore) GetInstalled(packageID string) (InstalledPackageRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[packageID]
	return rec, ok
}

// GetInstalledByName retrieves the record matching a package name (case-insensitive).
func (s *InstalledStore) GetInstalledByName(name string) (InstalledPackageRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	clean := strings.ToLower(strings.TrimSpace(name))
	for _, rec := range s.records {
		if strings.ToLower(strings.TrimSpace(rec.Name)) == clean {
			return rec, true
		}
	}
	return InstalledPackageRecord{}, false
}

// GetAllInstalled returns a map copy of all recorded installations.
func (s *InstalledStore) GetAllInstalled() map[string]InstalledPackageRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make(map[string]InstalledPackageRecord, len(s.records))
	for k, v := range s.records {
		out[k] = v
	}
	return out
}

// DetectInstalledVersion performs hybrid detection by querying installed_packages.json
// and scanning the Windows registry (HKLM, HKCU, and Wow6432Node Uninstall keys).
// On Windows the registry is authoritative for MSI packages: a store record is
// used only when the registry confirms that the product is still present.
// Legacy MSI records without a ProductCode are confirmed by DisplayName, so they
// cannot report a false "Up to date" for a product that is not installed. Other
// package types keep the previous store fallback.
func DetectInstalledVersion(pkg PackageItem, store *InstalledStore) string {
	regApps, regErr := scanRegistryInstalled()

	var versionStore string
	if rec, found := findInstalledRecord(store, pkg.ID, pkg.Name); found && rec.Version != "" {
		trustStore := !isMSIPackage(pkg) || !registryScanAuthoritative
		if !trustStore {
			trustStore = msiRecordConfirmed(rec, regApps, regErr)
		}
		if trustStore {
			versionStore = rec.Version
		}
	}

	var versionReg string
	if regErr == nil && len(regApps) > 0 {
		cleanPkgName := strings.ToLower(strings.TrimSpace(pkg.Name))
		cleanPkgID := strings.ToLower(strings.TrimSpace(pkg.ID))

		// 1. Direct match on package ID or name
		if v, ok := regApps[cleanPkgID]; ok && v != "" {
			versionReg = v
		} else if v, ok := regApps[cleanPkgName]; ok && v != "" {
			versionReg = v
		} else {
			// 2. Substring match on app display name: registry appName must contain full cleanPkgName, with minimum length >= 4 (S-17)
			if len(cleanPkgName) >= 4 {
				for appName, appVer := range regApps {
					if len(appName) >= 4 && strings.Contains(appName, cleanPkgName) {
						if appVer != "" {
							versionReg = appVer
							break
						}
					}
				}
			}
		}
	}

	if versionStore != "" && versionReg != "" {
		if CompareVersions(versionReg, versionStore) > 0 {
			return versionReg
		}
		return versionStore
	}

	if versionReg != "" {
		return versionReg
	}

	return versionStore
}

// isMSIPackage reports whether a catalog package is installed through MSI.
func isMSIPackage(pkg PackageItem) bool {
	return strings.EqualFold(strings.TrimSpace(pkg.PackageType), "msi")
}

// findInstalledRecord returns a store record with a version, preferring the
// exact package ID and falling back to the case-insensitive package name.
func findInstalledRecord(store *InstalledStore, packageID, name string) (InstalledPackageRecord, bool) {
	if store == nil {
		return InstalledPackageRecord{}, false
	}
	if rec, found := store.GetInstalled(packageID); found && rec.Version != "" {
		return rec, true
	}
	if rec, found := store.GetInstalledByName(name); found && rec.Version != "" {
		return rec, true
	}
	return InstalledPackageRecord{}, false
}

// msiRecordConfirmed reports whether the Windows uninstall registry confirms an
// MSI record. A record with a ProductCode is confirmed only when that product is
// present. A legacy record without a ProductCode cannot prove an installation on
// its own and must match a DisplayName from a successful registry scan.
func msiRecordConfirmed(rec InstalledPackageRecord, regApps map[string]string, regErr error) bool {
	if code := strings.TrimSpace(rec.ProductCode); code != "" {
		present, err := msiProductCodePresent(code)
		return err == nil && present
	}

	if regErr != nil || len(regApps) == 0 {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(rec.Name))
	if name == "" {
		return false
	}
	_, found := regApps[name]
	return found
}
