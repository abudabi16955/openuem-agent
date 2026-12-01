//go:build windows

package agent

import (
	"fmt"
	"os/exec"
)

func secureUploadedMSI(path string) error {
	command := exec.Command("icacls.exe", path, "/inheritance:r", "/grant:r", "SYSTEM:(F)", "*S-1-5-32-544:(F)")
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("secure uploaded MSI ACL: %w: %s", err, output)
	}
	return nil
}
