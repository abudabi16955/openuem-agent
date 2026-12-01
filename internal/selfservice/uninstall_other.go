//go:build !windows

package selfservice

// UninstallSelfServiceMSI is only implemented on Windows.
func (s *Service) UninstallSelfServiceMSI(packageID, packageName string) (string, string, bool, error) {
	return "", "", false, nil
}
