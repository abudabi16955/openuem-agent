package selfservice

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/anmitsu/go-shlex"
)

// msiRestartRequiredExitCode is the Windows Installer exit code that reports a
// successful installation that needs a reboot to complete.
const msiRestartRequiredExitCode = 3010

// commandExitError carries the process exit code together with its output so
// callers can tell a benign restart-required result apart from a failure.
type commandExitError struct {
	Code   int
	Output string
}

func (e *commandExitError) Error() string {
	return fmt.Sprintf("command execution failed (exit status %d): %s", e.Code, e.Output)
}

func exitCodeFromError(err error) int {
	var commandErr *commandExitError
	if errors.As(err, &commandErr) {
		return commandErr.Code
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func isRestartRequiredExitCode(code int) bool {
	return code == msiRestartRequiredExitCode
}

// Executor defines the interface for running package installations.
type Executor interface {
	Execute(pkg PackageItem, localPath string, userToken ...uintptr) (string, error)
}

// BuildMSIArgs constructs command line arguments for msiexec.
func BuildMSIArgs(msiPath string, customArgs string) []string {
	args := []string{"/i", msiPath, "/quiet", "/norestart"}
	if customArgs != "" {
		if parsed, err := shlex.Split(customArgs, true); err == nil && len(parsed) > 0 {
			args = append(args, parsed...)
		} else {
			args = append(args, strings.Fields(customArgs)...)
		}
	}
	return args
}

// BuildWingetArgs constructs command line arguments for winget.
func BuildWingetArgs(packageID string, customArgs string) []string {
	args := []string{
		"install",
		"--id", packageID,
		"--exact",
		"--scope", "machine",
		"--silent",
		"--accept-source-agreements",
		"--accept-package-agreements",
	}
	var parsedCustomArgs []string
	if customArgs != "" {
		if parsed, err := shlex.Split(customArgs, true); err == nil && len(parsed) > 0 {
			parsedCustomArgs = parsed
		} else {
			parsedCustomArgs = strings.Fields(customArgs)
		}
	}
	if !hasWingetSourceArg(parsedCustomArgs) {
		args = append(args, "--source", "winget")
	}
	args = append(args, parsedCustomArgs...)
	return args
}

func wingetTargetID(pkg PackageItem) string {
	if sourceURL := strings.TrimSpace(pkg.SourceURL); sourceURL != "" {
		return sourceURL
	}

	if downloadURL := strings.TrimSpace(pkg.DownloadURL); downloadURL != "" &&
		!strings.HasPrefix(downloadURL, "/api/v1/packages/download/") {
		return downloadURL
	}

	return pkg.Name
}

func hasWingetSourceArg(args []string) bool {
	for _, arg := range args {
		if strings.EqualFold(arg, "--source") || strings.EqualFold(arg, "-s") ||
			strings.HasPrefix(strings.ToLower(arg), "--source=") || strings.HasPrefix(strings.ToLower(arg), "-s=") {
			return true
		}
	}
	return false
}

// BuildCustomArgs parses a string of silent arguments into an argument slice.
func BuildCustomArgs(customArgs string) []string {
	if customArgs == "" {
		return []string{}
	}
	if parsed, err := shlex.Split(customArgs, true); err == nil {
		return parsed
	}
	return strings.Fields(customArgs)
}

// LocateExecutableInDir scans a directory for the primary executable or installer file.
func LocateExecutableInDir(dir string) (string, error) {
	var preferredExe string
	var fallbackExe string

	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}

		ext := strings.ToLower(filepath.Ext(path))
		if ext == ".msi" {
			preferredExe = path
			return filepath.SkipAll
		}
		if ext == ".exe" || ext == ".bat" || ext == ".cmd" || ext == ".ps1" {
			if fallbackExe == "" {
				fallbackExe = path
			}
			// Prefer setup.exe, install.exe
			base := strings.ToLower(info.Name())
			if strings.Contains(base, "setup") || strings.Contains(base, "install") {
				preferredExe = path
				return filepath.SkipAll
			}
		}
		return nil
	})

	if preferredExe != "" {
		return preferredExe, nil
	}
	if fallbackExe != "" {
		return fallbackExe, nil
	}
	return "", fmt.Errorf("no installer executable found in directory %s", dir)
}
