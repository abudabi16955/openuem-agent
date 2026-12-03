//go:build windows

package selfservice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/open-uem/openuem-agent/internal/commands/deploy"
	"golang.org/x/sys/windows"
)

var (
	modadvapi32                 = windows.NewLazySystemDLL("advapi32.dll")
	procCreateProcessWithTokenW = modadvapi32.NewProc("CreateProcessWithTokenW")

	moduserenv                  = windows.NewLazySystemDLL("userenv.dll")
	procCreateEnvironmentBlock  = moduserenv.NewProc("CreateEnvironmentBlock")
	procDestroyEnvironmentBlock = moduserenv.NewProc("DestroyEnvironmentBlock")
)

// WindowsExecutor implements package installation execution on Windows.
type WindowsExecutor struct {
	timeout time.Duration
}

// NewWindowsExecutor creates a new WindowsExecutor with default timeout.
func NewWindowsExecutor(timeout time.Duration) *WindowsExecutor {
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	return &WindowsExecutor{timeout: timeout}
}

// prepareUserPermissions grants Read & Execute permissions to the user's SID (S-14).
func (e *WindowsExecutor) prepareUserPermissions(path string, userToken windows.Token) {
	if userToken == 0 {
		return
	}

	user, err := userToken.GetTokenUser()
	if err != nil || user.User.Sid == nil {
		return
	}
	userSID := user.User.Sid.String()

	dir := filepath.Dir(path)
	_ = GrantUserReadAndExecute(dir, userSID)
	_ = GrantUserReadAndExecute(path, userSID)
}

// Execute executes a package installation based on its PackageType and ExecContext.
func (e *WindowsExecutor) Execute(pkg PackageItem, localPath string, userTokens ...uintptr) (string, error) {
	var userToken windows.Token
	if len(userTokens) > 0 {
		userToken = windows.Token(userTokens[0])
	}

	pkgType := strings.ToLower(strings.TrimSpace(pkg.PackageType))
	execContext := strings.ToLower(strings.TrimSpace(pkg.ExecContext))
	if execContext == "" {
		execContext = "system"
	}

	if execContext == "user" && userToken == 0 {
		return "", fmt.Errorf("user execution context requires a valid user token")
	}

	if pkgType == "exe" {
		if !filepath.IsAbs(localPath) || !strings.EqualFold(filepath.Ext(localPath), ".exe") {
			return "", errors.New("EXE installer requires an absolute .exe path")
		}
		if execContext != "system" && execContext != "user" {
			return "", errors.New("invalid EXE execution context")
		}
	}

	// Sanity check before execution for local files (size > 0, PE signature MZ for .exe)
	if localPath != "" && pkgType != "winget" {
		if err := ValidateInstaller(localPath); err != nil {
			log.Printf("[ERROR]: package %s failed installer sanity check: %v. Removing from cache.", pkg.Name, err)
			_ = RemoveCachedFile(localPath)
			return "", fmt.Errorf("installer sanity check failed: %w", err)
		}
	}

	var output string
	var execErr error

	switch pkgType {
	case "msi":
		if execContext == "user" && localPath != "" {
			e.prepareUserPermissions(localPath, userToken)
		}
		args := BuildMSIArgs(localPath, pkg.SilentArgs)
		output, execErr = e.runCommand("msiexec.exe", args, execContext, userToken)

	case "exe":
		// CommandLineToArgvW parses the argument syntax used by Windows
		// installers, including quoted paths and literal backslashes.
		args, err := windows.DecomposeCommandLine("installer.exe " + strings.TrimSpace(pkg.SilentArgs))
		if err != nil {
			return "", fmt.Errorf("invalid EXE installer arguments: %w", err)
		}
		output, execErr = e.runCommand(localPath, args[1:], execContext, userToken)

	case "zip":
		scratchDir := filepath.Join(GetSelfServiceDir(), "scratch", pkg.ID)
		if err := os.MkdirAll(scratchDir, 0700); err != nil {
			return "", fmt.Errorf("failed to create scratch directory: %w", err)
		}
		defer func() {
			_ = os.RemoveAll(scratchDir)
		}()

		if err := ExtractZip(localPath, scratchDir); err != nil {
			_ = RemoveCachedFile(localPath)
			return "", fmt.Errorf("failed to extract zip package: %w", err)
		}

		exePath, err := LocateExecutableInDir(scratchDir)
		if err != nil {
			_ = RemoveCachedFile(localPath)
			return "", err
		}

		if err := ValidateInstaller(exePath); err != nil {
			_ = RemoveCachedFile(localPath)
			return "", fmt.Errorf("extracted installer sanity check failed: %w", err)
		}

		if execContext == "user" {
			e.prepareUserPermissions(scratchDir, userToken)
			e.prepareUserPermissions(exePath, userToken)
		}

		if strings.EqualFold(filepath.Ext(exePath), ".msi") {
			args := BuildMSIArgs(exePath, pkg.SilentArgs)
			output, execErr = e.runCommand("msiexec.exe", args, execContext, userToken)
		} else {
			args := BuildCustomArgs(pkg.SilentArgs)
			output, execErr = e.runCommand(exePath, args, execContext, userToken)
		}

	case "winget":
		targetID := wingetTargetID(pkg)
		args := BuildWingetArgs(targetID, pkg.SilentArgs)
		wingetPath, err := deploy.LocateWinGet()
		if err != nil {
			return "", fmt.Errorf("failed to locate winget.exe: %w", err)
		}
		return e.runCommand(wingetPath, args, execContext, userToken)

	default:
		return "", fmt.Errorf("unsupported package type: %s", pkg.PackageType)
	}

	if execErr != nil {
		// Windows Installer returns 3010 when the installation succeeded but a
		// reboot is required to finish. Treat it as a success, like the DSC
		// task path does, instead of reporting a failed deployment.
		if isRestartRequiredExitCode(exitCodeFromError(execErr)) {
			log.Printf("[INFO]: package %s installed successfully and requires a restart (exit code %d)", pkg.Name, msiRestartRequiredExitCode)
			if output != "" {
				output += "\n"
			}
			output += "The action completed successfully; a restart is required"
			return output, nil
		}
		log.Printf("[WARN]: package %s execution failed: %v", pkg.Name, execErr)
		return output, execErr
	}

	return output, nil
}

