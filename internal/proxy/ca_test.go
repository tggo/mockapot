package proxy

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrCreateMakesAndReloadsCA(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	ca, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !ca.Cert.IsCA || ca.Cert.Subject.Organization[0] != "mockapot" {
		t.Errorf("cert = %+v", ca.Cert.Subject)
	}
	st, err := os.Stat(filepath.Join(dir, "ca-key.pem"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v, mode %v (want 0600)", err, st)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".gitignore")); string(b) != "*\n" {
		t.Errorf(".gitignore = %q", b)
	}
	again, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !ca.Cert.Equal(again.Cert) {
		t.Error("second load made a new CA instead of reusing the files")
	}
}

func TestLoadOrCreateRejectsBrokenFiles(t *testing.T) {
	good := t.TempDir()
	if _, err := LoadOrCreate(good); err != nil {
		t.Fatal(err)
	}
	certPEM, _ := os.ReadFile(filepath.Join(good, "ca.pem"))
	keyPEM, _ := os.ReadFile(filepath.Join(good, "ca-key.pem"))
	garbageCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")})
	garbageKey := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("junk")})

	cases := []struct {
		name      string
		cert, key []byte // nil key = key file missing
		wantErr   string
	}{
		{"cert not PEM", []byte("hello"), keyPEM, "not PEM"},
		{"key not PEM", certPEM, []byte("hello"), "not PEM"},
		{"cert bad DER", garbageCert, keyPEM, "x509"},
		{"key bad DER", certPEM, garbageKey, "EC"},
		{"key file missing", certPEM, nil, "no such file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			os.WriteFile(filepath.Join(dir, "ca.pem"), c.cert, 0o644)
			if c.key != nil {
				os.WriteFile(filepath.Join(dir, "ca-key.pem"), c.key, 0o600)
			}
			_, err := LoadOrCreate(dir)
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, c.wantErr)
			}
		})
	}
}

func TestLoadOrCreateUnwritableDir(t *testing.T) {
	// the parent is a file, so MkdirAll must fail
	f := filepath.Join(t.TempDir(), "file")
	os.WriteFile(f, nil, 0o644)
	if _, err := LoadOrCreate(filepath.Join(f, "ca")); err == nil {
		t.Fatal("want an error when the CA dir cannot be created")
	}
}

func TestLeafSignedByCAForNameAndIP(t *testing.T) {
	ca, err := LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)

	for _, host := range []string{"api.example.com", "127.0.0.1"} {
		l, err := ca.Leaf(host)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(l.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: host}); err != nil {
			t.Errorf("leaf for %s does not verify against the CA: %v", host, err)
		}
		again, _ := ca.Leaf(host)
		if again != l {
			t.Errorf("leaf for %s was not cached", host)
		}
	}
	a, _ := ca.Leaf("a.example.com")
	b, _ := ca.Leaf("b.example.com")
	if a == b {
		t.Error("different hosts share a certificate")
	}
}
