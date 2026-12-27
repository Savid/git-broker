// Package e2e tests git-broker as a whole: the real git, gh and git-broker
// commands, through the gateway, against a fake GitHub, with everything that
// is approved, limited or revoked going through the management API.
package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/internal/changes"
	"github.com/savid/git-broker/internal/gateway"
	"github.com/savid/git-broker/internal/github"
	"github.com/savid/git-broker/internal/machine"
	"github.com/savid/git-broker/internal/server"
	"github.com/savid/git-broker/internal/signing"
	"github.com/savid/git-broker/internal/testutil/fakegithub"
	"github.com/savid/git-broker/pkg/policy"
)

const (
	realToken = "ghp_realtokenofsavid" //nolint:gosec // it opens only the fake GitHub
	email     = "savid@example.com"

	agentIP = "10.0.0.2" // the container
	otherIP = "10.0.0.3" // another machine
	toolIP  = "10.0.0.9" // where savid's own tool runs
)

// binaries holds the git-broker command, built once.
var binaries = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "git-broker-e2e-")
	if err != nil {
		return "", err
	}

	cmd := exec.CommandContext(context.Background(), "go", "build", "-o", dir, "github.com/savid/git-broker/cmd/git-broker")
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")

	if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
		return "", fmt.Errorf("%w: %s", buildErr, out)
	}

	return dir, nil
})

func TestMain(m *testing.M) {
	code := m.Run()

	if dir, err := binaries(); err == nil {
		_ = os.RemoveAll(dir)
	}

	os.Exit(code)
}

type options struct {
	hold      time.Duration
	tokenLife time.Duration
	patience  time.Duration
	keepLog   time.Duration
	// wrap puts something in front of the fake GitHub.
	wrap func(http.Handler) http.Handler
	// more are further git servers.
	more []gateway.Server
}

// lab is a running git-broker with a fake GitHub behind it.
type lab struct {
	t      *testing.T
	github *fakegithub.Server
	broker *broker.Broker
	dir    string

	gateway, manage http.Handler

	mu     sync.Mutex
	offset time.Duration
}

func (l *lab) now() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()

	return time.Now().Add(l.offset)
}

// later moves the clock.
func (l *lab) later(d time.Duration) {
	l.mu.Lock()
	l.offset += d
	l.mu.Unlock()

	if err := l.broker.Sweep(l.t.Context()); err != nil {
		l.t.Fatal(err)
	}
}

func newLab(t *testing.T, opt options) *lab {
	t.Helper()

	if opt.hold == 0 {
		opt.hold = 20 * time.Second
	}

	l := &lab{t: t, dir: t.TempDir()}
	log := slog.New(slog.NewTextHandler(t.Output(), nil))

	for _, dir := range []string{"tokens", "tmp", "repos", "github"} {
		if err := os.Mkdir(filepath.Join(l.dir, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(l.dir, "tokens", "savid"), []byte(realToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var err error
	if l.github, err = fakegithub.New(filepath.Join(l.dir, "github"), map[string]string{"savid": realToken}); err != nil {
		t.Fatal(err)
	}

	for name, private := range map[string]bool{"savid/a": true, "savid/b": true, "savid/open": false} {
		if err = l.github.AddRepo(name, private); err != nil {
			t.Fatal(err)
		}
	}

	upstream := http.Handler(l.github)
	if opt.wrap != nil {
		upstream = opt.wrap(upstream)
	}

	fake := httptest.NewServer(upstream)
	t.Cleanup(fake.Close)

	api, err := url.Parse(fake.URL)
	if err != nil {
		t.Fatal(err)
	}

	if l.broker, err = broker.Open(t.Context(), log, filepath.Join(l.dir, "test.db"), broker.Options{Now: l.now, TokenLife: opt.tokenLife, KeepLog: opt.keepLog}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.broker.Close() })

	signer := signing.Signer{Dir: filepath.Join(l.dir, "keys"), Emails: map[string]string{"github.com": email}}

	manage, err := server.New(log, server.Config{Broker: l.broker, Signer: signer, Machine: machine.ByAddress(), Version: "test", Now: l.now})
	if err != nil {
		t.Fatal(err)
	}

	l.manage = manage

	copies := changes.NewReader(t.Context(), log, filepath.Join(l.dir, "repos"), 0, nil)
	t.Cleanup(copies.Close)

	gh := github.New(github.Config{
		Server: "github.com", Web: api, API: api, Uploads: api.JoinPath("/_uploads"), Tokens: filepath.Join(l.dir, "tokens"), Patience: opt.patience,
	})

	l.gateway = gateway.New(log, gateway.Config{
		Broker: l.broker, Signer: signer, Machine: machine.ByAddress(), URL: "https://example.com", Hold: opt.hold, Temp: filepath.Join(l.dir, "tmp"),
		GitHub: gh, Others: opt.more,
		Changes: copies,
	})

	return l
}

// from makes every request look as if it came from a machine.
func from(ip string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = ip + ":40000"
		h.ServeHTTP(w, r)
	})
}

// login makes a management login that works from the tool's machine.
func (l *lab) login(name string, rights ...broker.Right) string {
	l.t.Helper()

	secret, err := l.broker.AddLogin(l.t.Context(), broker.Login{Name: name, Rights: rights, Machine: toolIP})
	if err != nil {
		l.t.Fatal(err)
	}

	return secret
}

// admin is a login with every right but the log.
func (l *lab) admin() *tool {
	l.t.Helper()

	return &tool{lab: l, ip: toolIP, login: l.login("savid", broker.Approve, broker.Manage, broker.SetLimits, broker.ReadEvents)}
}

// tool is a program that uses the management API.
type tool struct {
	*lab
	ip, login string
}

// call makes one request and returns its status. It decodes the answer into
// into, unless that is nil.
func (c *tool) call(method, path string, body, into any) int {
	c.t.Helper()

	var in io.Reader = http.NoBody

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}

		in = bytes.NewReader(b)
	}

	r := httptest.NewRequestWithContext(c.t.Context(), method, "/api/v1"+path, in)
	r.RemoteAddr = c.ip + ":50000"

	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}

	if c.login != "" {
		r.Header.Set("Authorization", "Bearer "+c.login)
	}

	w := httptest.NewRecorder()
	c.manage.ServeHTTP(w, r)

	if into != nil {
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			c.t.Fatalf("%s %s = %d %s: %v", method, path, w.Code, w.Body, err)
		}
	}

	return w.Code
}

