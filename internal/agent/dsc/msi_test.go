//go:build windows

package dsc

import "testing"

func TestGetMSIErrorCodeDescriptionFailsClosedForUnknownCodes(t *testing.T) {
	for _, code := range []string{"", "1", "9999", "not-a-code"} {
		if got := getMSIErrorCodeDescription(code); got == "" {
			t.Fatalf("unknown MSI exit code %q must produce a non-empty error description", code)
		}
	}
}