func (e *WindowsExecutor) runCommand(cmdPath string, args []string, execContext string, userToken windows.Token) (string, error) {
	if execContext == "user" {
		return e.runAsUser(cmdPath, args, userToken)
	}
	return e.runAsSystem(cmdPath, args)
}

func (e *WindowsExecutor) runAsSystem(cmdPath string, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), e.timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, cmdPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW,
	}

	cmd.WaitDelay = time.Second
	err := cmd.Run()
	output := stdout.String()
	if stderr.Len() > 0 {
		if output != "" {
			output += "\n"
		}
		output += stderr.String()
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output, ctx.Err()
	}

	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return output, &commandExitError{Code: exitErr.ExitCode(), Output: output}
		}
		return output, fmt.Errorf("command execution failed (%w): %s", err, output)
	}
	return output, nil
}

// parseEnvBlock parses a double-null-terminated block of UTF-16 strings (returned by CreateEnvironmentBlock)
// into a slice of strings in KEY=VALUE format.
func parseEnvBlock(block *uint16) []string {
	if block == nil {
		return nil
	}
	var env []string
	ptr := unsafe.Pointer(block)
	for {
		u16 := *(*uint16)(ptr)
		if u16 == 0 {
			break
		}
		start := ptr
		length := 0
		for {
			val := *(*uint16)(ptr)
			if val == 0 {
				break
			}
			length++
			ptr = unsafe.Pointer(uintptr(ptr) + 2)
		}
		if length > 0 {
			slice := unsafe.Slice((*uint16)(start), length)
			str := windows.UTF16ToString(slice)
			if str != "" {
				env = append(env, str)
			}
		}
		ptr = unsafe.Pointer(uintptr(ptr) + 2)
	}
	return env
}

