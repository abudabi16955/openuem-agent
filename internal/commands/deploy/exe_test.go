//go:build windows

package deploy

import (
	"testing"

	"github.com/open-uem/nats"
)

func TestInstallExeNoPackageId(t *testing.T) {
	action := nats.DeployAction{
		PackageId: "",
	}
	_, _, err := InstallExe(action, false, false)
	if err == nil {
		t.Fatal("expected error for missing PackageId")
	}
}

func TestIsURL(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		{"https://example.com/app.exe", true},
		{"http://example.com/app.exe", true},
		{"C:\\Program Files\\app.exe", false},
		{"app.exe", false},
	}
	for _, tt := range tests {
		if isExeURL(tt.input) != tt.expected {
			t.Errorf("isExeURL(%q) = %v, want %v", tt.input, isExeURL(tt.input), tt.expected)
		}
	}
}

func TestCleanupTemp(t *testing.T) {
	// cleanupExeTemp logs on error but doesn't panic; verify it handles missing files
	cleanupExeTemp("")
	cleanupExeTemp("nonexistent.txt")
}
