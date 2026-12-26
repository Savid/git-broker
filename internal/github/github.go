// Package github turns GitHub's git, REST and GraphQL calls into the actions
// that pkg/policy decides on, and talks to GitHub with the real tokens.
//
// It reads what a request would do from the request itself. It lists what it
// understands and refuses the rest, so a call GitHub adds later stays closed
// until someone adds it here.
package github

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	// Found are the repos GitHub named when asked about an ID. The client may
	// not know them.
	Found []string
	// Write describes an API write for whoever approves it.
	Write *Write
}

// Merge names a pull request and the exact commit a merge would take from it.
type Merge struct {
	Repo, Number, Head string
}

// Write is an API write in words a person can check.
type Write struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   string `json:"body,omitempty"`
}

func (c *Call) need(n policy.Need) {
	if !slices.Contains(c.Needs, n) {
		c.Needs = append(c.Needs, n)
	}
}

// RefusedError is a request that no account may make. Its text is safe to log: it
// never quotes the request's own content.
type RefusedError struct{ Reason string }

func (r RefusedError) Error() string { return r.Reason }

func refuse(format string, args ...any) error {
	return RefusedError{fmt.Sprintf(format, args...)}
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
}

// Client holds the real tokens and asks GitHub what a call refers to.
type Client struct {
	Config
	http *http.Client
}

// New returns a client for one GitHub server.
func New(cfg Config) *Client {
	return &Client{Config: cfg, http: &http.Client{
		Timeout: 15 * time.Second,
		// A redirect could carry a token to another host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

var plainName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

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

// Token returns the real token for a call. Each owner can have its own, so
// that GitHub enforces the repo list too. A call that spans two tokens is
// refused, because it would run with only one of them.
func (c *Client) Token(needs []policy.Need) (string, error) {
	token := ""

	for _, n := range needs {
		if n.Repo == "" {
			continue
		}

		owner := strings.Split(n.Repo, "/")[1]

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

// tokens returns every distinct token, for calls that name no owner.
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

		if !slices.Contains(all, t) {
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
	botMention = regexp.MustCompile(`(?i)(^|[^\w/.-])@(dependabot|renovate|mergify|mergifyio|copilot|claude|codex|cursor|coderabbitai|greptileai|github-actions)\b`)
	botCommand = regexp.MustCompile(`(?m)^\s*/[a-z][\w-]*(\s|$)`)
	botName    = regexp.MustCompile(`(?i)^(copilot|copilot-[\w-]+|.*\[bot\])$`)
)

func commandsBot(text string) bool {
	return botMention.MatchString(text) || botCommand.MatchString(text) || botName.MatchString(text)
}
