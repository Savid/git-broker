// Package changes works out what a push would change, from the uploaded
// commits themselves, so that whoever approves it sees the facts.
package changes

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// Change is what one branch or tag update does.
type Change struct {
	Ref             string `json:"ref"`
	OldCommit       string `json:"oldCommit,omitempty"`
	NewCommit       string `json:"newCommit,omitempty"`
	RewritesHistory bool   `json:"rewritesHistory"`
	Files           []File `json:"files"`
}

// File is one changed file.
type File struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// Update moves a ref. Zeros mean no commit.
type Update struct {
	Old, New, Ref string
}

const (
	maxDiff    = 200_000 // bytes
	maxFiles   = 1000
	maxUpdates = 20
	maxOutput  = 1 << 20 // bytes, of any git command but diff
	// maxFetch bounds bringing the copy of a repo up to date.
	maxFetch = 10 * time.Minute
)

// Proxy names the proxy for a request, or nil for none, as in http.Transport.
type Proxy func(*http.Request) (*url.URL, error)

// Reader keeps a bare copy of each repo it is asked about, because an upload
// holds only what the server does not have yet.
type Reader struct {
	log   *slog.Logger
	dir   string
	max   int64
	proxy Proxy
	stop  chan struct{}

	mu       sync.Mutex
	copies   map[string]*heldCopy // those in use, by path
	fetches  sync.WaitGroup
	trimming sync.Mutex
}

// asidePrefix starts the names of what is in dir only for a moment.
const asidePrefix = "push-"

// NewReader returns a reader that keeps its copies in dir, which nothing else
// uses, and removes the least recently used ones when they take more than
// maxBytes. Zero keeps them all. It removes what a crash left there. proxy can
// be nil.
func NewReader(ctx context.Context, log *slog.Logger, dir string, maxBytes int64, proxy Proxy) *Reader {
	left, _ := filepath.Glob(filepath.Join(dir, asidePrefix+"*"))
	for _, path := range left {
		_ = os.RemoveAll(path)
	}

	r := &Reader{log: log, dir: dir, max: maxBytes, proxy: proxy, stop: make(chan struct{}), copies: map[string]*heldCopy{}}
	r.fetches.Go(func() { r.trim(ctx) }) // the maximum may be lower than it was

	return r
}

// Close stops the fetches that are still running. Read must not be called
// after it.
func (r *Reader) Close() {
	close(r.stop)
	r.fetches.Wait()
}

// Read returns what pack would change in the repo at url, and what it could
// not show. dir names the copy.
func (r *Reader) Read(ctx context.Context, dir, url, token string, updates []Update, pack io.Reader) (list []Change, diff, missing string, err error) {
	if len(updates) > maxUpdates {
		return nil, "", "", failure{fmt.Sprintf("more than %d branches and tags change", maxUpdates), nil}
	}

	bare := filepath.Join(r.dir, filepath.FromSlash(dir))

	c := r.take(bare)
	defer r.leave(bare)

	if err = r.refresh(ctx, c, bare, url, token); err != nil {
		if ctx.Err() != nil {
			return nil, "", "", failure{"the first copy of the repo is still being fetched", err}
		}

		return nil, "", "", failure{"the repo could not be fetched", err}
	}

	// The new objects stay out of the copy.
	aside, err := os.MkdirTemp(r.dir, asidePrefix)
	if err != nil {
		return nil, "", "", err
	}
	defer func() { _ = os.RemoveAll(aside) }()

	if err = os.Mkdir(filepath.Join(aside, "pack"), 0o700); err != nil {
		return nil, "", "", err
	}

	g := git{dir: bare, limited: true, env: []string{"GIT_OBJECT_DIRECTORY=" + aside, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(bare, "objects")}}

	if err = g.unpack(ctx, pack); err != nil {
		return nil, "", "", because(ctx, "what was pushed could not be unpacked", err)
	}

	if list, diff, missing, err = g.compare(ctx, updates); err != nil {
		return nil, "", "", because(ctx, "the commits could not be compared", err)
	}

	return list, diff, missing, nil
}

// failure is why a push could not be shown. Its reason is fixed text for
// whoever approves, and quotes neither the push nor git.
type failure struct {
	reason string
	err    error
}

func (f failure) Error() string {
	if f.err == nil {
		return f.reason
	}

	return f.reason + ": " + f.err.Error()
}

func (f failure) Unwrap() error { return f.err }

// because gives err a reason, unless it has one.
func because(ctx context.Context, reason string, err error) error {
	if _, ok := errors.AsType[failure](err); ok {
		return err
	}

	if ctx.Err() != nil {
		reason = "it took too long"
	}

	return failure{reason, err}
}

// Reason returns why Read failed, in words that are safe to show, or "".
func Reason(err error) string {
	f, _ := errors.AsType[failure](err)

	return f.reason
}

