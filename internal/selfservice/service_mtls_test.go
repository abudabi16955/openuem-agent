package selfservice

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testCertificate struct {
	certPEM []byte
	keyPEM  []byte
	cert    *x509.Certificate
}

func writeTestCertificate(t *testing.T, certPath, keyPath string, cert testCertificate) {
	t.Helper()
	if err := os.WriteFile(certPath, cert.certPEM, 0o600); err != nil {
		t.Fatalf("write certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, cert.keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
}

func createTestCA(t *testing.T) (*x509.Certificate, *rsa.PrivateKey, []byte) {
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

func createTestCertificate(t *testing.T, ca *x509.Certificate, caKey *rsa.PrivateKey, serial int64, commonName string, serverIP bool) testCertificate {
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
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return testCertificate{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		cert:    cert,
	}
}

// startPackageAPIServer starts a TLS server that mirrors the console: it
// requests but does not verify the client certificate, and records the client
// certificate CN presented on the package API request.
func startPackageAPIServer(t *testing.T, ca *x509.Certificate, caKey *rsa.PrivateKey) (*httptest.Server, <-chan string) {
	t.Helper()
	serverCert := createTestCertificate(t, ca, caKey, 9001, "console.openuem.test", true)
	serverTLS, err := tls.X509KeyPair(serverCert.certPEM, serverCert.keyPEM)
	if err != nil {
		t.Fatalf("load server key pair: %v", err)
	}

	clientCN := make(chan string, 4)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cn := ""
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			cn = r.TLS.PeerCertificates[0].Subject.CommonName
		}
		clientCN <- cn
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{serverTLS},
		ClientAuth:   tls.RequestClientCert,
		MinVersion:   tls.VersionTLS12,
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, clientCN
}

func TestSelfServiceUsesAgentServicesCertificateForPackageAPI(t *testing.T) {
	ca, caKey, caPEM := createTestCA(t)
	server, clientCN := startPackageAPIServer(t, ca, caKey)

	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	serverCertPath := filepath.Join(dir, "server.cer")
	serverKeyPath := filepath.Join(dir, "server.key")
	writeTestCertificate(t, serverCertPath, serverKeyPath, createTestCertificate(t, ca, caKey, 9002, "OpenUEM Agent Services", false))

	svc, err := NewService(ServiceConfig{
		BaseDir:        t.TempDir(),
		ConsoleBaseURL: server.URL,
		ServerCert:     serverCertPath,
		ServerKey:      serverKeyPath,
		CACert:         caPath,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Stop()

	if err := svc.SyncCatalog(); err != nil {
		t.Fatalf("SyncCatalog: %v", err)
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

func TestSelfServiceReloadsPackageClientAfterCertificateProvisioning(t *testing.T) {
	ca, caKey, caPEM := createTestCA(t)
	server, clientCN := startPackageAPIServer(t, ca, caKey)

	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	serverCertPath := filepath.Join(dir, "server.cer")
	serverKeyPath := filepath.Join(dir, "server.key")

	svc, err := NewService(ServiceConfig{
		BaseDir:        t.TempDir(),
		ConsoleBaseURL: server.URL,
		ServerCert:     serverCertPath,
		ServerKey:      serverKeyPath,
		CACert:         caPath,
	})
	if err != nil {
		t.Fatalf("NewService without certificate must not fail: %v", err)
	}
	defer svc.Stop()

	if err := svc.SyncCatalog(); err == nil {
		t.Fatalf("expected catalog sync to fail before the certificate is provisioned")
	}

	writeTestCertificate(t, serverCertPath, serverKeyPath, createTestCertificate(t, ca, caKey, 9003, "OpenUEM Agent Services", false))
	if err := svc.ReloadPackageHTTPClient(); err != nil {
		t.Fatalf("ReloadPackageHTTPClient: %v", err)
	}
	if err := svc.SyncCatalog(); err != nil {
		t.Fatalf("SyncCatalog after reload: %v", err)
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
