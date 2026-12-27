// Command git-broker is what a service account's machine runs. It says who it
// is and fetches tokens for git, gh and signing. It decides nothing, so an
// agent that changes it gains nothing.
//
//	git-broker setup URL LOGIN_FILE    point git and gh on this machine at git-broker
//	credential get          for git: its login
//	git-broker -Y sign ...             for git: sign a commit
//	git-broker token [-only JSON] [-for 30m]
//	git-broker ask REPO ACTION...      ask ahead, such as: ask savid/a merge:main push:main
//	git-broker exec GH ARGS...         run gh with its login set
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// github is the server that gh talks to, and the one meant by a repo without
// a server.
const github = "github.com"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx, os.Args[1:], os.Stdout)

	stop()

	if err != nil {
		fmt.Fprintln(os.Stderr, "git-broker:", strings.TrimPrefix(err.Error(), "git-broker: "))
		os.Exit(1)
	}
}

var errUsage = errors.New("want setup, credential, token, ask, exec or -Y sign")

func run(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}

	if args[0] == "setup" {
		return setup(ctx, args[1:], stdout)
	}

	// Git also checks signatures with the program it signs with.
	if args[0] == "-Y" && (len(args) < 2 || args[1] != "sign") {
		return pass(ctx, "ssh-keygen", args...)
	}

	c, err := load()
	if err != nil {
		return err
	}

	switch args[0] {
	case "credential":
		return c.credential(ctx, args[1:], stdout)
	case "token":
		return c.token(ctx, args[1:], stdout)
	case "ask":
		return c.ask(ctx, args[1:], stdout)
	case "exec":
		return c.exec(ctx, args[1:])
	case "-Y":
		return c.sign(ctx, args[len(args)-1])
	}

	return errUsage
}

// client is this machine's way to git-broker.
type client struct {
	URL       string `json:"url"`
	LoginFile string `json:"loginFile"`
	// Servers are the git servers that setup found behind git-broker. It is
	// left out for GitHub alone.
	Servers []string `json:"servers,omitempty"`
}

// servers returns the git servers that go through git-broker.
func (c client) servers() []string {
	if len(c.Servers) == 0 {
		return []string{github}
	}

	return c.Servers
}

func configFile() (string, error) {
	dir, err := os.UserConfigDir()

	return filepath.Join(dir, "git-broker", "client.json"), err
}

func load() (client, error) {
	var c client

	path, err := configFile()
	if err != nil {
		return c, err
	}

	b, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("run git-broker setup first: %w", err)
	}

	return c, json.Unmarshal(b, &c)
}

type token struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// call makes one request and returns the answer, or git-broker's reason.
func (c client) call(ctx context.Context, method, path, secret string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.URL+"/broker/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+secret)

	res, err := http.DefaultClient.Do(req) //nolint:gosec // the address its own setup saved
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()

	answer, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		var why struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(answer, &why) != nil || why.Message == "" {
			why.Message = res.Status
		}

		return nil, errors.New(why.Message)
	}

	return answer, nil
}

func (c client) newToken(ctx context.Context, body []byte) (token, error) {
	var t token

	login, err := os.ReadFile(c.LoginFile)
	if err != nil {
		return t, fmt.Errorf("login: %w", err)
	}

	answer, err := c.call(ctx, http.MethodPost, "token", strings.TrimSpace(string(login)), body)
	if err != nil {
		return t, err
	}

	return t, json.Unmarshal(answer, &t)
}

func cacheFile() (string, error) {
	dir, err := os.UserCacheDir()

	return filepath.Join(dir, "git-broker", "token.json"), err
}

// current returns the kept token while it works, and a new one from five
// minutes before it ends: git gives up if a token dies in the middle of a push.
func (c client) current(ctx context.Context) (token, error) {
	path, err := cacheFile()
	if err != nil {
		return token{}, err
	}

	var kept token
	if b, readErr := os.ReadFile(path); readErr == nil && json.Unmarshal(b, &kept) == nil && time.Until(kept.ExpiresAt) > 5*time.Minute {
		if _, err = c.call(ctx, http.MethodGet, "token", kept.Token, nil); err == nil {
			return kept, nil
		}
	}

	return c.renew(ctx, path)
}

func (c client) renew(ctx context.Context, path string) (token, error) {
	t, err := c.newToken(ctx, nil)
	if err != nil {
		return t, err
	}

	return t, writeJSON(path, t)
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}

	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	return os.WriteFile(path, b, 0o600)
}

// credential is git's credential helper:
// https://git-scm.com/docs/gitcredentials
func (c client) credential(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 1 && args[0] == "erase" { // git was refused with it
		path, err := cacheFile()
		if err != nil {
			return err
		}

		if err = os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			return err
		}

		return nil
	}

	if len(args) != 1 || args[0] != "get" {
		return nil // git may add more operations, and says to ignore them
	}

	t, err := c.current(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "username=git-broker\npassword=%s\npassword_expiry_utc=%d\n", t.Token, t.ExpiresAt.Unix())

	return nil
}