// refresh brings a copy up to date. The fetch goes on when ctx ends, so that
// the first push to a large repo leaves a copy for the next one.
func (r *Reader) refresh(ctx context.Context, c *heldCopy, bare, url, token string) error {
	through, err := r.through(ctx, url)
	if err != nil {
		return err
	}

	select {
	case c.busy <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("the copy of the repo is still being fetched: %w", ctx.Err())
	}

	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maxFetch)
	done := make(chan error, 1)

	r.fetches.Go(func() {
		select {
		case <-r.stop:
			cancel()
		case <-fetchCtx.Done():
		}
	})

	r.take(bare) // the fetch can go on for longer than its caller
	r.fetches.Go(func() {
		done <- fetch(fetchCtx, bare, url, token, through)

		cancel()
		<-c.busy
		r.leave(bare)
		r.trim(context.WithoutCancel(ctx)) // only a fetch makes copies grow
	})

	select {
	case err = <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("the copy of the repo is still being fetched: %w", ctx.Err())
	}
}

// route is how git reaches a server.
type route struct {
	env []string
	// login matches the proxy's login, however git may print it.
	login *regexp.Regexp
}

var proxyPorts = map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}

// through sends git the way git-broker's own requests to address go. git's
// rules for proxies are not quite Go's, so it is told the outcome, in a form
// that both read the same.
func (r *Reader) through(ctx context.Context, address string) (route, error) {
	if r.proxy == nil {
		return route{}, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, http.NoBody)
	if err != nil {
		return route{}, err
	}

	proxy, err := r.proxy(req)
	if err != nil {
		// Go's error holds the address, with the password in it.
		return route{}, errors.New("the address of the proxy cannot be read")
	}

	if proxy == nil {
		return route{}, nil
	}

	port, ok := proxyPorts[proxy.Scheme]
	if !ok {
		return route{}, errors.New("the proxy is of a kind that git-broker does not know")
	}

	// git takes another port than Go if there is none.
	use := url.URL{Scheme: proxy.Scheme, Host: net.JoinHostPort(proxy.Hostname(), cmp.Or(proxy.Port(), port))}
	if use.Scheme == "socks5" {
		use.Scheme = "socks5h" // Go lets the proxy look names up, too
	}

	var login *regexp.Regexp

	if proxy.User != nil {
		// Without a password git would ask for one.
		password, _ := proxy.User.Password()
		use.User = url.UserPassword(proxy.User.Username(), password)
		login = spellings(use.User)
	}

	// Go sends its login at once, and as Basic only.
	return route{[]string{"http_proxy=" + use.String(), "https_proxy=" + use.String(), "GIT_HTTP_PROXY_AUTHMETHOD=basic"}, login}, nil
}

// spellings matches a login in every form it could be printed in.
func spellings(login *url.Userinfo) *regexp.Regexp {
	user := login.Username()
	password, _ := login.Password()
	escaped, escapedPassword, _ := strings.Cut(login.String(), ":")

	list := []string{
		login.String(), user + ":" + password, base64.StdEncoding.EncodeToString([]byte(user + ":" + password)),
		password, escapedPassword, url.QueryEscape(password), url.PathEscape(password), user + "@", escaped + "@",
	}

	// The user can be the secret, if there is no password.
	if password == "" {
		list = append(list, user, escaped)
	}

	list = slices.DeleteFunc(list, func(s string) bool { return s == "" || s == ":" || s == "@" })
	slices.SortFunc(list, func(a, b string) int { return len(b) - len(a) }) // the longest that fits

	for i, s := range list {
		list[i] = regexp.QuoteMeta(s)
	}

	if len(list) == 0 {
		return nil
	}

	return regexp.MustCompile("(?i)" + strings.Join(list, "|"))
}

// fetch brings a copy up to date. One that fails leaves nothing behind, or a
// repo that never gets here in time would take more room with every push.
func fetch(ctx context.Context, bare, url, token string, by route) error {
	err := update(ctx, bare, url, token, by)
	if err != nil {
		err = errors.Join(err, removeLeftovers(bare))
	}

	return err
}

