//go:build windows

package selfservice

import (
	"log"

	"github.com/open-uem/openuem-agent/internal/agent/dsc"
)

// MSIProductCode reads the ProductCode from an MSI file on disk.
func MSIProductCode(path string) string {
	if path == "" {
		return ""
	}
	productCode, _, _, err := dsc.GetMSIPackageInfo(path)
	if err != nil {
		log.Printf("[WARN]: could not read MSI ProductCode from %s, reason: %v", path, err)
		return ""
	}
	return productCode
}
