//go:build !windows

package selfservice

// ScanRegistryInstalled is a stub for non-Windows platforms.
func ScanRegistryInstalled() (map[string]string, error) {
	return make(map[string]string), nil
}

// ScanRegistryInstalledDetailed reports that no uninstall registry is available
// and therefore no absence proof can be produced on this platform.
func ScanRegistryInstalledDetailed() (RegistryScanResult, error) {
	return RegistryScanResult{Apps: make(map[string]string), Complete: false}, nil
}

// registryScanAuthoritative is false on non-Windows platforms: there is no
// uninstall registry to reconcile MSI records against.
var registryScanAuthoritative = false

var msiProductCodePresent = func(string) (bool, error) {
	return false, nil
}
