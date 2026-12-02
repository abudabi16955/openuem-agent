//go:build windows

package selfservice

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// UninstallSelfServiceMSI removes a self-service MSI package with
// msiexec /x <ProductCode>. It returns handled=false for packages that are not
// a self-service MSI, so the caller keeps its generic uninstall path.
func (s *Service) UninstallSelfServiceMSI(packageID, packageName string) (stdout, stderr string, handled bool, err error) {
	if s == nil || s.installedStore == nil || s.catalogMgr == nil {
		return "", "", false, nil
	}

	// Resolve the durable record strictly: exact catalog ID first, and a display
	// name only when it matches exactly one record. An ambiguous name must not
	// select an arbitrary record; fall back to the catalog type/cached MSI code.
	resolved := s.resolveInstalledRecord(packageID, packageName)
	record := resolved.record
	found := resolved.found

	catalogType := ""
	if pkg, ok := s.catalogMgr.FindPackage(packageID); ok {
		catalogType = pkg.PackageType
	}

	cachedPath := ""
	if s.downloader != nil && s.downloader.cacheDir != "" {
		cachedPath = filepath.Join(s.downloader.cacheDir, packageID, packageID+".msi")
	}
	cachedProductCode := func() string {
		if cachedPath == "" {
			return ""
		}
		if _, statErr := os.Stat(cachedPath); statErr != nil {
			return ""
		}
		return MSIProductCode(cachedPath)
	}

	target, handled, err := resolveSelfServiceMSIUninstall(packageID, catalogType, record, found, cachedProductCode)
	if !handled || err != nil {
		return "", "", handled, err
	}

	log.Printf("[INFO]: uninstalling self-service MSI package %s with msiexec /x %s", target.PackageID, target.ProductCode)
	output, exitCode, execErr := runMSIUninstall(target.ProductCode)
	if execErr != nil {
		return output, output, true, execErr
	}
	if exitCode == 3010 {
		log.Printf("[INFO]: self-service MSI package %s uninstalled and requires a restart", target.PackageID)
	}

	// Clear only the exact identities this request resolved to: the
	// caller-supplied catalog ID and the resolved record ID. Never the display
	// name, which may be shared by an unrelated package.
	s.forgetInstalledPackage(uninstalledStateIDs(packageID, resolved)...)
	return output, "", true, nil
}

func runMSIUninstall(productCode string) (string, int, error) {
	cmd := exec.Command("msiexec.exe", buildMSIUninstallArgs(productCode)...)
	output, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err == nil {
		return text, 0, nil
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.ExitCode() == 3010 {
			return text, 3010, nil
		}
		return text, exitErr.ExitCode(), fmt.Errorf("msiexec /x failed with exit code %d: %s", exitErr.ExitCode(), text)
	}
	return text, -1, fmt.Errorf("could not run msiexec /x: %w", err)
}
