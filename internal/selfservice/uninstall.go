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