// must makes a request that has to work.
func (c *tool) must(method, path string, body any) {
	c.t.Helper()

	if code := c.call(method, path, body, nil); code/100 != 2 {
		c.t.Fatalf("%s %s = %d", method, path, code)
	}
}

type dict = map[string]any

var noScope policy.Scope

// breakKeys removes an account's signing key, or makes it impossible to save
// one if name is empty.
func (l *lab) breakKeys(name string) {
	l.t.Helper()

	keys := filepath.Join(l.dir, "keys")
	if err := os.RemoveAll(filepath.Join(keys, name)); err != nil {
		l.t.Fatal(err)
	}

	if name == "" {
		if err := os.WriteFile(keys, nil, 0o600); err != nil {
			l.t.Fatal(err)
		}
	}
}

// grants are what the container in these tests may do.
func grants() []dict {
	return []dict{
		{"repos": []string{"github.com/savid/a"}, "can": []string{"read", "pr"}},
		{"repos": []string{"github.com/savid/a"}, "can": []string{"push"}, "branches": []string{"agent/*"}},
		{"can": []string{"sign"}},
		{"repos": []string{"github.com/savid/*"}, "can": []string{"read"}, "publicOnly": true},
		{"repos": []string{"github.com/savid/a"}, "can": []string{"push", "merge", "release", "ci"}, "branches": []string{"main"}, "ask": true},
	}
}

// account creates a service account and returns its login.
func (c *tool) account(name, session string, grants []dict) string {
	c.t.Helper()

	return c.accountWith(name, dict{"name": name, "session": session, "grants": grants})
}

func (c *tool) accountWith(name string, settings dict) string {
	c.t.Helper()

	var out struct {
		Login string `json:"login"`
	}
	if code := c.call(http.MethodPost, "/accounts", settings, &out); code != http.StatusCreated {
		c.t.Fatalf("creating account %s = %d", name, code)
	}

	return out.Login
}

