//go:build windows

package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	openuem_nats "github.com/open-uem/nats"
	"github.com/open-uem/openuem-agent/internal/agent/dsc"
	"github.com/open-uem/wingetcfg/wingetcfg"
	"github.com/stretchr/testify/require"
)

func TestRunTasksGuaranteedReportOnTaskError(t *testing.T) {
	a := &Agent{}
	a.Config.UUID = "test-agent-uuid"

	taskControl := &dsc.TaskControl{}
	taskControlPath := filepath.Join(t.TempDir(), "tasks.json")

	// Resource with missing required settings (ID missing) so PowershellTask returns an error
	cfg := wingetcfg.WinGetCfg{
		Properties: wingetcfg.WinGetProperties{
			Resources: []*wingetcfg.WinGetResource{
				{
					Resource: wingetcfg.OpenUEMPowershell,
					ID:       "task_10_1",
					Settings: map[string]any{
						// missing ID in settings causes error
						"Script": "Write-Output 'hello'",
					},
				},
			},
		},
	}

	reports, err := a.RunTasks(cfg, 100, nil, taskControlPath, taskControl, false)
	if err != nil {
		t.Fatalf("expected nil error from RunTasks despite task execution error, got: %v", err)
	}

	if len(reports) != 1 {
		t.Fatalf("expected 1 task report, got %d", len(reports))
	}

	r := reports[0]
	if r.Name != "task_10_1" {
		t.Errorf("expected report name 'task_10_1', got %q", r.Name)
	}

	if !r.Failed {
		t.Errorf("expected report.Failed == true, got false")
	}

	if r.StdErr == "" {
		t.Errorf("expected non-empty StdErr in TaskReport")
	}

	if r.StartTime == "" || r.EndTime == "" {
		t.Errorf("expected StartTime and EndTime to be populated, got StartTime=%q EndTime=%q", r.StartTime, r.EndTime)
	}
}

func TestRunTasksMultipleTasksContinueOnFailure(t *testing.T) {
	a := &Agent{}
	a.Config.UUID = "test-agent-uuid"

	taskControl := &dsc.TaskControl{}
	taskControlPath := filepath.Join(t.TempDir(), "tasks.json")

	cfg := wingetcfg.WinGetCfg{
		Properties: wingetcfg.WinGetProperties{
			Resources: []*wingetcfg.WinGetResource{
				{
					Resource: wingetcfg.OpenUEMPowershell,
					ID:       "task_1_1",
					Settings: map[string]any{
						// Missing Script key will cause PowershellTask to return an error
						"ID":   "task_1_1",
						"Name": "Invalid PowerShell Task",
					},
				},
				{
					Resource: wingetcfg.WinGetRegistryResource,
					ID:       "task_2_1",
					Settings: map[string]any{
						// Missing required keys like Ensure
						"ID": "task_2_1",
					},
				},
			},
		},
	}

	reports, err := a.RunTasks(cfg, 42, nil, taskControlPath, taskControl, false)
	if err != nil {
		t.Fatalf("expected RunTasks not to abort with error, got: %v", err)
	}

	if len(reports) != 2 {
		t.Fatalf("expected 2 reports for both failed tasks, got %d", len(reports))
	}

	for i, r := range reports {
		if !r.Failed {
			t.Errorf("report %d (%s) expected Failed=true, got false", i, r.Name)
		}
		if r.StdErr == "" {
			t.Errorf("report %d (%s) expected non-empty StdErr", i, r.Name)
		}
		if r.EndTime == "" {
			t.Errorf("report %d (%s) expected non-empty EndTime", i, r.Name)
		}
	}
}

func TestPreparePowerShellScriptWindows(t *testing.T) {
	script := "Write-Output 'zażółć gęślą jaźń'"
	res := preparePowerShellScript(script)
	if !bytes.HasPrefix(res, UTF8BOM) {
		t.Fatalf("expected UTF-8 BOM prefix")
	}
	expectedHeader := "$OutputEncoding = [Console]::OutputEncoding = [System.Text.Encoding]::UTF8\r\n"
	if !strings.HasPrefix(string(res[len(UTF8BOM):]), expectedHeader) {
		t.Fatalf("expected encoding header")
	}
	if !strings.Contains(string(res), "zażółć gęślą jaźń") {
		t.Fatalf("expected Polish characters to be preserved")
	}
}

func TestFormatTrayAutostartCommand(t *testing.T) {
	targetExe := `C:\Program Files\OpenUEM\openuem-tray.exe`
	expected := `"C:\Program Files\OpenUEM\openuem-tray.exe" -open=false`
	got := formatTrayAutostartCommand(targetExe)
	if got != expected {
		t.Fatalf("expected %q, got %q", expected, got)
	}

	// Verify CWE-428 mitigation: quoted path
	if !strings.HasPrefix(got, `"`) {
		t.Errorf("expected command to start with a quote for CWE-428 protection, got %q", got)
	}
	if !strings.Contains(got, `" -open=false`) {
		t.Errorf("expected command to contain closing quote before -open=false, got %q", got)
	}
}

func TestVerifyTrayBinary_MissingBinaryReturnsFalse(t *testing.T) {
	nonExistent := filepath.Join(t.TempDir(), "nonexistent-openuem-tray.exe")
	if verifyTrayBinary(nonExistent) {
		t.Fatalf("expected verifyTrayBinary to return false for nonexistent file %s", nonExistent)
	}
}

func TestVerifyTrayBinary_DirectoryReturnsFalse(t *testing.T) {
	dir := t.TempDir()
	if verifyTrayBinary(dir) {
		t.Fatalf("expected verifyTrayBinary to return false for directory %s", dir)
	}
}

