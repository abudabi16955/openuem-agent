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

// RegistryScanResult is the outcome of an uninstall-registry scan. Apps maps
// normalized uninstall subkey names and DisplayNames (lower-cased) to their
// DisplayVersion; the value may be empty when an entry publishes no version.
// Complete is true only when every required hive was enumerated without a
// significant error. Errors keeps the per-hive failures for diagnostics.
type RegistryScanResult struct {
	Apps     map[string]string
	Complete bool
	Errors   []error
}

// scanRegistryInstalledDetailed is the scanner used by removal confirmation. It
// reports coverage, unlike the version-detection wrapper that treats a partial
// scan as best effort.
var scanRegistryInstalledDetailed = ScanRegistryInstalledDetailed

// InstalledPackageRecord stores metadata about an installed package.
type InstalledPackageRecord struct {
	PackageID   string `json:"package_id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	PackageType string `json:"package_type,omitempty"`
	ProductCode string `json:"product_code,omitempty"`
	// ARPKeys records the normalized uninstall-registry keys that identified this
	// package after a successful install. It is the evidence that makes absence
	// from a later complete registry scan a valid removal proof for package types
	// without an MSI ProductCode (exe, zip, winget). Empty means the package was
	// never observed in the uninstall registry, so removal cannot be confirmed
	// from the registry alone.
	ARPKeys []string `json:"arp_keys,omitempty"`
	// WingetID is the catalog source (for example Notepad++.Notepad++) that
	// winget must target when uninstalling this record. The catalog ID stays the
	// deployment row key; it is not a valid winget package identifier.
	WingetID    string    `json:"winget_id,omitempty"`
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
		// Keep the unreadable file instead of silently discarding it. The next
		// Save writes a fresh map, so the original bytes must survive in a
		// quarantine file for manual recovery.
		if quarantineErr := s.quarantineCorruptLocked(); quarantineErr != nil {
			return fmt.Errorf("failed to unmarshal installed packages: %w (quarantine failed: %v)", err, quarantineErr)
		}
		return fmt.Errorf("failed to unmarshal installed packages: %w", err)
	}

	s.records = recs
	return nil
}

// quarantineCorruptLocked renames an unreadable store file out of the way so a
// later Save cannot overwrite the only copy. The suffix keeps the original
// bytes recoverable. The caller must hold s.mu.
func (s *InstalledStore) quarantineCorruptLocked() error {
	target := fmt.Sprintf("%s.corrupt-%s", s.filePath, time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.Rename(s.filePath, target); err != nil {
		return err
	}
	log.Printf("[WARN]: quarantined unreadable installed packages store as %s", target)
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
	return s.RecordInstalledWithEvidence(pkg, productCode, nil)
}

// RecordInstalledWithEvidence records an installed package together with the
// MSI ProductCode and the uninstall-registry keys observed after installation.
func (s *InstalledStore) RecordInstalledWithEvidence(pkg PackageItem, productCode string, arpKeys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	cleanKeys := make([]string, 0, len(arpKeys))
	seen := make(map[string]struct{}, len(arpKeys))
	for _, key := range arpKeys {
		key = normalizeRegistryKey(key)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		cleanKeys = append(cleanKeys, key)
	}

	s.records[pkg.ID] = InstalledPackageRecord{
		PackageID:   pkg.ID,
		Name:        pkg.Name,
		Version:     pkg.Version,
		PackageType: pkg.PackageType,
		ProductCode: strings.TrimSpace(productCode),
		ARPKeys:     cleanKeys,
		WingetID:    wingetRecordID(pkg),
		InstalledAt: time.Now(),
	}

	return s.saveLocked()
}

// wingetRecordID keeps the winget package identifier needed by a later uninstall.
// A catalog UUID is not a winget identifier, so only the catalog source is
// stored, and only for winget packages.
func wingetRecordID(pkg PackageItem) string {
	if !strings.EqualFold(strings.TrimSpace(pkg.PackageType), "winget") {
		return ""
	}
	return strings.TrimSpace(wingetTargetID(pkg))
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

// normalizeRegistryKey returns the comparable form used for uninstall-registry
// map keys: trimmed and lower-cased. Unicode case folding is handled by ToLower.
func normalizeRegistryKey(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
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

// getInstalledByNameUnique returns the only record matching a package name
// (case-insensitive) and how many records matched. Callers that delete state must
// not use an arbitrary match: when several installed packages share a display
// name the result is ambiguous and cleanup must fail closed.
func (s *InstalledStore) getInstalledByNameUnique(name string) (InstalledPackageRecord, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	clean := strings.ToLower(strings.TrimSpace(name))
	if clean == "" {
		return InstalledPackageRecord{}, 0
	}

	var match InstalledPackageRecord
	count := 0
	for _, rec := range s.records {
		if strings.ToLower(strings.TrimSpace(rec.Name)) == clean {
			count++
			match = rec
		}
	}
	if count == 1 {
		return match, 1
	}
	return InstalledPackageRecord{}, count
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

// arpEvidenceKeys returns the normalized uninstall-registry keys that identify
// pkg after a successful install. These keys are persisted in the installed
// record so a later uninstall can prove that the package was visible in the
// uninstall registry: only then does absence from a complete scan mean removal.
// It returns nil when the platform or a partial scan cannot provide that proof,
// which makes the later automatic cleanup fail closed instead of guessing.
func arpEvidenceKeys(pkg PackageItem) []string {
	if !registryScanAuthoritative {
		return nil
	}
	scan, err := scanRegistryInstalledDetailed()
	if err != nil || !scan.Complete {
		return nil
	}
	return matchRegistryKeys(scan.Apps, pkg.ID, pkg.Name)
}

// matchRegistryKeys returns the keys in apps that identify a package by its
// catalog ID or display name. Exact matches are preferred; a display name also
// matches when the registry name has a version/architecture suffix. Matching is
// anchored to the start of the registry name, so package "Code" does not match
// an unrelated "Visual Studio Code" entry, and it is case-insensitive/unicode
// aware through normalizeRegistryKey.
func matchRegistryKeys(apps map[string]string, packageID, packageName string) []string {
	candidates := []string{packageID, packageName}
	seen := make(map[string]struct{})
	result := make([]string, 0, 2)

	add := func(key string) {
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		result = append(result, key)
	}

	for _, candidate := range candidates {
		key := normalizeRegistryKey(candidate)
		if key == "" {
			continue
		}
		if _, ok := apps[key]; ok {
			add(key)
		}
	}

	// Display names may carry a version/architecture suffix; IDs must match
	// exactly so a short catalog ID cannot prefix-match an unrelated subkey.
	name := normalizeRegistryKey(packageName)
	if name != "" {
		for appKey := range apps {
			if anchoredDisplayNameMatch(appKey, name) {
				add(appKey)
			}
		}
	}
	return result
}

// anchoredDisplayNameMatch reports whether a registry display name refers to a
// package with the given name. The package name must be the whole display name
// or a leading token followed by a separator, so "7-Zip" matches
// "7-zip 23.01 (x64 edition)" but "Code" does not match "Visual Studio Code".
func anchoredDisplayNameMatch(display, name string) bool {
	if display == "" || name == "" {
		return false
	}
	if display == name {
		return true
	}
	if !strings.HasPrefix(display, name) {
		return false
	}
	rest := display[len(name):]
	if rest == "" {
		return true
	}
	switch rest[0] {
	case ' ', '\t', '(', '[', '{', '-', '_', '/', '\\', ':':
		return true
	case 'v':
		// A "v" prefix is only a version marker when a digit follows it, so
		// "App" does not match an unrelated "AppViewer".
		return len(rest) > 1 && rest[1] >= '0' && rest[1] <= '9'
	}
	return false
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