func (c client) token(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("git-broker token", flag.ContinueOnError)
	only := fs.String("only", "", `narrow it, such as {"repos":["github.com/savid/a"],"can":["read"]}`)
	life := fs.String("for", "", "end it sooner, such as 30m")

	if err := fs.Parse(args); err != nil {
		return err
	}

	// An unset variable in a script must not mean the full token.
	empty := ""

	fs.Visit(func(f *flag.Flag) {
		if f.Value.String() == "" {
			empty = f.Name
		}
	})

	if empty != "" {
		return fmt.Errorf("-%s is empty", empty)
	}

	if *only == "" && *life == "" {
		t, err := c.current(ctx)
		if err == nil {
			fmt.Fprintln(stdout, t.Token)
		}

		return err
	}

	body := map[string]any{"for": *life}
	if *only != "" {
		body["only"] = json.RawMessage(*only)
	}

	b, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("-only: %w", err)
	}

	t, err := c.newToken(ctx, b)
	if err == nil {
		fmt.Fprintln(stdout, t.Token)
	}

	return err
}

func (c client) ask(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) < 2 {
		return errors.New("say what for, such as: git-broker ask savid/a merge:main push:main")
	}

	repo := args[0]
	if strings.Count(repo, "/") == 1 {
		repo = github + "/" + repo
	}

	var needs []map[string]string

	for _, a := range args[1:] {
		action, ref, _ := strings.Cut(a, ":")
		needs = append(needs, map[string]string{"action": action, "repo": repo, "ref": ref})
	}

	body, err := json.Marshal(map[string]any{"needs": needs})
	if err != nil {
		return err
	}

	t, err := c.current(ctx)
	if err != nil {
		return err
	}

	if _, err = c.call(ctx, http.MethodPost, "ask", t.Token, body); err == nil {
		fmt.Fprintln(stdout, "allowed")
	}

	return err
}

// sign does what git asks of ssh-keygen -Y sign: it signs a file into
// file.sig, with this account's key at git-broker.
func (c client) sign(ctx context.Context, path string) error {
	payload, err := os.ReadFile(path) //nolint:gosec // the file git names
	if err != nil {
		return err
	}

	t, err := c.current(ctx)
	if err != nil {
		return err
	}

	signature, err := c.call(ctx, http.MethodPost, "sign", t.Token, payload)
	if err != nil {
		return err
	}

	return os.WriteFile(path+".sig", signature, 0o600) //nolint:gosec // where git looks for it
}

// exec replaces this process with a command that has a token, which is how gh
// gets one: it has no hook for it. The git commands gh runs get it too, because
// gh takes git's own credential helpers away from them.
func (c client) exec(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("say what to run, such as: git-broker exec /usr/bin/gh pr list")
	}

	path, err := exec.LookPath(args[0])
	if err != nil {
		return err
	}

	t, err := c.current(ctx)
	if err != nil {
		return err
	}

	login := base64.StdEncoding.EncodeToString([]byte("git-broker:" + t.Token))

	servers := c.servers()

	env := append(os.Environ(), "GH_TOKEN="+t.Token, "GIT_CONFIG_COUNT="+strconv.Itoa(len(servers)))
	for i, s := range servers {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=http.http://%s/.extraHeader", i, s), fmt.Sprintf("GIT_CONFIG_VALUE_%d=Authorization: Basic %s", i, login))
	}

	return syscall.Exec(path, args, env) //nolint:gosec // running what it is given is its job
}

