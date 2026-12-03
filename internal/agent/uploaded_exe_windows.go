package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"github.com/open-uem/nats"
	"github.com/open-uem/openuem-agent/internal/agent/dsc"
	"github.com/open-uem/openuem-agent/internal/selfservice"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const uninstallRegistryPath = `Software\Microsoft\Windows\CurrentVersion\Uninstall`

func activeProfileUser() (windows.Token, string, error) {
	var sessions *windows.WTS_SESSION_INFO
	var count uint32
	if err := windows.WTSEnumerateSessions(0, 0, 1, &sessions, &count); err != nil {
		return 0, "", err
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(sessions)))
	var active uint32
	for _, session := range unsafe.Slice(sessions, count) {
		if session.SessionID != 0 && session.State == windows.WTSActive {
			if active != 0 {
				return 0, "", errors.New("multiple active Windows sessions")
			}
			active = session.SessionID
		}
	}
	if active == 0 {
		return 0, "", errors.New("no active Windows user session")
	}
	var token windows.Token
	if err := windows.WTSQueryUserToken(active, &token); err != nil {
		return 0, "", err
	}
	user, err := token.GetTokenUser()
	if err != nil {
		token.Close()
		return 0, "", err
	}
	return token, user.User.Sid.String(), nil
}

func scanEXERegistry(userSID string) ([]exeRegistryEntry, error) {
	if userSID != "" {
		// A user's hive can disappear when the session logs out. An unavailable
		// user hive cannot be counted as an empty uninstall registry.
		hive, err := registry.OpenKey(registry.USERS, userSID, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			return nil, fmt.Errorf("open active user's registry hive: %w", err)
		}
		defer hive.Close()
		return readEXERegistryEntries(hive, []string{uninstallRegistryPath, `Software\Wow6432Node\Microsoft\Windows\CurrentVersion\Uninstall`}, []uint32{registry.WOW64_64KEY})
	}
	return readEXERegistryEntries(registry.LOCAL_MACHINE, []string{uninstallRegistryPath}, []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY})
}

func readEXERegistryEntries(root registry.Key, paths []string, views []uint32) ([]exeRegistryEntry, error) {
	var entries []exeRegistryEntry
	for _, path := range paths {
		for _, view := range views {
			found, err := readEXEUninstallView(root, path, view)
			if err != nil {
				return nil, err
			}
			entries = append(entries, found...)
		}
	}
	return entries, nil
}

func readEXEUninstallView(root registry.Key, path string, view uint32) ([]exeRegistryEntry, error) {
	key, err := registry.OpenKey(root, path, registry.ENUMERATE_SUB_KEYS|view)
	if errors.Is(err, registry.ErrNotExist) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer key.Close()
	names, err := key.ReadSubKeyNames(-1)
	if err != nil {
		return nil, err
	}
	entries := make([]exeRegistryEntry, 0, len(names))
	for _, name := range names {
		child, err := registry.OpenKey(key, name, registry.QUERY_VALUE|view)
		if err != nil {
			return nil, err
		}
		displayName, _, nameErr := child.GetStringValue("DisplayName")
		version, _, versionErr := child.GetStringValue("DisplayVersion")
		child.Close()
		if errors.Is(nameErr, registry.ErrNotExist) {
			continue
		}
		if nameErr != nil {
			return nil, nameErr
		}
		if versionErr != nil && !errors.Is(versionErr, registry.ErrNotExist) {
			return nil, versionErr
		}
		entries = append(entries, exeRegistryEntry{name: displayName, version: version})
	}
	return entries, nil
}

func (a *Agent) executeUploadedEXE(taskName string, descriptor nats.UploadedEXEPackage, controlPath string, control *dsc.TaskControl, force bool) (string, error) {
	if descriptor.Size <= 0 || descriptor.Timeout < 0 || descriptor.Timeout > 86400 {
		return "", errors.New("invalid EXE descriptor size or timeout")
	}
	var token windows.Token
	var userSID string
	switch descriptor.ExecContext {
	case "system":
	case "user":
		var err error
		token, userSID, err = activeProfileUser()
		if err != nil {
			return "", fmt.Errorf("could not select EXE execution user: %w", err)
		}
		defer token.Close()
	default:
		return "", errors.New("invalid EXE execution context")
	}

	entries, scanErr := scanEXERegistry(userSID)
	detected, err := detectUploadedEXE(descriptor.Detection, entries, scanErr)
	if err != nil {
		return "", err
	}
	if detected {
		return "The configured EXE version is present in the uninstall registry", dsc.SetTaskAsSuccessfull(taskName, controlPath, control)
	}

	attemptKey := taskName
	if userSID != "" {
		attemptKey += "@" + userSID
	}
	if _, attempted := control.Executed[attemptKey]; attempted && !force {
		return "", errors.New("EXE detection is unknown after a previous attempt; an on-demand profile run can retry after confirming absence")
	}

	timeout := time.Duration(descriptor.Timeout) * time.Second
	if timeout == 0 {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()

	// The service owns the powershell directory under its installation path.
	// Use a fresh directory per install and give users read/execute only.
	parent := filepath.Dir(controlPath)
	parentPath, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		return "", err
	}
	attributes, err := windows.GetFileAttributes(parentPath)
	if err != nil {
		return "", err
	}
	if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "", errors.New("uploaded EXE staging parent must not be a reparse point")
	}
	scratch, err := os.MkdirTemp(parent, "uploaded-exe-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratch)
	if err := selfservice.SetCacheExclusivePermissions(scratch); err != nil {
		return "", err
	}
	cwd := filepath.Dir(filepath.Dir(controlPath))
	client, err := uploadedMSIHTTPClient(filepath.Join(cwd, "certificates", "server.cer"), filepath.Join(cwd, "certificates", "server.key"), a.Config.CACert)
	if err != nil {
		return "", err
	}
	defer client.CloseIdleConnections()
	localPath, err := downloadUploadedInstaller(ctx, client, a.Config.ConsoleURL, scratch, descriptor.PackageID, descriptor.SHA256, descriptor.Size, ".exe")
	if err != nil {
		return "", err
	}
	if err := selfservice.SetCacheExclusivePermissions(localPath); err != nil {
		return "", err
	}
	if control.Executed == nil {
		control.Executed = make(map[string]time.Time)
	}
	control.Executed[attemptKey] = time.Now()
	if err := dsc.SaveTaskControl(controlPath, control); err != nil {
		return "", err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return "", context.DeadlineExceeded
	}
	pkg := selfservice.PackageItem{ID: descriptor.PackageID, Name: descriptor.Detection.DisplayName,
		PackageType: "exe", ExecContext: descriptor.ExecContext, SilentArgs: descriptor.SilentArgs}
	output, err := selfservice.NewWindowsExecutor(remaining).Execute(pkg, localPath, uintptr(token))
	if err != nil {
		return output, err
	}
	entries, scanErr = scanEXERegistry(userSID)
	detected, err = detectUploadedEXE(descriptor.Detection, entries, scanErr)
	if err != nil {
		return output, err
	}
	if !detected {
		return output, errors.New("EXE exit succeeded but the configured registry entry was not detected")
	}
	return output, dsc.SetTaskAsSuccessfull(taskName, controlPath, control)
}
