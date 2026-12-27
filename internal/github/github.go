// Package github turns GitHub's git, REST and GraphQL calls into the actions
// that pkg/policy decides on, and talks to GitHub with the real tokens.
//
// It reads what a request would do from the request itself. It lists what it
// understands and refuses the rest, so a call GitHub adds later stays closed
// until someone adds it here.
package github

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/savid/git-broker/pkg/policy"
)

// Call is what one request would do.
type Call struct {
	Needs []policy.Need
	// Body replaces the request's body, when it was read, so that GitHub gets
	// exactly what was checked.
	Body []byte
	// Push is set for an upload of commits.
	Push *Push
	// Merge is set when the call merges a pull request.
	Merge *Merge
	// Write describes an API write for whoever approves it.
	Write *Write
	// facts are what was looked up for the call, and shown to whoever
	// approves it.
	facts string
}

// Merge names a pull request and the exact commit a merge would take from it.
type Merge struct {
	Repo, Number, Base, Head string
}

// MayRead reports whether the client can read a repo now, without asking. It
// decides what a client learns from an ID.
type MayRead func(ctx context.Context, repo string) (bool, error)

// Write is an API write in words a person can check.
type Write struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   string `json:"body,omitempty"`
}

// maxNeeds bounds what one API call can need, because each repo in it can cost
// a question to GitHub.
const maxNeeds = 20

func (c *Call) tooMuch() error {
	if len(c.Needs) <= maxNeeds {
		return nil
	}

	c.Needs = nil // too long to log

	return refuse("one request can touch up to %d things", maxNeeds)
}

func (c *Call) need(n policy.Need) {
	if !slices.Contains(c.Needs, n) {
		c.Needs = append(c.Needs, n)
	}
}

// RefusedError is a request that no account may make. Its text is safe to log: it
// never quotes the request's own content.
type RefusedError struct {
	Reason string
	// Log is the reason for the log, if the client must not know it.
	Log string
}

func (r RefusedError) Error() string { return r.Reason }

func refuse(format string, args ...any) error {
	return RefusedError{Reason: fmt.Sprintf(format, args...)}
}

// Config says where GitHub is.
type Config struct {
	// Server is the name grants use, such as github.com.
	Server string
	// Web serves git, API the REST and GraphQL APIs, Uploads release files.
	Web, API, Uploads *url.URL
	// Tokens is a directory with one file per repo owner, plus an optional
	// "default" for owners without one.
	Tokens string
	// Patience is how long GitHub can take to start an answer. Zero takes five
	// minutes, which a large push can need.
	Patience time.Duration
}

// Client holds the real tokens and asks GitHub what a call refers to.
type Client struct {
	Config
	// Transport carries what is passed on. It gives up on a GitHub that went
	// quiet.
	Transport *http.Transport

	http *http.Client
}

