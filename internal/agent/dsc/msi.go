//go:build windows

package dsc

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

func InstallMSIPackage(path string, extraArguments string, logPath string, timeout ...time.Duration) (string, string, bool, error) {
	if path == "" {
		return "", "", false, errors.New("path cannot be empty")
	}

	t := 3600 * time.Second
	if len(timeout) > 0 && timeout[0] > 0 {
		t = timeout[0]
	}

	// Installation path
	arguments := fmt.Sprintf("/I \"%s\" ", path)

	// Extra args
	arguments += extraArguments

	// Optional log
	if logPath != "" {
		arguments += fmt.Sprintf(" /log \"%s\"", logPath)
	}

	// Default arguments
	arguments += " /quiet /norestart"

	// Execute command
	command := fmt.Sprintf("(Start-Process msiexec.exe -Wait -Passthru -ArgumentList '%s').ExitCode", arguments)

	stdout, stderr, timedOut, err := RunTaskWithTimeout(command, t)
	if timedOut {
		return "", stderr, true, err
	}
	if err != nil {
		return "", "", false, err
	}

	if stderr != "" {
		return "", stderr, false, nil
	}

	exitCode := strings.TrimSpace(stdout)
	if exitCode == "0" {
		return "The action completed successfully", "", false, nil
	}
	if exitCode == "3010" {
		return "The action completed successfully; a restart is required", "", false, nil
	}

	return "", getMSIErrorCodeDescription(exitCode), false, nil
}

func UninstallMSIPackage(path string, extraArguments string, logPath string, timeout ...time.Duration) (string, string, bool, error) {
	if path == "" {
		return "", "", false, errors.New("path cannot be empty")
	}

	t := 3600 * time.Second
	if len(timeout) > 0 && timeout[0] > 0 {
		t = timeout[0]
	}

	// Installation path
	arguments := fmt.Sprintf("/X \"%s\" ", path)

	// Extra args
	arguments += extraArguments

	// Optional log
	if logPath != "" {
		arguments += fmt.Sprintf(" /log \"%s\"", logPath)
	}

	// Default arguments
	arguments += " /quiet /norestart"

	// Execute command
	command := fmt.Sprintf("(Start-Process msiexec.exe -Wait -Passthru -ArgumentList '%s').ExitCode", arguments)

	stdout, stderr, timedOut, err := RunTaskWithTimeout(command, t)
	if timedOut {
		return "", stderr, true, err
	}
	if err != nil {
		return "", "", false, err
	}

	if stderr != "" {
		return "", stderr, false, nil
	}

	exitCode := strings.TrimSpace(stdout)
	if exitCode == "0" {
		return "The action completed successfully", "", false, nil
	}
	if exitCode == "3010" {
		return "The action completed successfully; a restart is required", "", false, nil
	}

	return "", getMSIErrorCodeDescription(exitCode), false, nil
}

