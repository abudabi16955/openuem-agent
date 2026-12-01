//go:build windows

package dsc

import (
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	modmsi                     = windows.NewLazySystemDLL("msi.dll")
	procMsiOpenPackageExW      = modmsi.NewProc("MsiOpenPackageExW")
	procMsiOpenPackageW        = modmsi.NewProc("MsiOpenPackageW")
	procMsiGetProductPropertyW = modmsi.NewProc("MsiGetProductPropertyW")
	procMsiCloseHandle         = modmsi.NewProc("MsiCloseHandle")
	procMsiQueryProductStateW  = modmsi.NewProc("MsiQueryProductStateW")
	procMsiGetProductInfoW     = modmsi.NewProc("MsiGetProductInfoW")
)

const (
	msiOpenPackageIgnoreMachineState = 1

	installStateDefault = 5
	installStateLocal   = 4
	installStateSource  = 3
	installStateAbsent  = 2
	installStateUnknown = -1

	regUninstallKey   = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`
	regUninstallKey32 = `SOFTWARE\Wow6432Node\Microsoft\Windows\CurrentVersion\Uninstall`
)

// GetMSIPackageInfo inspects an MSI file on disk using msi.dll to extract its
// ProductCode, ProductVersion, and ProductName.
func GetMSIPackageInfo(path string) (productCode string, version string, productName string, err error) {
	if path == "" {
		return "", "", "", errors.New("msi path cannot be empty")
	}

	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid path string: %w", err)
	}

	var hProduct uintptr
	// Try MsiOpenPackageExW with MSIOPENPACKAGEFLAGS_IGNOREMACHINESTATE (1)
	r1, _, _ := procMsiOpenPackageExW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(msiOpenPackageIgnoreMachineState),
		uintptr(unsafe.Pointer(&hProduct)),
	)
	if r1 != 0 {
		// Fallback to MsiOpenPackageW
		r1, _, _ = procMsiOpenPackageW.Call(
			uintptr(unsafe.Pointer(pathPtr)),
			uintptr(unsafe.Pointer(&hProduct)),
		)
		if r1 != 0 {
			return "", "", "", fmt.Errorf("MsiOpenPackage failed with error code %d", r1)
		}
	}
	defer procMsiCloseHandle.Call(hProduct)

	productCode, _ = getProductProperty(hProduct, "ProductCode")
	version, _ = getProductProperty(hProduct, "ProductVersion")
	productName, _ = getProductProperty(hProduct, "ProductName")

	return strings.TrimSpace(productCode), strings.TrimSpace(version), strings.TrimSpace(productName), nil
}

func getProductProperty(hProduct uintptr, propName string) (string, error) {
	propPtr, err := windows.UTF16PtrFromString(propName)
	if err != nil {
		return "", err
	}

	var bufSize uint32 = 256
	buf := make([]uint16, bufSize)
	r1, _, _ := procMsiGetProductPropertyW.Call(
		hProduct,
		uintptr(unsafe.Pointer(propPtr)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&bufSize)),
	)
	if r1 == 234 { // ERROR_MORE_DATA
		buf = make([]uint16, bufSize+1)
		r1, _, _ = procMsiGetProductPropertyW.Call(
			hProduct,
			uintptr(unsafe.Pointer(propPtr)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(unsafe.Pointer(&bufSize)),
		)
	}
	if r1 != 0 {
		return "", fmt.Errorf("MsiGetProductProperty %s failed with code %d", propName, r1)
	}
	return windows.UTF16ToString(buf[:bufSize]), nil
}

// IsMSIProductInstalled checks Windows Installer (via msi.dll) and registry
// to verify whether a product with productCode is currently installed, and returns its installed version.
func IsMSIProductInstalled(productCode string) (bool, string, error) {
	cleanCode := strings.TrimSpace(productCode)
	if cleanCode == "" {
		return false, "", errors.New("productCode cannot be empty")
	}

	codePtr, err := windows.UTF16PtrFromString(cleanCode)
	if err != nil {
		return false, "", err
	}

	// 1. Query MsiQueryProductStateW
	state, _, _ := procMsiQueryProductStateW.Call(uintptr(unsafe.Pointer(codePtr)))
	intState := int32(state)
	isInstalled := (intState == installStateDefault || intState == installStateLocal || intState == installStateSource)

	var installedVersion string
	// 2. Query MsiGetProductInfoW for VersionString (INSTALLPROPERTY_VERSIONSTRING)
	propPtr, _ := windows.UTF16PtrFromString("VersionString")
	var bufSize uint32 = 128
	buf := make([]uint16, bufSize)
	r1, _, _ := procMsiGetProductInfoW.Call(
		uintptr(unsafe.Pointer(codePtr)),
		uintptr(unsafe.Pointer(propPtr)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&bufSize)),
	)
	if r1 == 0 {
		installedVersion = windows.UTF16ToString(buf[:bufSize])
		isInstalled = true
	}

	// 3. Fallback to Windows Uninstall registry keys (HKLM and HKCU, 64-bit and 32-bit)
	if !isInstalled {
		regInstalled, regVer := checkUninstallRegistry(cleanCode)
		if regInstalled {
			isInstalled = true
			if installedVersion == "" {
				installedVersion = regVer
			}
		}
	}

	return isInstalled, strings.TrimSpace(installedVersion), nil
}

func checkUninstallRegistry(productCode string) (bool, string) {
	// Standardize GUID: ensure it has uppercase and curly braces if it's a GUID
	variants := []string{productCode}
	trimmed := strings.Trim(productCode, "{}")
	if len(trimmed) == 36 {
		variants = append(variants, "{"+strings.ToUpper(trimmed)+"}", "{"+strings.ToLower(trimmed)+"}", strings.ToUpper(trimmed), strings.ToLower(trimmed))
	}

	hives := []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER}
	basePaths := []string{regUninstallKey, regUninstallKey32}

	for _, hive := range hives {
		for _, base := range basePaths {
			for _, variant := range variants {
				subKey := fmt.Sprintf(`%s\%s`, base, variant)
				k, err := registry.OpenKey(hive, subKey, registry.QUERY_VALUE)
				if err == nil {
					ver, _, _ := k.GetStringValue("DisplayVersion")
					k.Close()
					return true, strings.TrimSpace(ver)
				}
			}
		}
	}
	return false, ""
}

var (
	GetMSIPackageInfoFunc     = GetMSIPackageInfo
	IsMSIProductInstalledFunc = IsMSIProductInstalled
)