// New returns a client for one GitHub server.
func New(cfg Config) *Client {
	carry := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: cmp.Or(cfg.Patience, 5*time.Minute),
		// One connection carries many requests, so a dead one has to be found.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second},
	}

	return &Client{Config: cfg, Transport: carry, http: &http.Client{
		Transport: carry,
		Timeout:   15 * time.Second,
		// A redirect could carry a token to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Name is how grants and git addresses name the server.
func (c *Client) Name() string { return c.Server }

// GitAddress is where git is served.
func (c *Client) GitAddress() *url.URL { return c.Web }

// APIAddress is where the REST and GraphQL APIs are.
func (c *Client) APIAddress() *url.URL { return c.API }

// UploadsAddress is where files of a release go.
func (c *Client) UploadsAddress() *url.URL { return c.Uploads }

// RoundTrip carries a request that is passed on.
func (c *Client) RoundTrip(r *http.Request) (*http.Response, error) { return c.Transport.RoundTrip(r) }

var plainName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// repo returns the name grants use for owner/name.
func (c *Client) repo(owner, name string) (string, error) {
	name = strings.TrimSuffix(name, ".git")

	for _, part := range []string{owner, name} {
		if !plainName.MatchString(part) || part == "." || part == ".." {
			return "", refuse("that is not a repo name")
		}
	}

	return strings.ToLower(c.Server + "/" + owner + "/" + name), nil
}

// CheckRepo refuses a name that is not exactly one repo on this server.
func (c *Client) CheckRepo(full string) error {
	parts := strings.Split(full, "/")
	if len(parts) != 3 || parts[0] != c.Server {
		return refuse("that is not a repo name")
	}

	name, err := c.repo(parts[1], parts[2])
	if err == nil && name != full {
		return refuse("that is not a repo name")
	}

	return err
}

// Token returns the real token for a call. Each owner can have its own, so
// that GitHub enforces the repo list too. A call that spans two tokens is
// refused, because it would run with only one of them.
func (c *Client) Token(needs []policy.Need) (string, error) {
	token := ""

	for _, n := range needs {
		if n.Repo == "" {
			continue
		}

		path, here := strings.CutPrefix(n.Repo, c.Server+"/")
		if !here {
			return "", refuse("that repo is on another server")
		}

		owner, _, _ := strings.Cut(path, "/")

		t, err := c.read(owner)
		if errors.Is(err, fs.ErrNotExist) {
			t, err = c.read("default")
		}

		if err != nil {
			return "", fmt.Errorf("no GitHub token for %s: %w", owner, err)
		}

		if token != "" && t != token {
			return "", refuse("one request cannot use two owners' tokens")
		}

		token = t
	}

	if token != "" {
		return token, nil
	}

	all, err := c.tokens()
	if err != nil {
		return "", err
	}

	return all[0], nil
}

// tokens returns every distinct token, the default one first, for calls that
// name no owner.
func (c *Client) tokens() ([]string, error) {
	entries, err := os.ReadDir(c.Tokens)
	if err != nil {
		return nil, fmt.Errorf("GitHub tokens: %w", err)
	}

	var all []string

	for _, e := range entries {
		t, readErr := c.read(e.Name())
		if readErr != nil {
			return nil, fmt.Errorf("GitHub tokens: %w", readErr)
		}

		if e.Name() == "default" {
			all = append([]string{t}, all...)
		} else if !slices.Contains(all, t) {
			all = append(all, t)
		}
	}

	if len(all) == 0 {
		return nil, fmt.Errorf("no GitHub token in %s", c.Tokens)
	}

	return all, nil
}

func (c *Client) read(owner string) (string, error) {
	path := filepath.Join(c.Tokens, owner)

	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}

	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s can be read by other users: run chmod 600", path)
	}

	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", fmt.Errorf("%s is empty", path)
	}

	return token, nil
}

func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s", len(p), p)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// Bots act with their own access, so telling one to do something can go past
// what the account may do. Text that commands one also needs merge access.
var (
	botMention = regexp.MustCompile(`(?i)(^|[\W_])@(dependabot|renovate|mergify|mergifyio|copilot|claude|codex|cursor|coderabbitai|greptileai|github-actions)(\b|_)`)
	botCommand = regexp.MustCompile(`(?m)^[\s\p{Z}\x{feff}]*/[a-z][\w-]*([\s\p{Z}\x{feff}]|$)`)
	botName    = regexp.MustCompile(`(?i)^(copilot|copilot-[\w-]+|.*\[bot\])$`)
)

func commandsBot(text string) bool {
	text = plainText(text)

	return botMention.MatchString(text) || botCommand.MatchString(text) || botName.MatchString(text)
}

// newLines are the other ways to start a line.
var newLines = strings.NewReplacer("\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")

// plainText undoes ways to write a character that GitHub also undoes.
func plainText(text string) string {
	return newLines.Replace(html.UnescapeString(text))
}

// closing matches words that close an issue of a named repo once a pull
// request or a commit with them reaches the default branch.
var closing = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)[\s\p{Z}:*_(\[<"'-]+` +
	`(?:https?://[\w.:-]+/)?([\w.-]+)/([\w.-]+)(?:#|/(?:issues|pull)/)\d`)

// closes returns the other repos whose issues text would link to and close,
// or the first of them if there are too many for one call.
func (c *Client) closes(text, own string) []string {
	var out []string

	for _, m := range closing.FindAllStringSubmatch(plainText(text), -1) {
		if len(out) > maxNeeds {
			break
		}

		if repo, err := c.repo(m[1], m[2]); err == nil && repo != own && !slices.Contains(out, repo) {
			out = append(out, repo)
		}
	}

	return out
}

// needToClose adds what closing other repos' issues takes.
func (c *Call) needToClose(repos []string) {
	for _, repo := range repos {
		// This first, so that a refusal names it.
		c.need(policy.Need{Action: policy.PR, Repo: repo, Detail: "close an issue from another repo"})
		c.need(policy.Need{Action: policy.Read, Repo: repo})
	}
}

// seal ties every need of a write to exactly this request and to what was
// looked up for it, so that a yes to one covers no other.
func (c *Call) seal(parts ...string) {
	id := digest(parts...)
	for i := range c.Needs {
		c.Needs[i].Digest = id
	}
}
