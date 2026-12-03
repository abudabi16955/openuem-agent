package selfservice

import (
	"fmt"
	"log"
	"strings"
)

// forgetInstalledPackage removes the durable installed record and invalidates
// the in-memory installation status for the given package IDs. After a
// self-service uninstall both sources must stop reporting the package as
// installed: the installed store is the durable state used by the catalog, and
// the queue status is served by /api/status to the portal.
func (s *Service) forgetInstalledPackage(packageIDs ...string) {
	if s == nil {
		return
	}

	for _, raw := range packageIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}

		if s.installedStore != nil {
			if err := s.installedStore.RemoveInstalled(id); err != nil {
				log.Printf("[WARN]: could not remove installed record for %s: %v", id, err)
			}
		}

		if s.queue != nil {
			s.queue.ClearPackageStatus(id)
		}
	}
}

// resolvedInstalledRecord is the durable record a console uninstall request maps
// to. ambiguous is true when the request supplied only a display name that is
// shared by several records; a deletion must never guess in that case.
type resolvedInstalledRecord struct {
	record      InstalledPackageRecord
	found       bool
	ambiguous   bool
	nameMatches int
}

// WingetUninstallTarget resolves the winget package identifier for a
// self-service winget record. The caller-supplied package ID is the catalog
// UUID used as the deployment row key, which winget cannot remove. The live
// catalog source is preferred; the installed record keeps a copy so an
// uninstall still works when the catalog entry is gone.
func (s *Service) WingetUninstallTarget(packageID, packageName string) (string, bool) {
	if s == nil {
		return "", false
	}

	resolved := s.resolveInstalledRecord(packageID, packageName)

	if s.catalogMgr != nil {
		for _, id := range []string{strings.TrimSpace(packageID), resolved.record.PackageID} {
			if id == "" {
				continue
			}
			pkg, ok := s.catalogMgr.FindPackage(id)
			if !ok || !strings.EqualFold(strings.TrimSpace(pkg.PackageType), "winget") {
				continue
			}
			if target := strings.TrimSpace(wingetTargetID(*pkg)); target != "" {
				return target, true
			}
		}
	}

	if resolved.found {
		if target := strings.TrimSpace(resolved.record.WingetID); target != "" {
			return target, true
		}
	}

	return "", false
}

// resolveInstalledRecord resolves an uninstall request to a stored record. The
// caller-supplied catalog ID is authoritative: when a record exists for it, the
// display name is not consulted at all. A name is used only when it matches
// exactly one record; multiple matches are reported as ambiguous (fail closed).
func (s *Service) resolveInstalledRecord(packageID, packageName string) resolvedInstalledRecord {
	if s == nil || s.installedStore == nil {
		return resolvedInstalledRecord{}
	}

	if id := strings.TrimSpace(packageID); id != "" {
		if record, found := s.installedStore.GetInstalled(id); found {
			return resolvedInstalledRecord{record: record, found: true}
		}
	}

	name := strings.TrimSpace(packageName)
	if name == "" {
		return resolvedInstalledRecord{}
	}
	record, matches := s.installedStore.getInstalledByNameUnique(name)
	switch {
	case matches == 1:
		return resolvedInstalledRecord{record: record, found: true, nameMatches: 1}
	case matches > 1:
		return resolvedInstalledRecord{ambiguous: true, nameMatches: matches}
	default:
		return resolvedInstalledRecord{}
	}
}

// uninstalledStateIDs returns the exact store/queue keys an uninstall request may
// clear. The caller-supplied catalog ID is safe by definition and a resolved
// record contributes only its own ID; a display name is never used as a key, so
// a same-named unrelated package can never be cleared.
func uninstalledStateIDs(packageID string, resolved resolvedInstalledRecord) []string {
	ids := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if _, ok := seen[value]; ok {
			return
		}
		seen[value] = struct{}{}
		ids = append(ids, value)
	}

	add(packageID)
	if resolved.found {
		add(resolved.record.PackageID)
	}
	return ids
}