func update(ctx context.Context, bare, url, token string, by route) error {
	if err := os.MkdirAll(bare, 0o700); err != nil {
		return err
	}

	if err := removeLeftovers(bare); err != nil {
		return err
	}

	if _, err := (git{dir: bare}).run(ctx, nil, "init", "-q", "--bare"); err != nil {
		return err
	}

	auth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	g := git{dir: bare, env: append([]string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=" + auth}, by.env...), login: by.login}

	// A connection that went dead would otherwise hold the copy for good.
	// GitHub can be quiet for a while before it sends a large repo.
	// A redirect would take the token along, to wherever it leads.
	quiet := []string{"-c", "http.lowSpeedLimit=1", "-c", "http.lowSpeedTime=60", "-c", "http.followRedirects=false"}

	if _, err := g.run(ctx, nil, append(quiet, "fetch", "-q", "--prune", "--no-write-fetch-head", url,
		"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")...); err != nil {
		return err
	}

	// Which branch is the default one. An empty repo has none.
	head, err := g.run(ctx, nil, append(quiet, "ls-remote", "--symref", url, "HEAD")...)
	if err != nil {
		return err
	}

	if m := headIs.FindStringSubmatch(head); m != nil {
		_, err = g.run(ctx, nil, "symbolic-ref", "HEAD", m[1])
	}

	return err
}

var headIs = regexp.MustCompile(`^ref: (refs/heads/\S+)\tHEAD`)

// removeLeftovers removes what a fetch that was cut off leaves in a copy: locks,
// which git would refuse to go on with, and the objects it had received so far,
// which git never looks at again. Nothing else may work in the copy.
func removeLeftovers(dir string) error {
	root, err := os.OpenRoot(dir)
	if gone(err) {
		return nil
	}

	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	return fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if gone(err) {
			return nil
		}

		if err != nil || d.IsDir() {
			return err
		}

		// Below refs a branch can have such a name.
		partial := strings.HasPrefix(path, "objects/") && strings.HasPrefix(d.Name(), "tmp_")
		if !partial && !strings.HasSuffix(path, ".lock") {
			return nil
		}

		if err = root.Remove(path); gone(err) {
			return nil
		}

		return err
	})
}

const toolsAreFor = "git-brokerd runs %s to show what a push would change: "

var gitVersion = regexp.MustCompile(`^git version (\d+)\.(\d+)`)

// CheckTools reports what is missing to work out a push. Without it approvals
// would still be asked for, and show nothing. It runs git the way Read does.
func CheckTools(ctx context.Context) error {
	for _, name := range []string{"git", "sh"} {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf(toolsAreFor+"install it, or add its directory to the service's PATH: %w", name, err)
		}
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	g := git{dir: "/", limited: true}

	text, err := g.run(ctx, nil, "version")
	if err != nil {
		return fmt.Errorf(toolsAreFor+"it does not work: %w", "git", err)
	}

	// GIT_CONFIG_GLOBAL, the last of what is used here to come, is from 2.32.
	m := gitVersion.FindStringSubmatch(text)
	if m == nil {
		return fmt.Errorf(toolsAreFor+"it does not say its version", "git")
	}

	major, _ := strconv.Atoi(m[1])
	if minor, _ := strconv.Atoi(m[2]); major < 2 || major == 2 && minor < 32 {
		return fmt.Errorf(toolsAreFor+"it is version %d.%d, and has to be 2.32 or newer", "git", major, minor)
	}

	// Some systems package this part apart. Asked what it can do, it goes to
	// no server.
	g.limited = false
	if _, err = g.run(ctx, strings.NewReader("capabilities\n\n"), "remote-https", "origin", "https://example.invalid"); err != nil {
		return fmt.Errorf(toolsAreFor+"its part for https, git-remote-https, is missing or does not work: %w", "git", err)
	}

	return nil
}

type git struct {
	dir string
	env []string
	// limited caps git's memory. What a client uploads can unpack to far more
	// than it sent.
	limited bool
	// login is taken out of what git says when it fails.
	login *regexp.Regexp
}

// maxMemory is what a limited git may use, in KiB.
const maxMemory = 2 << 20

// run runs git with none of the host's or the user's configuration.
func (g git) run(ctx context.Context, in io.Reader, args ...string) (string, error) {
	text, cut, err := g.runUpTo(ctx, maxOutput, in, args...)
	if err == nil && cut {
		err = fmt.Errorf("git %s printed too much", args[0])
	}

	return text, err
}

// runUpTo stops git once it has printed limit bytes.
func (g git) runUpTo(ctx context.Context, limit int, in io.Reader, args ...string) (text string, cut bool, err error) {
	args = append([]string{
		"-C", g.dir,
		// Larger files count as binary: they are not read into memory.
		"-c", "core.bigFileThreshold=1m", "-c", "core.packedGitWindowSize=32m", "-c", "core.packedGitLimit=256m",
	}, args...)

	name := "git"
	if g.limited {
		// Not every system can limit memory. Then the time still is.
		name, args = "sh", append([]string{"-c", `ulimit -v "$0" 2>/dev/null; exec git "$@"`, strconv.Itoa(maxMemory)}, args...)
	}

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = in
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1",
	}, g.env...)

	// git runs helpers that would keep the pipes open after it is killed.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second

	stdout, stderr := &capped{limit: limit}, &capped{limit: 4 << 10, quiet: true}
	cmd.Stdout, cmd.Stderr = stdout, stderr

	if err = cmd.Run(); err != nil && !stdout.full {
		said := stderr.String()
		if g.login != nil {
			said = g.login.ReplaceAllString(said, "[login]")
		}

		return "", false, fmt.Errorf("git: %w: %.200s", errors.Join(err, ctx.Err()), said)
	}

	return stdout.String(), stdout.full, nil
}

