package agent

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

type uploadedMSITestCert struct {
	certPEM []byte
	keyPEM  []byte
}

func createUploadedMSITestCA(t *testing.T) (*x509.Certificate, *rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "OpenUEM Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA: %v", err)
	}
	return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func createUploadedMSITestCert(t *testing.T, ca *x509.Certificate, caKey *rsa.PrivateKey, serial int64, commonName string, serverIP bool) uploadedMSITestCert {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if serverIP {
		template.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return uploadedMSITestCert{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
	}
}

func TestUploadedMSIClientPresentsAgentServicesCertificate(t *testing.T) {
	ca, caKey, caPEM := createUploadedMSITestCA(t)
	data := []byte("valid-msi")
	descriptor := descriptorFor(data)
	clientCN := make(chan string, 4)

	serverCert := createUploadedMSITestCert(t, ca, caKey, 9101, "console.openuem.test", true)
	serverTLS, err := tls.X509KeyPair(serverCert.certPEM, serverCert.keyPEM)
	if err != nil {
		t.Fatalf("load server key pair: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cn := ""
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			cn = r.TLS.PeerCertificates[0].Subject.CommonName
		}
		clientCN <- cn
		_, _ = w.Write(data)
	}))
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{serverTLS},
		ClientAuth:   tls.RequestClientCert,
		MinVersion:   tls.VersionTLS12,
	}
	server.StartTLS()
	defer server.Close()

	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	serviceCert := createUploadedMSITestCert(t, ca, caKey, 9102, "OpenUEM Agent Services", false)
	certPath := filepath.Join(dir, "server.cer")
	keyPath := filepath.Join(dir, "server.key")
	if err := os.WriteFile(certPath, serviceCert.certPEM, 0o600); err != nil {
		t.Fatalf("write certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, serviceCert.keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}

	client, err := uploadedMSIHTTPClient(certPath, keyPath, caPath)
	if err != nil {
		t.Fatalf("uploadedMSIHTTPClient: %v", err)
	}
	if _, err := downloadUploadedMSI(context.Background(), client, server.URL, t.TempDir(), descriptor); err != nil {
		t.Fatalf("downloadUploadedMSI: %v", err)
	}

	select {
	case cn := <-clientCN:
		if cn != "OpenUEM Agent Services" {
			t.Fatalf("package API client certificate CN = %q, want %q", cn, "OpenUEM Agent Services")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("package API server did not receive a request")
	}
}

func TestUploadedMSIClientReportsMissingAgentServicesCertificate(t *testing.T) {
	dir := t.TempDir()
	_, err := uploadedMSIHTTPClient(filepath.Join(dir, "server.cer"), filepath.Join(dir, "server.key"), filepath.Join(dir, "ca.pem"))
	if err == nil {
		t.Fatalf("expected an error when the agent services certificate is missing")
	}
	if !strings.Contains(err.Error(), "agent services certificate") {
		t.Fatalf("expected a clear agent services certificate error, got: %v", err)
	}
}
