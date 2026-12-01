//go:build !windows

package selfservice

// MSIProductCode is only available on Windows.
func MSIProductCode(path string) string {
	return ""
}
