//go:build windows

package selfservice

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	regUninstallKey   = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`
	regUninstallKey32 = `SOFTWARE\Wow6432Node\Microsoft\Windows\CurrentVersion\Uninstall`
	regProfileListKey = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList`
)

// ScanRegistryInstalled scans Windows Uninstall registry keys (HKLM, HKCU, and Wow6432Node)
// returning a map of normalized application names / subkey names to their DisplayVersion.
// It is the best-effort view used for version detection and reports an error when a
// required hive could not be read.
func ScanRegistryInstalled() (map[string]string, error) {
	result, err := ScanRegistryInstalledDetailed()
	if err != nil {
		return result.Apps, err
	}
	if !result.Complete {
		return result.Apps, fmt.Errorf("incomplete uninstall registry scan: %v", result.Errors)
	}
	return result.Apps, nil
}

// ScanRegistryInstalledDetailed scans every required uninstall hive and reports
// whether the scan is complete. Confirming that a package is gone is only valid
// when Complete is true: a missing hive is a limited view, not proof of absence.
func ScanRegistryInstalledDetailed() (RegistryScanResult, error) {
	result := RegistryScanResult{Apps: make(map[string]string)}

	hives := []uninstallRegistryHive{
		{root: registry.LOCAL_MACHINE, path: regUninstallKey},
		{root: registry.LOCAL_MACHINE, path: regUninstallKey32},
		{root: registry.CURRENT_USER, path: regUninstallKey},
		{root: registry.CURRENT_USER, path: regUninstallKey32},
	}

	sids, err := getUserSIDsFromProfileList()
	if err != nil {
		result.Errors = append(result.Errors, fmt.Errorf("could not enumerate user profiles: %w", err))
	} else {
		for _, sid := range sids {
			hives = append(hives,
				uninstallRegistryHive{root: registry.USERS, path: fmt.Sprintf(`%s\%s`, sid, regUninstallKey)},
				uninstallRegistryHive{root: registry.USERS, path: fmt.Sprintf(`%s\%s`, sid, regUninstallKey32)},
			)
		}
	}

	for _, hive := range hives {
		if err := scanUninstallHive(result.Apps, hive.root, hive.path); err != nil {
			if isRegistryKeyAbsent(err) {
				continue
			}
			result.Errors = append(result.Errors, fmt.Errorf("%s: %w", hive.path, err))
		}
	}

	result.Complete = len(result.Errors) == 0
	return result, nil
}

func scanUninstallHive(results map[string]string, hive registry.Key, basePath string) error {
	k, err := registry.OpenKey(hive, basePath, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return err
	}
	defer k.Close()

	subKeyNames, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return err
	}

	for _, name := range subKeyNames {
		sk, err := registry.OpenKey(hive, fmt.Sprintf(`%s\%s`, basePath, name), registry.QUERY_VALUE)
		if err != nil {
			// An entry that disappeared between enumeration and open is a normal
			// race; any other failure means the view of this hive is incomplete.
			if isRegistryKeyAbsent(err) {
				continue
			}
			return fmt.Errorf("could not read uninstall entry %s: %w", name, err)
		}

		dispName, _, errName := sk.GetStringValue("DisplayName")
		dispVer, _, errVer := sk.GetStringValue("DisplayVersion")
		sk.Close()

		// Presence matters even when DisplayVersion is missing: a product without
		// a version must still be visible so absence is not declared falsely.
		ver := ""
		if errVer == nil {
			ver = strings.TrimSpace(dispVer)
		}

		// Record by subkey name (often GUID or Package ID)
		cleanKey := normalizeRegistryKey(name)
		if cleanKey != "" {
			if _, exists := results[cleanKey]; !exists {
				results[cleanKey] = ver
			}
		}

		// Record by DisplayName
		if errName == nil {
			cleanName := normalizeRegistryKey(dispName)
			if cleanName != "" {
				if _, exists := results[cleanName]; !exists {
					results[cleanName] = ver
				}
			}
		}
	}

	return nil
}

// getUserSIDsFromProfileList returns real user SIDs from ProfileList. It reports
// an error when the list cannot be read, because that leaves user hives unseen.
func getUserSIDsFromProfileList() ([]string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, regProfileListKey, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil, err
	}
	defer k.Close()

	names, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return nil, err
	}

	var userSIDs []string
	for _, name := range names {
		// Filter out standard built-in service accounts (S-1-5-18, 19, 20) and keep real user SIDs
		if strings.HasPrefix(name, "S-1-5-21-") && !strings.HasSuffix(name, "_Classes") {
			userSIDs = append(userSIDs, name)
		}
	}
	return userSIDs, nil
}

func isRegistryKeyAbsent(err error) bool {
	return errors.Is(err, registry.ErrNotExist) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND)
}

// registryScanAuthoritative is true on Windows: a missing uninstall registry
// entry means the MSI product is not installed.
var registryScanAuthoritative = true

// msiProductCodePresent reports whether the Windows uninstall registry still
// contains an entry for an MSI ProductCode. It enumerates the subkeys instead
// of relying on DisplayVersion so products that do not publish a version are
// not treated as missing.
var msiProductCodePresent = productCodeInRegistry

func productCodeInRegistry(productCode string) (bool, error) {
	target := normalizeProductCode(productCode)
	if target == "" {
		return false, nil
	}

	hives := []uninstallRegistryHive{
		{root: registry.LOCAL_MACHINE, path: regUninstallKey},
		{root: registry.LOCAL_MACHINE, path: regUninstallKey32},
		{root: registry.CURRENT_USER, path: regUninstallKey},
		{root: registry.CURRENT_USER, path: regUninstallKey32},
	}
	sids, err := getUserSIDsFromProfileList()
	if err != nil {
		return false, fmt.Errorf("could not enumerate user profiles: %w", err)
	}
	for _, sid := range sids {
		hives = append(hives,
			uninstallRegistryHive{root: registry.USERS, path: fmt.Sprintf(`%s\%s`, sid, regUninstallKey)},
			uninstallRegistryHive{root: registry.USERS, path: fmt.Sprintf(`%s\%s`, sid, regUninstallKey32)},
		)
	}

	opened := false
	var scanErrs []error
	for _, hive := range hives {
		k, err := registry.OpenKey(hive.root, hive.path, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			if !isRegistryKeyAbsent(err) {
				scanErrs = append(scanErrs, fmt.Errorf("%s: %w", hive.path, err))
			}
			continue
		}
		opened = true
		names, err := k.ReadSubKeyNames(-1)
		k.Close()
		if err != nil {
			scanErrs = append(scanErrs, fmt.Errorf("%s: %w", hive.path, err))
			continue
		}
		for _, name := range names {
			if normalizeProductCode(name) == target {
				return true, nil
			}
		}
	}

	if len(scanErrs) > 0 {
		return false, fmt.Errorf("incomplete uninstall registry scan: %v", scanErrs)
	}
	if !opened {
		return false, fmt.Errorf("could not open any uninstall registry hive")
	}
	return false, nil
}

type uninstallRegistryHive struct {
	root registry.Key
	path string
}