func TestVerifyTrayBinary_ExistingExecutableReturnsTrue(t *testing.T) {
	realExe, err := os.Executable()
	if err != nil {
		t.Skip("could not determine test executable path")
	}
	if !verifyTrayBinary(realExe) {
		t.Fatalf("expected verifyTrayBinary to return true for real running binary %s", realExe)
	}
}

func TestMSIPackageTask_WindowsInstallerStatusCheck(t *testing.T) {
	origIsInstalled := dsc.IsMSIProductInstalledFunc
	origGetPkgInfo := dsc.GetMSIPackageInfoFunc
	defer func() {
		dsc.IsMSIProductInstalledFunc = origIsInstalled
		dsc.GetMSIPackageInfoFunc = origGetPkgInfo
	}()

	a := &Agent{}
	tmpDir := t.TempDir()
	taskControlPath := filepath.Join(tmpDir, "tasks.json")

	t.Run("Compliant product already installed is not reinstalled", func(t *testing.T) {
		dsc.IsMSIProductInstalledFunc = func(productCode string) (bool, string, error) {
			if productCode == "{TEST-GUID-1}" {
				return true, "1.2.3.0", nil
			}
			return false, "", nil
		}

		res := &wingetcfg.WinGetResource{
			ID: "task_msi_install",
			Settings: map[string]any{
				"Ensure":    "Present",
				"Path":      "C:\\packages\\test.msi",
				"ProductId": "{TEST-GUID-1}",
				"Version":   "1.2.3",
			},
		}

		tc := &dsc.TaskControl{Success: []string{}}
		report, err := a.MSIPackageTask(res, taskControlPath, tc, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if report != nil {
			t.Fatalf("expected nil report (skipped without reinstall), got %+v", report)
		}
		if !slices.Contains(tc.Success, "task_msi_install") {
			t.Errorf("expected task_msi_install to be marked successful in TaskControl")
		}
	})

	t.Run("Removed product is restored on subsequent evaluation even if in tasks.json", func(t *testing.T) {
		dsc.IsMSIProductInstalledFunc = func(productCode string) (bool, string, error) {
			return false, "", nil // product was removed from Windows!
		}

		res := &wingetcfg.WinGetResource{
			ID: "task_msi_restore",
			Settings: map[string]any{
				"Ensure":    "Present",
				"Path":      "C:\\packages\\nonexistent_test.msi",
				"ProductId": "{TEST-GUID-1}",
				"Version":   "1.2.3",
			},
		}

		tc := &dsc.TaskControl{Success: []string{"task_msi_restore"}}
		report, err := a.MSIPackageTask(res, taskControlPath, tc, false)
		// It attempted to execute the install because it was removed from Windows Installer!
		if report == nil && err == nil {
			t.Fatalf("expected install execution to be triggered for removed product, but was skipped")
		}
		// Also verify task_msi_restore was removed from Success
		if slices.Contains(tc.Success, "task_msi_restore") {
			t.Errorf("expected task_msi_restore to be removed from Success when uninstalled from OS")
		}
	})

	t.Run("Absent product already absent is skipped", func(t *testing.T) {
		dsc.IsMSIProductInstalledFunc = func(productCode string) (bool, string, error) {
			return false, "", nil // already absent
		}

		res := &wingetcfg.WinGetResource{
			ID: "task_msi_absent",
			Settings: map[string]any{
				"Ensure":    "Absent",
				"Path":      "C:\\packages\\test.msi",
				"ProductId": "{TEST-GUID-1}",
			},
		}

		tc := &dsc.TaskControl{Success: []string{}}
		report, err := a.MSIPackageTask(res, taskControlPath, tc, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if report != nil {
			t.Fatalf("expected nil report (skipped without uninstall), got %+v", report)
		}
		if !slices.Contains(tc.Success, "task_msi_absent") {
			t.Errorf("expected task_msi_absent to be marked successful in TaskControl")
		}
	})

	t.Run("Known expected version with unknown installed version is not compliant", func(t *testing.T) {
		dsc.IsMSIProductInstalledFunc = func(productCode string) (bool, string, error) {
			return true, "", nil // installed but version unknown
		}

		res := &wingetcfg.WinGetResource{
			ID: "task_msi_unknown_version",
			Settings: map[string]any{
				"Ensure":    "Present",
				"Path":      "C:\\packages\\nonexistent_test.msi",
				"ProductId": "{TEST-GUID-1}",
				"Version":   "1.2.3",
			},
		}

		tc := &dsc.TaskControl{Success: []string{}}
		report, err := a.MSIPackageTask(res, taskControlPath, tc, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if report == nil {
			t.Fatal("expected install attempt when installed version is unknown but expected version is set")
		}
		if slices.Contains(tc.Success, "task_msi_unknown_version") {
			t.Error("task with unknown installed version must not be marked successful")
		}
	})
}

func TestApplyConfigurationDispatchesEXEOnlyProfile(t *testing.T) {
	a := &Agent{}
	control := &dsc.TaskControl{}
	path := filepath.Join(t.TempDir(), "tasks.json")
	exe := map[string]openuem_nats.UploadedEXEPackage{
		"task_78_5": {Size: 0},
	}
	reports, err := a.ApplyConfiguration(15, []byte("null\n"), nil, nil, nil, exe, control, path, false)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	require.Equal(t, "task_78_5", reports[0].Name)
	require.True(t, reports[0].Failed)
	require.Contains(t, reports[0].StdErr, "invalid EXE descriptor size or timeout")
}