func getMSIErrorCodeDescription(code string) string {
	switch code {
	case "13":
		return "The data is invalid"
	case "87":
		return "One of the parameters was invalid"
	case "120":
		return "This value is returned when a custom action attempts to call a function that can't be called from custom actions. The function returns the value ERROR_CALL_NOT_IMPLEMENTED"
	case "1259":
		return "If Windows Installer determines a product might be incompatible with the current operating system, it displays a dialog box informing the user and asking whether to try to install anyway. This error code is returned if the user chooses not to try the installation"
	case "1601":
		return "The Windows Installer service couldn't be accessed. Contact your support personnel to verify that the Windows Installer service is properly registered"
	case "1602":
		return "The user canceled installation"
	case "1603":
		return "A fatal error occurred during installation"
	case "1604":
		return "Installation suspended, incomplete"
	case "1605":
		return "This action is only valid for products that are currently installed"
	case "1606":
		return "The feature identifier isn't registered"
	case "1607":
		return "The component identifier isn't registered"
	case "1608":
		return "This is an unknown property"
	case "1609":
		return "The handle is in an invalid state"
	case "1610":
		return "The configuration data for this product is corrupt. Contact your support personnel"
	case "1611":
		return "The component qualifier not present"
	case "1612":
		return "The installation source for this product is not available. Verify that the source exists and that you can access it"
	case "1613":
		return "The Windows Installer service cannot update one or more protected Windows files"
	case "1614":
		return "The product is uninstalled"
	case "1618":
		return "Another installation is already in progress. Complete that installation before proceeding with this install"
	case "1619":
		return "This installation package could not be opened. Verify that the package exists and that you can access it, or contact the application vendor to verify that this is a valid Windows Installer package"
	case "1620":
		return "This installation package could not be opened. Contact the application vendor to verify that this is a valid Windows Installer package"
	case "1621":
		return "There was an error starting the Windows Installer service user interface. Contact your support personnel"
	case "1622":
		return "There was an error opening installation log-file. Verify that the specified log-file location exists and is writable"
	case "1623":
		return "This language of this installation package is not supported by your system"
	case "1624":
		return "There was an error applying transforms. Verify that the specified transform paths are valid"
	case "1625":
		return "This installation is forbidden by system policy. Contact your system administrator"
	case "1626":
		return "Function could not be executed"
	case "1627":
		return "Function failed during execution"
	case "1628":
		return "Invalid or unknown table specified"
	case "1629":
		return "Data supplied is of wrong type"
	case "1630":
		return "Data of this type is not supported"
	case "1631":
		return "The Windows Installer service failed to start. Contact your support personnel"
	case "1632":
		return "The Temp folder is on a drive that is full or is inaccessible. Free up space on the drive or verify that you have write access to the Temp folder"
	case "1633":
		return "This installation package is not supported on this platform. Contact your application vendor"
	case "1634":
		return "Component not used on this machine"
	case "1635":
		return "This patch package could not be opened. Verify that the patch package exists and that you can access it, or contact the application vendor to verify that this is a valid Windows Installer patch package"
	case "1636":
		return "This patch package could not be opened. Contact the application vendor to verify that this is a valid Windows Installer patch package"
	case "1637":
		return "This patch package cannot be processed by the Windows Installer service. You must install a Windows service pack that contains a newer version of the Windows Installer service"
	case "1638":
		return "Another version of this product is already installed. Installation of this version cannot continue. To configure or remove the existing version of this product, use Add/Remove Programs on the Control Panel"
	case "1639":
		return "Invalid command line argument. Consult the Windows Installer SDK for detailed command line help"
	case "1640":
		return "The current user is not permitted to perform installations from a client session of a server running the Terminal Server role service"
	case "1641":
		return "The installer has initiated a restart. This message is indicative of a success"
	case "1642":
		return "The installer cannot install the upgrade patch because the program being upgraded may be missing or the upgrade patch may update a different version of the program. Verify that the program to be upgraded exists on your computer and that you have the correct upgrade patch"
	case "1643":
		return "The patch package is not permitted by system policy"
	case "1644":
		return "One or more customizations are not permitted by system policy"
	case "1645":
		return "Windows Installer does not permit installation from a Remote Desktop Connection"
	case "1646":
		return "The patch package is not a removable patch package. Available beginning with Windows Installer version 3.0"
	case "1647":
		return "The patch is not applied to this product. Available beginning with Windows Installer version 3.0"
	case "1648":
		return "No valid sequence could be found for the set of patches. Available beginning with Windows Installer version 3.0"
	case "1649":
		return "Patch removal was disallowed by policy. Available beginning with Windows Installer version 3.0"
	case "1650":
		return "The XML update data is invalid. Available beginning with Windows Installer version 3.0"
	case "1651":
		return "Administrative user failed to apply patch for a per-user managed or a per-machine application that is in Advertised state. Available beginning with Windows Installer version 3.0"
	case "1652":
		return "Windows Installer is not accessible when the computer is in Safe Mode. Exit Safe Mode and try again or try using System Restore to return your computer to a previous state. Available beginning with Windows Installer version 4.0"
	case "1653":
		return "Could not perform a service operation because the Windows Installer service is stopped. Available beginning with Windows Installer version 4.0"
	case "1654":
		return "The argument was not recognized. Available beginning with Windows Installer version 4.5"
	default:
		return "Unknown MSI error (exit code " + code + ")"
	}
}
