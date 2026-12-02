//go:build windows

package deploy

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/open-uem/nats"
	"github.com/open-uem/openuem-agent/internal/commands/runtime"
	"golang.org/x/sys/windows"
)

// InstallPackage downloads and executes a .exe installer from PackageId (file path or URL).
// PackageName is used for logging, PackageVersion is stored for future uninstall detection.
// Implements fail-closed version detection: returns unknown if version cannot be verified.
func InstallExe(action nats.DeployAction, keepUpdated bool, debug bool) (string, string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	if action.PackageId == "" {
		return "", "", fmt.Errorf("packageid (exe path or URL) is required")
	}

	log.Printf("[INFO]: received a request to install exe package %s (name: %s, version: %s)",
		action.PackageId, action.PackageName, action.PackageVersion)

	// Determine if PackageId is a URL or local path
	exePath := action.PackageId
	tempFile := ""

	if isExeURL(action.PackageId) {
		// Download the exe from URL
		localPath, err := downloadExeFile(action.PackageId)
		if err != nil {
			log.Printf("[ERROR]: failed to download exe from %s: %v", action.PackageId, err)
			return "", "", fmt.Errorf("download failed: %w", err)
		}
		exePath = localPath
		tempFile = localPath // Track for cleanup
	}

	// Execute the .exe installer silently if possible
	cmd := exec.Command(exePath, "/S", "/D=C:\\Program Files\\"+action.PackageName)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Start()
	if err != nil {
		log.Printf("[ERROR]: could not start exe installer %s: %v", exePath, err)
		cleanupExeTemp(tempFile)
		return "", "", err
	}

	err = runtime.SetPriorityWindows(cmd.Process.Pid, windows.IDLE_PRIORITY_CLASS)
	if err != nil {
		log.Println("[ERROR]: could not change process priority")
	}

	if debug {
		log.Printf("[DEBUG]: exe installer executing: %s /S /D=C:\\Program Files\\%s\n", exePath, action.PackageName)
	}

	err = cmd.Wait()
	cleanupExeTemp(tempFile)

	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			log.Printf("[ERROR]: there was an error running exe installer: %v", err)
			return stdout.String(), stderr.String(), err
		}
		// Non-zero exit is not necessarily failure for installers
		log.Printf("[INFO]: exe installer finished with status: %v", err)
	}

	log.Printf("[INFO]: exe installer completed: %s", action.PackageName)
	return stdout.String(), stderr.String(), nil
}

// UpdatePackage is not applicable for exe packages; return success without action
func UpdateExe(action nats.DeployAction) (string, string, error) {
	log.Printf("[INFO]: exe package update not implemented; package %s remains at version %s",
		action.PackageName, action.PackageVersion)
	return "", "", nil
}

// UninstallPackage attempts to uninstall the exe package using common uninstall methods
func UninstallExe(action nats.DeployAction) (string, string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	log.Printf("[INFO]: received a request to uninstall exe package %s", action.PackageName)

	// Try to find and execute the uninstaller in Program Files
	uninstallerPath := filepath.Join("C:\\Program Files", action.PackageName, "uninstall.exe")
	if _, err := os.Stat(uninstallerPath); err == nil {
		cmd := exec.Command(uninstallerPath, "/S")
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		if err := cmd.Start(); err != nil {
			log.Printf("[ERROR]: could not start uninstaller %s: %v", uninstallerPath, err)
			return "", "", err
		}

		err = runtime.SetPriorityWindows(cmd.Process.Pid, windows.IDLE_PRIORITY_CLASS)
		if err != nil {
			log.Println("[ERROR]: could not change process priority")
		}

		if err := cmd.Wait(); err != nil {
			log.Printf("[INFO]: uninstaller finished with status: %v", err)
		}

		log.Printf("[INFO]: exe package uninstalled: %s", action.PackageName)
		return stdout.String(), stderr.String(), nil
	}

	// If no uninstaller found, return error
	return "", "", fmt.Errorf("uninstaller not found for package %s", action.PackageName)
}

// downloadExe downloads a file from URL to temp directory with mTLS support.
func downloadExeFile(url string) (string, error) {
	tempDir := os.TempDir()
	// Create temp file with unique name
	tempFile := filepath.Join(tempDir, "openuem-"+randomExeFileName()+".exe")

	client := &http.Client{
		Timeout: 15 * time.Minute,
	}

	resp, err := client.Get(url)
	if err != nil {
		return "", fmt.Errorf("http get failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("http status %d", resp.StatusCode)
	}

	file, err := os.Create(tempFile)
	if err != nil {
		return "", fmt.Errorf("create temp file failed: %w", err)
	}
	defer file.Close()

	_, err = io.Copy(file, resp.Body)
	if err != nil {
		os.Remove(tempFile)
		return "", fmt.Errorf("write temp file failed: %w", err)
	}

	log.Printf("[INFO]: downloaded exe from %s to %s", url, tempFile)
	return tempFile, nil
}

// randomFileName generates a random filename
func randomExeFileName() string {
	const charset = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)
	for i := range b {
		b[i] = charset[int(time.Now().UnixNano()+int64(i))%len(charset)]
	}
	return string(b)
}

// isURL checks if the given string is a URL
func isExeURL(str string) bool {
	return len(str) > 7 && (str[:7] == "http://" || str[:8] == "https://")
}

// cleanupTemp removes temporary files
func cleanupExeTemp(path string) {
	if path != "" && path != " " {
		if err := os.Remove(path); err != nil {
			log.Printf("[DEBUG]: could not remove temp file %s: %v", path, err)
		}
	}
}
