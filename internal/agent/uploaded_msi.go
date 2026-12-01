package agent

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	openuem_nats "github.com/open-uem/nats"
	"github.com/open-uem/openuem-agent/internal/selfservice"
)

var uploadedMSILock sync.Mutex

// uploadedMSIConsoleURL returns the console base URL used for uploaded MSI
// downloads. It prefers the configured ConsoleURL and, when that is empty,
// derives one from NATSServers the same way StartSelfService does. When
// neither is configured it returns an empty string so downloadUploadedMSI
// keeps failing closed instead of silently talking to a local default.
func uploadedMSIConsoleURL(cfg Config) string {
	if cfg.ConsoleURL != "" {
		return cfg.ConsoleURL
	}
	if strings.TrimSpace(cfg.NATSServers) == "" {
		return ""
	}
	return selfservice.DeriveConsoleURL(cfg.NATSServers)
}

func uploadedMSIHTTPClient(cfg Config) (*http.Client, error) {
	certificate, err := tls.LoadX509KeyPair(cfg.AgentCert, cfg.AgentKey)
	if err != nil {
		return nil, fmt.Errorf("load agent certificate: %w", err)
	}
	caPEM, err := os.ReadFile(cfg.CACert)
	if err != nil {
		return nil, fmt.Errorf("read CA certificate: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("CA certificate is invalid")
	}
	return &http.Client{
		Timeout:   5 * time.Minute,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{certificate}, RootCAs: roots, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("redirects are not allowed for uploaded MSI downloads")
		},
	}, nil
}

func downloadUploadedMSI(ctx context.Context, client *http.Client, consoleBaseURL, cacheDir string, descriptor openuem_nats.UploadedMSIPackage) (string, error) {
	base, err := url.Parse(strings.TrimSuffix(consoleBaseURL, "/"))
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return "", errors.New("trusted console URL must be an absolute HTTPS URL")
	}
	if _, err := uuid.Parse(descriptor.PackageID); err != nil {
		return "", fmt.Errorf("uploaded MSI descriptor has an invalid package ID: %w", err)
	}
	if len(descriptor.SHA256) != 64 {
		return "", errors.New("uploaded MSI descriptor is incomplete")
	}
	downloadURL := *base
	downloadURL.Path = "/api/v1/packages/download/" + url.PathEscape(descriptor.PackageID)
	downloadURL.RawQuery = ""
	downloadURL.Fragment = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download uploaded MSI: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download uploaded MSI: unexpected HTTP status %d", resp.StatusCode)
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", err
	}
	finalPath := filepath.Join(cacheDir, descriptor.PackageID+".msi")
	temporary, err := os.CreateTemp(cacheDir, descriptor.PackageID+"-*.partial")
	if err != nil {
		return "", err
	}
	temporaryPath := temporary.Name()
	keep := false
	defer func() {
		_ = temporary.Close()
		if !keep {
			_ = os.Remove(temporaryPath)
		}
	}()
	hasher := sha256.New()
	var body io.Reader = resp.Body
	if descriptor.Size > 0 {
		body = io.LimitReader(resp.Body, descriptor.Size+1)
	}
	written, err := io.Copy(io.MultiWriter(temporary, hasher), body)
	if err != nil {
		return "", fmt.Errorf("write uploaded MSI: %w", err)
	}
	if descriptor.Size > 0 {
		if written != descriptor.Size {
			return "", fmt.Errorf("uploaded MSI size mismatch: got %d, want %d", written, descriptor.Size)
		}
	} else if written == 0 {
		return "", errors.New("uploaded MSI is empty")
	}
	if actual := hex.EncodeToString(hasher.Sum(nil)); !strings.EqualFold(actual, descriptor.SHA256) {
		return "", errors.New("uploaded MSI SHA-256 mismatch")
	}
	if err := temporary.Sync(); err != nil {
		return "", err
	}
	if err := temporary.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(temporaryPath, finalPath); err != nil {
		return "", err
	}
	keep = true
	return finalPath, nil
}
