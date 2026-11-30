//go:build !windows

package dsc

import "errors"

func GetMSIPackageInfo(path string) (string, string, string, error) {
	return "", "", "", errors.New("msi package query is only supported on windows")
}

func IsMSIProductInstalled(productCode string) (bool, string, error) {
	return false, "", errors.New("msi product query is only supported on windows")
}

var (
	GetMSIPackageInfoFunc     = GetMSIPackageInfo
	IsMSIProductInstalledFunc = IsMSIProductInstalled
)