// setup points git and gh at git-broker, for this user.
func setup(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) != 2 {
		return errors.New("want git-broker setup URL LOGIN_FILE")
	}

	file, err := filepath.Abs(args[1])
	if err != nil {
		return err
	}

	c := client{URL: strings.TrimSuffix(args[0], "/"), LoginFile: file}

	host, ok := strings.CutPrefix(c.URL, "https://")
	if !ok {
		return errors.New("the URL has to start with https://")
	}

	t, err := c.newToken(ctx, nil)
	if err != nil {
		return err
	}

	answer, err := c.call(ctx, http.MethodGet, "token", t.Token, nil)
	if err != nil {
		return err
	}

	var me struct {
		Account      string   `json:"account"`
		SigningKey   string   `json:"signingKey"`
		SigningEmail string   `json:"signingEmail"`
		Servers      []string `json:"servers"`
	}
	if err = json.Unmarshal(answer, &me); err != nil {
		return err
	}

	if !slices.Equal(me.Servers, []string{github}) {
		c.Servers = me.Servers
	}

	for _, server := range c.servers() {
		if !hostName.MatchString(server) {
			return fmt.Errorf("%s serves %q, which is not a host's name, so nothing was changed", c.URL, server)
		}
	}

	// First, or they would send the new token to the git-broker they are from.
	if err = leaveServers(ctx, c.servers(), stdout); err != nil {
		return err
	}

	if err = c.save(t); err != nil {
		return err
	}

	var settings [][]string

	for _, server := range c.servers() {
		plain := "http://" + server + "/"

		settings = append(settings, [][]string{
			// Git sends plain requests for the server to git-broker as its
			// proxy, and encrypts them on the way there.
			{"--replace-all", "url." + plain + ".insteadOf", "https://" + server + "/"},
			{"--add", "url." + plain + ".insteadOf", "git@" + server + ":"},
			{"--add", "url." + plain + ".insteadOf", "ssh://git@" + server + "/"},
			{"http." + plain + ".proxy", c.URL},
			// An empty helper first drops the ones set elsewhere.
			{"--replace-all", "credential." + strings.TrimSuffix(plain, "/") + ".helper", ""},
			{"--add", "credential." + strings.TrimSuffix(plain, "/") + ".helper", gitHelper},
		}...)
	}

	if me.SigningEmail != "" && me.SigningKey != "" {
		settings = append(settings,
			[]string{"gpg.format", "ssh"},
			[]string{"gpg.ssh.program", "git-broker"},
			[]string{"user.signingKey", "key::" + me.SigningKey},
			[]string{"user.email", me.SigningEmail},
			[]string{"commit.gpgSign", "true"},
		)
	}

	for _, set := range settings {
		if err = pass(ctx, "git", append([]string{"config", "--global"}, set...)...); err != nil {
			return fmt.Errorf("git config %s: %w", set[0], err)
		}
	}

	reach, err := setupGH(ctx, host, stdout)
	if err == nil {
		fmt.Fprintf(stdout, "%s through %s as %s, for %s\n", reach, c.URL, me.Account, strings.Join(c.servers(), ", "))
	}

	return err
}

// hostName is what the git config is given for a server: a host in lower case,
// and maybe a port.
var hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)

// save keeps the client and its token, in place of what may be another
// account's.
func (c client) save(t token) error {
	kept, err := cacheFile()
	if err != nil {
		return err
	}

	path, err := configFile()
	if err != nil {
		return err
	}

	if err = writeJSON(kept, t); err != nil {
		return err
	}

	return writeJSON(path, c)
}

// gitHelper is what git runs for its login.
const gitHelper = "!git-broker credential"

// leaveServers takes out what an earlier setup wrote for servers that are not
// in keep.
func leaveServers(ctx context.Context, keep []string, stdout io.Writer) error {
	out, err := exec.CommandContext(ctx, "git", "config", "--global", "--get-regexp", `^credential\.http://.*\.helper$`, "^"+gitHelper+"$").Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 { // there are none
		return nil
	}

	if err != nil {
		return fmt.Errorf("git config: %w", err)
	}

	for line := range strings.Lines(string(out)) {
		key, _, _ := strings.Cut(line, " ")
		server := strings.TrimSuffix(strings.TrimPrefix(key, "credential.http://"), ".helper")

		if slices.Contains(keep, server) {
			continue
		}

		plain := "http://" + server
		for _, name := range []string{"url." + plain + "/.insteadOf", "http." + plain + "/.proxy", "credential." + plain + ".helper"} {
			err = pass(ctx, "git", "config", "--global", "--unset-all", name)
			if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 5 { // it is not set
				continue
			}

			if err != nil {
				return fmt.Errorf("git config %s: %w", name, err)
			}
		}

		fmt.Fprintf(stdout, "git no longer goes through git-broker for %s\n", server)
	}

	return nil
}

// setupGH points gh at git-broker, and returns what goes through it.
func setupGH(ctx context.Context, host string, stdout io.Writer) (string, error) {
	const gitOnly = "git goes"

	if strings.Contains(host, ":") {
		fmt.Fprintln(stdout, "gh is not set up: it only talks to git-broker on port 443")

		return gitOnly, nil
	}

	if path, _ := exec.LookPath("gh"); path == "" {
		fmt.Fprintln(stdout, "gh is not installed: run setup again once it is, or it goes around git-broker")

		return gitOnly, nil
	}

	if err := checkGH(ctx); err != nil {
		return "", err
	}

	if err := pass(ctx, "gh", "config", "set", "api_host", host, "--host", github); err != nil {
		return "", fmt.Errorf("gh config: %w", err)
	}

	return "git and gh go", nil
}

var ghVersion = regexp.MustCompile(`gh version (\d+)\.(\d+)`)

// checkGH refuses a gh that does not know api_host. It would go straight to
// GitHub.
func checkGH(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "gh", "--version").Output()
	if err != nil {
		return fmt.Errorf("gh --version: %w", err)
	}

	m := ghVersion.FindSubmatch(out)
	if m == nil {
		return nil // built from source
	}

	major, _ := strconv.Atoi(string(m[1]))
	if minor, _ := strconv.Atoi(string(m[2])); major < 2 || major == 2 && minor < 100 {
		return fmt.Errorf("gh %s.%s goes around git-broker: install 2.100 or newer, then run setup again", m[1], m[2])
	}

	return nil
}

func pass(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // git, gh or ssh-keygen
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	return cmd.Run()
}
