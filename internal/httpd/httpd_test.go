package httpd_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/httpd"
)

// write saves a new certificate, dated age ago.
func write(t *testing.T, dir, name string, age time.Duration) (cert, key string) {
	t.Helper()

	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotAfter: time.Now().Add(time.Hour)}

	der, err := x509.CreateCertificate(rand.Reader, template, template, private.Public(), private)
	if err != nil {
		t.Fatal(err)
	}

	pkcs8, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}

	cert, key = filepath.Join(dir, "cert"), filepath.Join(dir, "key")

	for path, block := range map[string]*pem.Block{key: {Type: "PRIVATE KEY", Bytes: pkcs8}, cert: {Type: "CERTIFICATE", Bytes: der}} {
		if err = os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err = os.Chtimes(cert, time.Now(), time.Now().Add(-age)); err != nil {
		t.Fatal(err)
	}

	return cert, key
}

func TestCertificateIsReadAgain(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	var log bytes.Buffer

	load := func(cert, key string) (*httpd.Certificate, error) {
		return httpd.LoadCertificate(slog.New(slog.NewTextHandler(&log, nil)), cert, key)
	}

	cert, err := load(write(t, dir, "old", time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- httpd.New(slog.New(slog.DiscardHandler), "test", http.NotFoundHandler(), cert).Serve(ctx, ln)
	}()

	name := func() string {
		conn, dialErr := (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}).DialContext(t.Context(), "tcp", ln.Addr().String()) //nolint:gosec // it looks at the certificate itself
		if dialErr != nil {
			t.Fatal(dialErr)
		}
		defer func() { _ = conn.Close() }()

		return conn.(*tls.Conn).ConnectionState().PeerCertificates[0].Subject.CommonName //nolint:errcheck,forcetypeassert // a tls.Dialer's
	}

	if got := name(); got != "old" {
		t.Errorf("serves %s", got)
	}

	path, _ := write(t, dir, "new", 0)

	if got := name(); got != "new" {
		t.Errorf("serves %s after a renewal", got)
	}

	// A renewal that is half done leaves the last good one.
	if err = os.WriteFile(path, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := name(); got != "new" {
		t.Errorf("serves %s during a renewal", got)
	}

	cancel()

	if err = <-done; err != nil {
		t.Error(err)
	}

	// Someone has to hear of both before the old one runs out.
	if !strings.Contains(log.String(), "cannot be read") || !strings.Contains(log.String(), "runs out soon") {
		t.Errorf("logged %q", log.String())
	}
}
