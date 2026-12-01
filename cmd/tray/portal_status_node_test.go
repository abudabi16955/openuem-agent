package main

import (
	"os/exec"
	"testing"
)

// TestTrayPortalStatusPolling runs the Node.js regression tests for the portal
// polling logic. Node.js is not a build dependency, so the test is skipped when
// it is not installed.
func TestTrayPortalStatusPolling(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; skipping portal JavaScript regression tests")
	}

	script := "app_status.test.js"
	cmd := exec.Command(node, "--test", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("portal JavaScript regression tests failed: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}
