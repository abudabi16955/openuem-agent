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
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	openuem_nats "github.com/open-uem/nats"
)

var uploadedMSILock sync.Mutex

// uploadedMSIHTTPClient builds the mTLS client used to download uploaded MSI
// packages. The package API identifies the agent from the agent services
// certificate, so server.cer/server.key must be used; the agent certificate
// configured for NATS is intentionally not used here.
func uploadedMSIHTTPClient(serverCert, serverKey, caCert string) (*http.Client, error) {
	if serverCert == "" || serverKey == "" {
		return nil, errors.New("uploaded MSI download requires the agent services certificate (server.cer/server.key), which is not available yet")
	}
	if caCert == "" {
		return nil, errors.New("uploaded MSI download requires the CA certificate path")
	}
	certificate, err := tls.LoadX509KeyPair(serverCert, serverKey)
	if err != nil {
		return nil, fmt.Errorf("load agent services certificate %s: %w", serverCert, err)
	}
	caPEM, err := os.ReadFile(caCert)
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
	return downloadUploadedInstaller(ctx, client, consoleBaseURL, cacheDir, descriptor.PackageID, descriptor.SHA256, descriptor.Size, ".msi")
}

func downloadUploadedInstaller(ctx context.Context, client *http.Client, consoleBaseURL, cacheDir, packageID, checksum string, size int64, extension string) (string, error) {
	base, err := url.Parse(strings.TrimSuffix(consoleBaseURL, "/"))
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return "", errors.New("trusted console URL must be an absolute HTTPS URL")
	}
	if id, err := uuid.Parse(packageID); err != nil || id == uuid.Nil || id.String() != packageID {
		return "", errors.New("uploaded installer descriptor has an invalid package ID")
	}
	if hash, err := hex.DecodeString(checksum); err != nil || len(hash) != sha256.Size || size < 0 || size == math.MaxInt64 {
		return "", errors.New("uploaded installer descriptor is incomplete")
	}
	downloadURL := *base
	downloadURL.Path = "/api/v1/packages/download/" + url.PathEscape(packageID)
	downloadURL.RawQuery = ""
	downloadURL.Fragment = ""
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download uploaded installer: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download uploaded installer: unexpected HTTP status %d", resp.StatusCode)
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", err
	}
	finalPath := filepath.Join(cacheDir, packageID+extension)
	temporary, err := os.CreateTemp(cacheDir, packageID+"-*.partial")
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
	if size > 0 {
		body = io.LimitReader(resp.Body, size+1)
	}
	written, err := io.Copy(io.MultiWriter(temporary, hasher), body)
	if err != nil {
		return "", fmt.Errorf("write uploaded installer: %w", err)
	}
	if size > 0 {
		if written != size {
			return "", fmt.Errorf("uploaded installer size mismatch: got %d, want %d", written, size)
		}
	} else if written == 0 {
		return "", errors.New("uploaded installer is empty")
	}
	if actual := hex.EncodeToString(hasher.Sum(nil)); !strings.EqualFold(actual, checksum) {
		return "", errors.New("uploaded installer SHA-256 mismatch")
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