// lockState serializes removal confirmation with install completion. The queue
// worker takes the same lock before it records a package and publishes the
// installed status, closing the scan/cleanup window where a concurrent install
// could be erased.
func (s *Service) lockState() func() {
	if s != nil && s.queue != nil {
		s.queue.stateMu.Lock()
		return s.queue.stateMu.Unlock
	}
	return func() {}
}

// ConfirmSelfServiceUninstalled clears the durable record and queue status of a
// package removed through the generic (non-MSI) path, but only after an
// endpoint rescan proves the package is gone. Generic uninstall helpers can
// return a nil error while the package is still installed (for example winget
// 0x8A150014 "cannot be uninstalled"), so the uninstall exit status alone is not
// proof of removal.
//
// Absence is only accepted when the scan covered every required registry hive
// and the stored record carries evidence that the package was visible in that
// registry (uninstall-registry identity) or has an MSI ProductCode. Portable
// zip/exe/winget payloads that never wrote an uninstall entry fail closed
// instead of being reported as removed. Active tasks are never cleared.
func (s *Service) ConfirmSelfServiceUninstalled(packageID, packageName string) (bool, error) {
	if s == nil {
		return false, nil
	}

	unlock := s.lockState()
	defer unlock()

	resolved := s.resolveInstalledRecord(packageID, packageName)
	if resolved.ambiguous {
		return false, fmt.Errorf("cannot confirm package removal: %d installed records share the display name %q", resolved.nameMatches, strings.TrimSpace(packageName))
	}

	ids := uninstalledStateIDs(packageID, resolved)
	// Generic uninstalls are also used for packages the self-service module does
	// not track. With no stale record or status to protect, leave the deploy
	// result and local state untouched.
	if !s.hasStateForIDs(ids) {
		return false, nil
	}

	if !registryScanAuthoritative {
		return false, fmt.Errorf("cannot confirm package removal: endpoint installation scan is not available on this platform")
	}

	scan, err := scanRegistryInstalledDetailed()
	if err != nil {
		return false, fmt.Errorf("cannot confirm package removal: endpoint rescan failed: %w", err)
	}
	if !scan.Complete {
		return false, fmt.Errorf("cannot confirm package removal: endpoint rescan was incomplete: %s", summarizeScanErrors(scan.Errors))
	}
	if len(scan.Apps) == 0 {
		return false, fmt.Errorf("cannot confirm package removal: endpoint rescan returned no installed packages")
	}

	label := uninstallTargetLabel(packageID, packageName, resolved)
	if present, match := registryListsPackage(scan.Apps, resolved, packageID, packageName); present {
		return false, fmt.Errorf("package %q is still installed after the uninstall command (registry entry %q)", label, match)
	}

	// A recorded MSI ProductCode is unambiguous removal evidence.
	if resolved.found {
		if code := strings.TrimSpace(resolved.record.ProductCode); code != "" {
			present, checkErr := msiProductCodePresent(code)
			if checkErr != nil {
				return false, fmt.Errorf("cannot confirm package removal: MSI product check failed: %w", checkErr)
			}
			if present {
				return false, fmt.Errorf("package %q is still installed after the uninstall command (MSI product %s is present)", label, code)
			}
			s.forgetInstalledPackage(ids...)
			return true, nil
		}
	}

	// Non-MSI absence is only proof when the record captured the uninstall
	// registry keys that identified the package after install. Without that
	// evidence (legacy records, portable payloads with no ARP entry) the state
	// stays and the caller reports a failure.
	if !resolved.found || len(resolved.record.ARPKeys) == 0 {
		return false, fmt.Errorf("cannot confirm package removal of %q: no verifiable installation evidence (uninstall registry identity or MSI ProductCode) is recorded; reinstall the package with this agent version", label)
	}

	s.forgetInstalledPackage(ids...)
	return true, nil
}

// hasStateForIDs reports whether the module still holds a durable record or
// in-memory status for any of the exact keys, i.e. whether a stale "installed"
// state could be reported after a generic uninstall.
func (s *Service) hasStateForIDs(ids []string) bool {
	for _, id := range ids {
		if s.queue != nil && s.queue.GetStatusByPackageID(id) != StatusAvailable {
			return true
		}
		if s.installedStore != nil {
			if _, found := s.installedStore.GetInstalled(id); found {
				return true
			}
		}
	}
	return false
}

