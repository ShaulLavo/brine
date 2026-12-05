//go:build linux && smoke

package smoke

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// authority is a throwaway CA limited by name constraints to one DNS subtree,
// so trusting it on a disposable VM cannot vouch for any real name.
type authority struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
	keyPEM  []byte
}

func newAuthority(t *testing.T, name, permitted string, maxPathLen int) authority {
	t.Helper()
	template := &x509.Certificate{
		Subject:                     pkix.Name{CommonName: name},
		IsCA:                        true,
		BasicConstraintsValid:       true,
		MaxPathLen:                  maxPathLen,
		MaxPathLenZero:              maxPathLen == 0,
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{permitted},
	}
	return sign(t, template, nil)
}

func (a authority) issue(t *testing.T, dns string) authority {
	t.Helper()
	template := &x509.Certificate{
		Subject:     pkix.Name{CommonName: dns},
		DNSNames:    []string{dns},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	return sign(t, template, &a)
}

func sign(t *testing.T, template *x509.Certificate, parent *authority) authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		t.Fatal(err)
	}
	template.SerialNumber = serial
	template.NotBefore = time.Now().Add(-time.Hour)
	template.NotAfter = time.Now().Add(10 * 24 * time.Hour)
	issuer, signer := template, key
	if parent != nil {
		issuer, signer = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	recordSecret(t, keyPEM)
	return authority{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  keyPEM,
	}
}

func (a authority) write(t *testing.T, dir, base string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, base+".crt"), a.certPEM, 0o644)
	writeFile(t, filepath.Join(dir, base+".key"), a.keyPEM, 0o644)
}

func writeFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	// #nosec G703 -- Writes harness-generated files under the test work directory.
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}
