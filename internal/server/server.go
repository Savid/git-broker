// Package server serves the management API that api/openapi.yaml describes.
//
// It has an address of its own and its own logins. Service accounts cannot use
// it: their logins and tokens are not management logins.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/ogen-go/ogen/ogenerrors"

	"github.com/savid/git-broker/api"
	"github.com/savid/git-broker/api/rest"
	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/internal/machine"
	"github.com/savid/git-broker/internal/signing"
)

// Config holds what the management API needs.
type Config struct {
	Broker  *broker.Broker
	Signer  signing.Signer
	Machine machine.Namer
	// Version is reported by the health endpoint.
	Version string
	// Now returns the current time; nil takes time.Now. Tests set it.
	Now func() time.Time
}

// Server is the management API's handler.
type Server struct {
	http.Handler
	stop func()
}

// New returns the handler for the generated API and its spec.
func New(log *slog.Logger, cfg Config) (*Server, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	shutdown := make(chan struct{})
	ops := &operations{Config: cfg, log: log, shutdown: shutdown}

	generated, err := rest.NewServer(
		ops, ops,
		rest.WithErrorHandler(ops.handleError),
		rest.WithNotFound(func(w http.ResponseWriter, _ *http.Request) {
			writeProblem(w, problem(http.StatusNotFound, "no such API route"))
		}),
		rest.WithMethodNotAllowed(func(w http.ResponseWriter, _ *http.Request, allowed string) {
			w.Header().Set("Allow", allowed)
			writeProblem(w, problem(http.StatusMethodNotAllowed, ""))
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("api: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/", withStreamDeadlines(generated))
	mux.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(api.Spec)
	})

	return &Server{Handler: secure(withRemoteAddr(mux)), stop: sync.OnceFunc(func() { close(shutdown) })}, nil
}

// Stop ends the event streams, so that the daemon can shut down.
func (s *Server) Stop() { s.stop() }

// maxRequest is far more than any account's grants take.
const maxRequest = 1 << 20

// secure keeps answers out of caches and pages.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")

		r.Body = http.MaxBytesReader(w, r.Body, maxRequest)
		next.ServeHTTP(w, r)
	})
}

type (
	remoteAddrKey struct{}
	loginKey      struct{}
)

// withRemoteAddr passes the client's address on to HandleLogin, which gets no
// request.
func withRemoteAddr(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), remoteAddrKey{}, r.RemoteAddr)))
	})
}

// caller is the login that makes a request.
type caller struct {
	broker.Login
	secret string
}

func callerOf(ctx context.Context) caller {
	c, _ := ctx.Value(loginKey{}).(caller)

	return c
}

var errRight = errors.New("this login may not do that")

// HandleLogin checks a management login: that it exists, that it comes from
// its own machine, and that it has the right the spec asks for.
func (a *operations) HandleLogin(ctx context.Context, _ rest.OperationName, t rest.Login) (context.Context, error) {
	addr, _ := ctx.Value(remoteAddrKey{}).(string)

	name, err := a.Machine.Name(ctx, addr)
	if err != nil {
		a.log.WarnContext(ctx, "unknown machine", "error", err)

		return ctx, broker.ErrUnauthenticated
	}

	login, err := a.Broker.AuthenticateLogin(ctx, t.Token, name)
	if err != nil {
		return ctx, err
	}

	for _, role := range t.Roles {
		if !slices.Contains(login.Rights, broker.Right(role)) {
			return ctx, fmt.Errorf("%w: it needs the %s right", errRight, role)
		}
	}

	return context.WithValue(ctx, loginKey{}, caller{login, t.Token}), nil
}

// handleError answers the errors ogen keeps from NewError, such as a response
// that failed to encode, as problems.
func (a *operations) handleError(ctx context.Context, w http.ResponseWriter, _ *http.Request, err error) {
	code := ogenerrors.ErrorCode(err)
	if code >= http.StatusInternalServerError {
		a.log.ErrorContext(ctx, "api request failed", "error", err)
		writeProblem(w, problem(code, ""))

		return
	}

	writeProblem(w, problem(code, err.Error()))
}

func writeProblem(w http.ResponseWriter, p *rest.ProblemStatusCode) {
	body, err := p.Response.MarshalJSON()
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.StatusCode)
	_, _ = w.Write(body)
}
