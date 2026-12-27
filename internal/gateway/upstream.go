package gateway

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/savid/git-broker/internal/github"
	"github.com/savid/git-broker/pkg/policy"
)

// Server is one git server behind the gateway: what serving git for it takes.
type Server interface {
	// RoundTripper carries what is passed on.
	http.RoundTripper
	// Name is the host in its git addresses, in lower case, and how grants
	// start: github.com.
	Name() string
	// GitAddress is where it is reached.
	GitAddress() *url.URL
	// CheckRepo refuses a name that is not exactly one repo on this server.
	CheckRepo(repo string) error
	// ReadGit says what a git request would do.
	ReadGit(r *http.Request) (*github.Call, error)
	// Token returns the real token for a call. It never returns one for a repo
	// on another server.
	Token(needs []policy.Need) (string, error)
	// Public reports whether anyone can read a repo. A server that cannot tell
	// returns an error, and the repo counts as private.
	Public(ctx context.Context, repo, token string) (bool, error)
}

// server returns the server with a name, or nil if it is not served.
func (g *Gateway) server(name string) Server { //nolint:ireturn // which one it is depends on the name
	for _, s := range g.servers() {
		if strings.EqualFold(s.Name(), name) {
			return s
		}
	}

	return nil
}

// serverOf returns the server that a repo is on, or nil.
func (g *Gateway) serverOf(repo string) Server { //nolint:ireturn // see server
	name, _, _ := strings.Cut(repo, "/")

	return g.server(name)
}

func (g *Gateway) servers() []Server { return append([]Server{g.GitHub}, g.Others...) }

// served lists the names of the servers.
func (g *Gateway) served() []string {
	var names []string
	for _, s := range g.servers() {
		names = append(names, s.Name())
	}

	return names
}
