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

// uninstalledIdentityIDs resolves every store/queue key that identifies a
// package by its catalog ID and/or display name. Records are keyed by package
// ID, so a name match is resolved to the stored ID first. This keeps generic
// and MSI uninstalls on one cleanup path.
func (s *Service) uninstalledIdentityIDs(packageID, packageName string) []string {
	ids := make([]string, 0, 3)
	seen := make(map[string]struct{}, 3)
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
	if s != nil && s.installedStore != nil && strings.TrimSpace(packageName) != "" {
		if record, found := s.installedStore.GetInstalledByName(packageName); found {
			add(record.PackageID)
		}
	}
	add(packageName)
	return ids
}

// forgetUninstalledIdentity removes the durable installed record and the
// in-memory queue status for a package identified by its catalog ID and/or its
// display name. Active tasks (queued, downloading, installing) are preserved by
// ClearPackageStatus.
func (s *Service) forgetUninstalledIdentity(packageID, packageName string) {
	if s == nil {
		return
	}
	s.forgetInstalledPackage(s.uninstalledIdentityIDs(packageID, packageName)...)
}

// ConfirmSelfServiceUninstalled clears the durable record and queue status of a
// package removed through the generic (non-MSI) path, but only after an
// endpoint rescan proves the package is gone. Generic uninstall helpers can
// return a nil error while the package is still installed (for example winget
// 0x8A150014 "cannot be uninstalled"), so the uninstall exit status alone is not
// proof of removal. When the rescan is unavailable, empty, or still lists the
// package, local state is kept so the portal keeps reporting it as installed
// and the operator can retry. Active tasks are never cleared. Packages the
// module does not track are reported as unchanged so generic uninstalls keep
// their previous behavior.
func (s *Service) ConfirmSelfServiceUninstalled(packageID, packageName string) (bool, error) {
	if s == nil {
		return false, nil
	}

	// Generic uninstalls are also used for packages the self-service module does
	// not track. With no stale record or status to protect, leave the deploy
	// result and local state untouched.
	if !s.hasUninstalledState(packageID, packageName) {
		return false, nil
	}

	if !registryScanAuthoritative {
		return false, fmt.Errorf("cannot confirm package removal: endpoint installation scan is not available on this platform")
	}

	installed, err := scanRegistryInstalled()
	if err != nil {
		return false, fmt.Errorf("cannot confirm package removal: endpoint rescan failed: %w", err)
	}
	if len(installed) == 0 {
		return false, fmt.Errorf("cannot confirm package removal: endpoint rescan returned no installed packages")
	}
	if installedAppsContain(installed, packageID, packageName) {
		label := strings.TrimSpace(packageName)
		if label == "" {
			label = strings.TrimSpace(packageID)
		}
		return false, fmt.Errorf("package %q is still installed after the uninstall command", label)
	}

	s.forgetUninstalledIdentity(packageID, packageName)
	return true, nil
}

// hasUninstalledState reports whether the module still holds a durable record
// or in-memory status for the package, i.e. whether a stale "installed" state
// could be reported after a generic uninstall.
func (s *Service) hasUninstalledState(packageID, packageName string) bool {
	if s == nil {
		return false
	}
	for _, id := range s.uninstalledIdentityIDs(packageID, packageName) {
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

// installedAppsContain reports whether a fresh registry scan still lists the
// package. Scan keys are lower-cased uninstall subkey names and DisplayNames, so
// both the catalog ID and display name are matched. The substring rule mirrors
// DetectInstalledVersion for display names that carry a version suffix; a match
// only keeps local state (the safe direction) rather than clearing it.
func installedAppsContain(installed map[string]string, packageID, packageName string) bool {
	id := strings.ToLower(strings.TrimSpace(packageID))
	name := strings.ToLower(strings.TrimSpace(packageName))

	if id != "" {
		if _, ok := installed[id]; ok {
			return true
		}
	}
	if name == "" {
		return false
	}
	if _, ok := installed[name]; ok {
		return true
	}
	if len(name) >= 4 {
		for appName := range installed {
			if len(appName) >= 4 && strings.Contains(appName, name) {
				return true
			}
		}
	}
	return false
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
