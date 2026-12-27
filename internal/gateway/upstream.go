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
	// Name is the host in its git addresses, and how grants start: github.com.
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
	// Public reports whether anyone can read a repo.
	Public(ctx context.Context, repo, token string) (bool, error)
}

// API is a server whose API is served too, at the gateway's own address. The
// gateway's answers to it have GitHub's shape.
type API interface {
	Server
	// APIAddress is where the API is, and UploadsAddress where files of a
	// release go.
	APIAddress() *url.URL
	UploadsAddress() *url.URL
	ReadREST(r *http.Request, mayRead github.MayRead) (*github.Call, error)
	ReadGraphQL(ctx context.Context, body []byte, mayRead github.MayRead) (*github.Call, error)
	// MergeFiles returns what a merge would change, and what it cannot show.
	MergeFiles(ctx context.Context, m github.Merge, token string) (files []github.ChangedFile, missing string, err error)
}

// server returns the server with a name, or nil if it is not served.
func (g *Gateway) server(name string) Server { //nolint:ireturn // which one it is depends on the name
	for _, s := range g.Servers {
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

// served lists the names of the servers.
func (g *Gateway) served() []string {
	names := make([]string, len(g.Servers))
	for i, s := range g.Servers {
		names[i] = s.Name()
	}

	return names
}