type approval struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Account string `json:"account"`
	Session string `json:"session"`
	Machine string `json:"machine"`
	Exact   bool   `json:"exact"`

	ExtendsBy string `json:"extendsBy"`

	Diff  string `json:"diff"`
	Note  string `json:"note"`
	Needs []struct {
		Action, Repo, Ref, Detail string
	} `json:"needs"`
	Changes []struct {
		Ref, OldCommit, NewCommit string
		RewritesHistory           bool
		Files                     []struct {
			Path                 string
			Additions, Deletions int
		}
	} `json:"changes"`
	Request *struct {
		Method, Path, Body string
	} `json:"request"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// waiting returns the one request that waits, once there is one.
func (c *tool) waiting() approval {
	c.t.Helper()

	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var out struct {
			Approvals []approval `json:"approvals"`
		}

		c.call(http.MethodGet, "/approvals?status=pending", nil, &out)

		if len(out.Approvals) == 1 {
			var one approval

			c.call(http.MethodGet, "/approvals/"+out.Approvals[0].ID, nil, &one)

			return one
		}

		if len(out.Approvals) > 1 {
			c.t.Fatalf("%d requests wait: %+v", len(out.Approvals), out.Approvals)
		}
	}

	c.t.Fatal("no request waits for approval")

	return approval{}
}

// answer decides the one request that waits. forTime is empty for once.
func (c *tool) answer(decision, forTime string) approval {
	c.t.Helper()

	a := c.waiting()

	body := dict{"decision": decision}
	if forTime != "" {
		body["for"] = forTime
	}

	if code := c.call(http.MethodPost, "/approvals/"+a.ID+"/answer", body, nil); code != http.StatusOK {
		c.t.Fatalf("answering %s = %d", a.ID, code)
	}

	return a
}

type event struct {
	ID       int64
	Type     string
	Account  string
	Token    string
	By       string
	Reason   string
	Machine  string
	Approval string
	Status   int
}

// events returns the log, of some types.
func (c *tool) events(types ...string) []event {
	c.t.Helper()

	var out struct{ Events []event }

	query := url.Values{"limit": {"1000"}, "type": types}
	if code := c.call(http.MethodGet, "/events?"+query.Encode(), nil, &out); code != http.StatusOK {
		c.t.Fatalf("reading events = %d", code)
	}

	return out.Events
}

// container is a machine with git, gh and the git-broker command.
type container struct {
	*lab
	home string
	env  []string
}

// container sets one up as an account's machine.
func (l *lab) container(ip, login string) *container {
	l.t.Helper()

	bin, err := binaries()
	if err != nil {
		l.t.Fatal(err)
	}

	srv := httptest.NewTLSServer(from(ip, l.gateway))
	l.t.Cleanup(srv.Close)

	home := l.t.TempDir()
	ca := filepath.Join(home, "ca.pem")
	loginFile := filepath.Join(home, "login")

	for path, content := range map[string][]byte{
		ca:        pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}),
		loginFile: []byte(login + "\n"),
	} {
		if err = os.WriteFile(path, content, 0o600); err != nil {
			l.t.Fatal(err)
		}
	}

	c := &container{lab: l, home: home, env: []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"SSL_CERT_FILE=" + ca, "GIT_PROXY_SSL_CAINFO=" + ca, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1",
	}}

	c.ok("git-broker setup " + srv.URL + " " + loginFile + " && git config --global user.name savid")

	return c
}

// withGH adds gh, or skips the test where there is none. gh talks only to port
// 443, so a proxy brings it from there to the test's server, whose certificate
// is for example.com.
func (c *container) withGH() *container {
	c.t.Helper()

	gh, err := exec.LookPath("gh")
	if err != nil {
		c.t.Skip("gh is not installed")
	}

	port := strings.TrimSpace(c.ok(`git config http.http://github.com/.proxy`))
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "example.com:443" {
			c.t.Errorf("gh went to %s instead of git-broker", r.Host)
			http.Error(w, "not git-broker", http.StatusForbidden)

			return
		}

		up, dialErr := new(net.Dialer).DialContext(r.Context(), "tcp", strings.TrimPrefix(port, "https://"))
		if dialErr != nil {
			http.Error(w, dialErr.Error(), http.StatusBadGateway)

			return
		}
		defer func() { _ = up.Close() }()

		w.WriteHeader(http.StatusOK)

		down, buffered, hijackErr := http.NewResponseController(w).Hijack()
		if hijackErr != nil {
			return
		}
		defer func() { _ = down.Close() }()

		go func() { _, _ = io.Copy(up, buffered) }()

		_, _ = io.Copy(down, up)
	}))
	c.t.Cleanup(proxy.Close)

	script := "#!/bin/sh\nexport HTTPS_PROXY=" + proxy.URL + "; exec git-broker exec " + gh + " \"$@\"\n"
	if err = os.WriteFile(filepath.Join(c.home, "gh"), []byte(script), 0o700); err != nil { //nolint:gosec // a script has to run
		c.t.Fatal(err)
	}

	c.env[0] = strings.Replace(c.env[0], "PATH=", "PATH="+c.home+":", 1)
	c.ok(gh + " config set api_host example.com --host github.com")

	return c
}

// run runs a shell command and returns what it printed.
func (c *container) run(script string) (string, error) {
	cmd := exec.CommandContext(c.t.Context(), "sh", "-c", script)
	cmd.Dir, cmd.Env = c.home, c.env

	out, err := cmd.CombinedOutput()

	return string(out), err
}

func (c *container) ok(script string) string {
	c.t.Helper()

	out, err := c.run(script)
	if err != nil {
		c.t.Fatalf("%s: %v\n%s", script, err, out)
	}

	return out
}

// refused runs a command that has to fail, and checks the reason it shows.
func (c *container) refused(script, reason string) string {
	c.t.Helper()

	out, err := c.run(script)
	if err == nil {
		c.t.Fatalf("%s was allowed:\n%s", script, out)
	}

	if !strings.Contains(out, reason) {
		c.t.Fatalf("%s does not say %q:\n%s", script, reason, out)
	}

	return out
}

type result struct {
	out string
	err error
}

// start runs a command in the background.
func (c *container) start(script string) <-chan result {
	done := make(chan result, 1)

	go func() {
		out, err := c.run(script)
		done <- result{out, err}
	}()

	return done
}

// clone clones savid/a into a and adds a commit.
func (c *container) clone() {
	c.t.Helper()
	c.ok("git clone -q https://github.com/savid/a && cd a && git commit -q --allow-empty -m one")
}
