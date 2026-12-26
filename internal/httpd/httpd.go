// Package httpd runs git-broker's two HTTP servers: request IDs, an access
// log, TLS and graceful shutdown.
package httpd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// shutdownTimeout is how long running requests get to finish. It outlasts the
// write timeout of an event stream.
const shutdownTimeout = 10 * time.Second

// Server serves one handler on one address.
type Server struct {
	log  *slog.Logger
	name string
	http *http.Server
}

// New returns a server. name tells the two apart in the log. A nil cert serves
// plain HTTP.
func New(log *slog.Logger, name string, h http.Handler, cert *Certificate) *Server {
	// Every line logged inside a request carries that request's ID.
	log = Logger(log)
	s := &Server{log: log, name: name, http: &http.Server{
		Handler:           withRequestID(accessLog(log, h)),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		// No WriteTimeout: clones, held requests and event streams last.
	}}

	if cert != nil {
		s.http.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cert.get}
	}

	return s
}

// Logger adds the request's ID to every line logged with its context.
func Logger(log *slog.Logger) *slog.Logger {
	if _, ok := log.Handler().(requestIDHandler); ok {
		return log
	}

	return slog.New(requestIDHandler{log.Handler()})
}

// OnShutdown runs fn when the server starts to shut down, so that streams end.
func (s *Server) OnShutdown(fn func()) { s.http.RegisterOnShutdown(fn) }

// Serve serves on ln until ctx is cancelled, then shuts down gracefully.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	s.log.InfoContext(ctx, "serving", "server", s.name, "addr", ln.Addr().String(), "tls", s.http.TLSConfig != nil)

	served := make(chan error, 1)

	go func() {
		if s.http.TLSConfig != nil {
			served <- s.http.ServeTLS(ln, "", "")
		} else {
			served <- s.http.Serve(ln)
		}
	}()

	select {
	case serveErr := <-served:
		return fmt.Errorf("%s: %w", s.name, serveErr)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	// A clone can outlast the wait. Then it is cut off.
	if err := s.http.Shutdown(shutdownCtx); errors.Is(err, context.DeadlineExceeded) {
		s.log.WarnContext(ctx, "cutting off requests that did not finish", "server", s.name)

		_ = s.http.Close()
	} else if err != nil {
		return fmt.Errorf("%s: shutdown: %w", s.name, err)
	}

	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("%s: %w", s.name, err)
	}

	s.log.InfoContext(ctx, "stopped", "server", s.name)

	return nil
}

// Certificate is a TLS certificate that is read again when its file changes,
// so that renewing it needs no restart.
type Certificate struct {
	log               *slog.Logger
	certFile, keyFile string

	mu     sync.Mutex
	loaded *tls.Certificate
	at     time.Time // the file's time when it was read
	// problem is what was last logged about it, and when.
	problem string
	warned  time.Time
}

const (
	// expiresSoon is when to start warning that a certificate runs out.
	expiresSoon = 14 * 24 * time.Hour
	warnEvery   = time.Hour
)

// LoadCertificate reads a certificate and its key from PEM files.
func LoadCertificate(log *slog.Logger, certFile, keyFile string) (*Certificate, error) {
	c := &Certificate{log: log, certFile: certFile, keyFile: keyFile}
	_, err := c.get(nil)

	return c, err
}

func (c *Certificate) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	info, err := os.Stat(c.certFile)
	if err == nil && (c.loaded == nil || !info.ModTime().Equal(c.at)) {
		var pair tls.Certificate

		if pair, err = tls.LoadX509KeyPair(c.certFile, c.keyFile); err == nil {
			c.loaded, c.at = &pair, info.ModTime()
		}
	}

	if c.loaded == nil {
		return nil, fmt.Errorf("certificate: %w", err)
	}

	c.warn(err)

	// A renewal can be half written: keep the old one until it is whole.
	return c.loaded, nil
}

// warn says that the certificate needs someone's attention: at once when
// something new is wrong with it, and then every hour.
func (c *Certificate) warn(err error) {
	problem := ""
	if time.Until(c.loaded.Leaf.NotAfter) < expiresSoon {
		problem = "the certificate runs out soon"
	}

	if err != nil {
		problem = "the new certificate cannot be read, so the old one stays in use: " + err.Error()
	}

	if problem == "" || problem == c.problem && time.Since(c.warned) < warnEvery {
		return
	}

	c.problem, c.warned = problem, time.Now()
	c.log.Error(problem, "expires", c.loaded.Leaf.NotAfter)
}
