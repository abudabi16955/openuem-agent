package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