// capped keeps the first bytes written to it. Then it fails, which stops the
// writer, unless it is quiet.
type capped struct {
	strings.Builder
	limit int
	quiet bool
	full  bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := c.limit - c.Len()
	if len(p) <= room {
		return c.Builder.Write(p)
	}

	c.full = true
	_, _ = c.Builder.Write(p[:room])

	if c.quiet {
		return len(p), nil
	}

	return room, io.ErrShortWrite
}

// unpack adds the uploaded objects. A push that only deletes has none.
func (g git) unpack(ctx context.Context, pack io.Reader) error {
	first := make([]byte, 4)
	if _, err := io.ReadFull(pack, first); errors.Is(err, io.EOF) {
		return nil
	}

	_, err := g.run(ctx, io.MultiReader(bytes.NewReader(first), pack), "index-pack", "--stdin", "--fix-thin", "--strict")

	return err
}

func (g git) compare(ctx context.Context, updates []Update) (list []Change, diff, missing string, err error) {
	hidden, cut := 0, false

	for _, u := range updates {
		c := Change{Ref: u.Ref, OldCommit: commit(u.Old), NewCommit: commit(u.New), Files: []File{}}

		if c.NewCommit != "" {
			from, baseErr := g.base(ctx, c)
			if baseErr != nil {
				return nil, "", "", baseErr
			}

			c.RewritesHistory = c.OldCommit != "" && from != c.OldCommit
			if c.RewritesHistory {
				from = c.OldCommit
			}

			var binary int
			if c.Files, binary, err = g.files(ctx, from, c.NewCommit); err != nil {
				return nil, "", "", err
			}

			hidden += binary

			// What is left of maxDiff counts git's own bytes. Cleaning the
			// text can make it shorter, which must not hide that it was cut.
			text, more, diffErr := g.runUpTo(ctx, maxDiff-len(diff), nil, "diff", "--no-ext-diff", "--no-textconv", from, c.NewCommit)
			if diffErr != nil {
				return nil, "", "", diffErr
			}

			diff, cut = diff+text, cut || more
		}

		list = append(list, c)
	}

	if hidden > 0 {
		missing = fmt.Sprintf("the diff leaves out %d changed files that are large or not text", hidden)
	}

	diff, missing = Cut(diff, missing, cut)

	return list, diff, missing, nil
}

// base returns the commit to compare with: what it shares with the old commit,
// or for a new branch with the default one. Another branch would hide what is
// on it already, which nobody may have looked at.
func (g git) base(ctx context.Context, c Change) (string, error) {
	with := c.OldCommit
	if with == "" {
		with = "HEAD"
	}

	// It fails when they share nothing, or the repo is empty.
	if shared, err := g.run(ctx, nil, "merge-base", c.NewCommit, with); err == nil {
		return strings.TrimSpace(shared), nil
	}

	empty, err := g.run(ctx, strings.NewReader(""), "hash-object", "-t", "tree", "-w", "--stdin")

	return strings.TrimSpace(empty), err
}

// files lists what changed, and how many of them the diff cannot show.
func (g git) files(ctx context.Context, from, to string) (files []File, hidden int, err error) {
	text, err := g.run(ctx, nil, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z", from, to)
	if err != nil {
		return nil, 0, err
	}

	files = []File{}

	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\x00"), "\x00") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			continue
		}

		if len(files) == maxFiles {
			return nil, 0, failure{fmt.Sprintf("more than %d files change", maxFiles), nil}
		}

		if f[0] == "-" {
			hidden++
		}

		added, _ := strconv.Atoi(f[0])
		deleted, _ := strconv.Atoi(f[1])
		files = append(files, File{Path: strings.ToValidUTF8(f[2], "�"), Additions: added, Deletions: deleted})
	}

	return files, hidden, nil
}

func commit(id string) string {
	if strings.Trim(id, "0") == "" {
		return ""
	}

	return id
}

// Cut cleans a diff and shortens it to what an approval keeps. It says so at
// the end, and in the note about what is missing. already means that the end
// was gone before.
func Cut(diff, missing string, already bool) (shown, note string) {
	diff = strings.ToValidUTF8(diff, "�")

	if len(diff) > maxDiff {
		already = true

		end := maxDiff
		for !utf8.RuneStart(diff[end]) {
			end--
		}

		diff = diff[:end]
	}

	if !already {
		return diff, missing
	}

	return diff + "\n[cut: the rest of the diff is not shown]\n", strings.TrimPrefix(missing+"; the diff is too long to show all of it", "; ")
}
