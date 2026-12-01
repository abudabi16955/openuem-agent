//go:build !windows

package selfservice

// ScanRegistryInstalled is a stub for non-Windows platforms.
func ScanRegistryInstalled() (map[string]string, error) {
	return make(map[string]string), nil
}

// registryScanAuthoritative is false on non-Windows platforms: there is no
// uninstall registry to reconcile MSI records against.
var registryScanAuthoritative = false

var msiProductCodePresent = func(string) (bool, error) {
	return false, nil
}