func (e *WindowsExecutor) runAsUser(cmdPath string, args []string, userToken windows.Token) (string, error) {
	// 1. Verify user token passed per-task (S-16)
	if userToken == 0 {
		return "", fmt.Errorf("failed to acquire user token: no valid user token provided")
	}

	// Grant Read & Execute permissions if cmdPath is a local file (S-14)
	if fi, err := os.Stat(cmdPath); err == nil && !fi.IsDir() {
		e.prepareUserPermissions(cmdPath, userToken)
	}

	// 2. Create environment block for user token
	var envBlock *uint16
	r1, _, errEnv := procCreateEnvironmentBlock.Call(uintptr(unsafe.Pointer(&envBlock)), uintptr(userToken), 0)
	if r1 != 0 && envBlock != nil {
		defer procDestroyEnvironmentBlock.Call(uintptr(unsafe.Pointer(envBlock)))
	} else {
		log.Printf("[WARN]: CreateEnvironmentBlock failed: %v", errEnv)
		envBlock = nil
	}

	// 3. Prepare command line
	cmdLineArgs := append([]string{cmdPath}, args...)
	cmdLineStr := windows.ComposeCommandLine(cmdLineArgs)
	cmdLine16, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		return "", fmt.Errorf("failed to encode command line: %w", err)
	}

	// Capture output in a file so a child process retaining the inherited
	// output handle cannot block the installer after it exits or times out.
	capture, err := os.CreateTemp("", "openuem-install-*.log")
	if err != nil {
		return "", err
	}
	defer os.Remove(capture.Name())
	defer capture.Close()
	var outputHandle windows.Handle
	process := windows.CurrentProcess()
	if err := windows.DuplicateHandle(process, windows.Handle(capture.Fd()), process, &outputHandle, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return "", fmt.Errorf("duplicate installer output handle: %w", err)
	}
	// 5. Setup STARTUPINFO and PROCESS_INFORMATION without modifying WinSta0 DACL (S-11, S-12)
	si := windows.StartupInfo{
		Cb:         uint32(unsafe.Sizeof(windows.StartupInfo{})),
		Flags:      windows.STARTF_USESTDHANDLES | windows.STARTF_USESHOWWINDOW,
		ShowWindow: windows.SW_HIDE,
		StdOutput:  outputHandle,
		StdErr:     outputHandle,
	}
	var pi windows.ProcessInformation

	creationFlags := uint32(windows.CREATE_NO_WINDOW)
	var envPtr uintptr
	if envBlock != nil {
		creationFlags |= windows.CREATE_UNICODE_ENVIRONMENT
		envPtr = uintptr(unsafe.Pointer(envBlock))
	}

	// 6. Launch process using CreateProcessWithTokenW with LOGON_WITH_PROFILE (value 1) (S-13)
	const LOGON_WITH_PROFILE = 1

	ret, _, procErr := procCreateProcessWithTokenW.Call(
		uintptr(userToken),
		uintptr(LOGON_WITH_PROFILE),
		0,
		uintptr(unsafe.Pointer(cmdLine16)),
		uintptr(creationFlags),
		envPtr,
		0,
		uintptr(unsafe.Pointer(&si)),
		uintptr(unsafe.Pointer(&pi)),
	)
	_ = windows.CloseHandle(outputHandle)

	if ret == 0 {
		return "", fmt.Errorf("CreateProcessWithTokenW failed: %v", procErr)
	}
	defer windows.CloseHandle(pi.Process)
	defer windows.CloseHandle(pi.Thread)

	timeoutMs := uint32(windows.INFINITE)
	if e.timeout > 0 {
		timeoutMs = uint32(e.timeout / time.Millisecond)
	}

	event, waitErr := windows.WaitForSingleObject(pi.Process, timeoutMs)
	if waitErr != nil || event == uint32(windows.WAIT_TIMEOUT) {
		_ = windows.TerminateProcess(pi.Process, 1)
	}
	output := ""
	if _, err := capture.Seek(0, io.SeekStart); err == nil {
		data, _ := io.ReadAll(io.LimitReader(capture, 1<<20))
		output = string(data)
	}
	if waitErr != nil {
		return output, fmt.Errorf("WaitForSingleObject failed: %w", waitErr)
	}
	if event == uint32(windows.WAIT_TIMEOUT) {
		return output, fmt.Errorf("user command execution timed out after %v: %w", e.timeout, context.DeadlineExceeded)
	}

	var exitCode uint32
	if err := windows.GetExitCodeProcess(pi.Process, &exitCode); err != nil {
		return output, fmt.Errorf("failed to get exit code: %w", err)
	}

	if exitCode != 0 {
		return output, &commandExitError{Code: int(exitCode), Output: output}
	}

	return output, nil
}