func uninstallTargetLabel(packageID, packageName string, resolved resolvedInstalledRecord) string {
	if label := strings.TrimSpace(packageName); label != "" {
		return label
	}
	if resolved.found {
		if label := strings.TrimSpace(resolved.record.Name); label != "" {
			return label
		}
	}
	return strings.TrimSpace(packageID)
}

func summarizeScanErrors(errs []error) string {
	parts := make([]string, 0, len(errs))
	for _, err := range errs {
		if err != nil {
			parts = append(parts, err.Error())
		}
	}
	if len(parts) == 0 {
		return "unknown coverage gap"
	}
	return strings.Join(parts, "; ")
}

// registryListsPackage reports whether a fresh complete scan still lists the
// package, and the matching registry key for diagnostics. Exact normalized
// matches are checked first, then the captured ARP evidence, then an anchored
// display-name prefix. Substring matching is deliberately not used: package
// "Code" must not match an unrelated "Visual Studio Code" entry.
func registryListsPackage(apps map[string]string, resolved resolvedInstalledRecord, packageID, packageName string) (bool, string) {
	if resolved.found {
		for _, key := range resolved.record.ARPKeys {
			normalized := normalizeRegistryKey(key)
			if _, ok := apps[normalized]; ok {
				return true, key
			}
		}
	}

	candidates := []string{packageID, packageName}
	if resolved.found {
		candidates = append(candidates, resolved.record.PackageID, resolved.record.Name)
	}
	for _, candidate := range candidates {
		key := normalizeRegistryKey(candidate)
		if key == "" {
			continue
		}
		if _, ok := apps[key]; ok {
			return true, key
		}
	}

	names := []string{packageName}
	if resolved.found {
		names = append(names, resolved.record.Name)
	}
	for _, name := range names {
		normalized := normalizeRegistryKey(name)
		if normalized == "" {
			continue
		}
		for appKey := range apps {
			if anchoredDisplayNameMatch(appKey, normalized) {
				return true, appKey
			}
		}
	}
	return false, ""
}

// buildMSIUninstallArgs builds the msiexec arguments for a ProductCode based
// uninstall. Self-service MSI packages are installed directly with msiexec and
// are unknown to winget, so winget must not be used to remove them.
func buildMSIUninstallArgs(productCode string) []string {
	return []string{"/x", productCode, "/quiet", "/norestart"}
}

type msiUninstallTarget struct {
	PackageID   string
	ProductCode string
}

// resolveSelfServiceMSIUninstall decides whether a console uninstall request
// belongs to a self-service MSI package and which ProductCode must be passed to
// msiexec /x. Non MSI packages are reported as not handled so the caller keeps
// its existing uninstall path.
func resolveSelfServiceMSIUninstall(packageID, catalogType string, record InstalledPackageRecord, recordFound bool, cachedProductCode func() string) (msiUninstallTarget, bool, error) {
	pkgType := strings.ToLower(strings.TrimSpace(catalogType))
	if pkgType == "" && recordFound {
		pkgType = strings.ToLower(strings.TrimSpace(record.PackageType))
	}

	if pkgType != "msi" {
		if pkgType != "" {
			return msiUninstallTarget{}, false, nil
		}
		// Older records have no package type. They are treated as MSI only when
		// the record or the cached MSI file proves it.
		if !recordFound {
			return msiUninstallTarget{}, false, nil
		}
		if strings.TrimSpace(record.ProductCode) == "" && (cachedProductCode == nil || cachedProductCode() == "") {
			return msiUninstallTarget{}, false, nil
		}
	}

	productCode := strings.TrimSpace(record.ProductCode)
	if productCode == "" && cachedProductCode != nil {
		productCode = strings.TrimSpace(cachedProductCode())
	}
	recordID := strings.TrimSpace(record.PackageID)
	if recordID == "" {
		recordID = packageID
	}
	if productCode == "" {
		return msiUninstallTarget{}, true, fmt.Errorf("cannot determine the MSI ProductCode for package %s; reinstall the package with this agent version", recordID)
	}
	return msiUninstallTarget{PackageID: recordID, ProductCode: productCode}, true, nil
}
