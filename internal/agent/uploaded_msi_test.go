package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	openuem_nats "github.com/open-uem/nats"
)

func descriptorFor(data []byte) openuem_nats.UploadedMSIPackage {
	sum := sha256.Sum256(data)
	return openuem_nats.UploadedMSIPackage{PackageID: "df85a1a1-d4de-4ad1-b6df-feca970349d0", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
}

func TestDownloadUploadedMSIVerifiesAndAtomicallyCaches(t *testing.T) {
	data := []byte("valid-msi")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/packages/download/df85a1a1-d4de-4ad1-b6df-feca970349d0" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	cache := t.TempDir()
	path, err := downloadUploadedMSI(context.Background(), server.Client(), server.URL, cache, descriptorFor(data))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(path) != ".msi" {
		t.Fatalf("unexpected cache path: %s", path)
	}
	actual, err := os.ReadFile(path)
	if err != nil || string(actual) != string(data) {
		t.Fatalf("bad cached MSI: %q, %v", actual, err)
	}
	partials, _ := filepath.Glob(filepath.Join(cache, "*.partial"))
	if len(partials) != 0 {
		t.Fatalf("partial files remain: %v", partials)
	}
}

func TestDownloadUploadedMSIRejectsMismatchRedirectAndTimeout(t *testing.T) {
	data := []byte("payload")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(data) }))
	defer server.Close()
	descriptor := descriptorFor(data)
	descriptor.SHA256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cache := t.TempDir()
	if _, err := downloadUploadedMSI(context.Background(), server.Client(), server.URL, cache, descriptor); err == nil {
		t.Fatal("expected hash mismatch")
	}
	descriptor = descriptorFor(data)
	descriptor.Size++
	if _, err := downloadUploadedMSI(context.Background(), server.Client(), server.URL, cache, descriptor); err == nil {
		t.Fatal("expected size mismatch")
	}

	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.test/evil", http.StatusFound)
	}))
	defer redirect.Close()
	client := redirect.Client()
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	if _, err := downloadUploadedMSI(context.Background(), client, redirect.URL, cache, descriptorFor(data)); err == nil {
		t.Fatal("expected redirect rejection")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	if _, err := downloadUploadedMSI(ctx, server.Client(), server.URL, cache, descriptorFor(data)); err == nil {
		t.Fatal("expected timeout")
	}
}

func TestDownloadUploadedMSIAcceptsUnknownSizeWhenHashMatches(t *testing.T) {
	data := []byte("valid-msi")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(data) }))
	defer server.Close()
	descriptor := descriptorFor(data)
	descriptor.Size = 0
	cache := t.TempDir()
	path, err := downloadUploadedMSI(context.Background(), server.Client(), server.URL, cache, descriptor)
	if err != nil {
		t.Fatalf("unknown size with valid hash must be accepted: %v", err)
	}
	actual, err := os.ReadFile(path)
	if err != nil || string(actual) != string(data) {
		t.Fatalf("bad cached MSI: %q, %v", actual, err)
	}
}

func TestDownloadUploadedMSIRejectsInvalidPackageID(t *testing.T) {
	data := []byte("valid-msi")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(data) }))
	defer server.Close()
	descriptor := descriptorFor(data)
	descriptor.PackageID = "../escape"
	if _, err := downloadUploadedMSI(context.Background(), server.Client(), server.URL, t.TempDir(), descriptor); err == nil {
		t.Fatal("expected invalid package ID to be rejected")
	}
}

type recordingRoundTripper struct {
	requestURL string
}

func (r *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.requestURL = req.URL.String()
	return nil, errors.New("recorded request")
}

func TestUploadedMSIConsoleURL(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{name: "derives from NATS servers", cfg: Config{NATSServers: "nats://192.168.1.140:4222"}, want: "https://192.168.1.140:1323"},
		{name: "configured ConsoleURL wins", cfg: Config{ConsoleURL: "https://console.example.com:1323", NATSServers: "nats://192.168.1.140:4222"}, want: "https://console.example.com:1323"},
		{name: "nothing configured stays empty", cfg: Config{}, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := uploadedMSIConsoleURL(tc.cfg); got != tc.want {
				t.Fatalf("uploadedMSIConsoleURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUploadedMSIDownloadUsesDerivedConsoleURL(t *testing.T) {
	data := []byte("valid-msi")
	transport := &recordingRoundTripper{}
	client := &http.Client{Transport: transport}
	base := uploadedMSIConsoleURL(Config{NATSServers: "nats://192.168.1.140:4222"})
	if _, err := downloadUploadedMSI(context.Background(), client, base, t.TempDir(), descriptorFor(data)); err == nil {
		t.Fatal("expected recorded transport error")
	}
	want := "https://192.168.1.140:1323/api/v1/packages/download/df85a1a1-d4de-4ad1-b6df-feca970349d0"
	if transport.requestURL != want {
		t.Fatalf("download URL = %q, want %q", transport.requestURL, want)
	}
}

func TestUploadedMSIConsoleURLFailsClosedWithoutConfig(t *testing.T) {
	_, err := downloadUploadedMSI(context.Background(), http.DefaultClient, uploadedMSIConsoleURL(Config{}), t.TempDir(), descriptorFor([]byte("valid-msi")))
	if err == nil || err.Error() != "trusted console URL must be an absolute HTTPS URL" {
		t.Fatalf("expected fail-closed URL validation, got %v", err)
	}
}
