// Package changes works out what a push would change, from the uploaded
// commits themselves, so that whoever approves it sees the facts.
package changes

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// Reader keeps a bare copy of each repo it is asked about, because an upload
// holds only what the server does not have yet.
type Reader struct {
	log  *slog.Logger
	dir  string
	max  int64
	stop chan struct{}

	mu       sync.Mutex
	copies   map[string]*heldCopy // those in use, by path
	fetches  sync.WaitGroup
	trimming sync.Mutex
}

// asidePrefix starts the names of what is in dir only for a moment.
const asidePrefix = "push-"

// NewReader returns a reader that keeps its copies in dir, which nothing else
// uses, and removes the least recently used ones when they take more than
// maxBytes. Zero keeps them all. It removes what a crash left there.
func NewReader(ctx context.Context, log *slog.Logger, dir string, maxBytes int64) *Reader {
	left, _ := filepath.Glob(filepath.Join(dir, asidePrefix+"*"))
	for _, path := range left {
		_ = os.RemoveAll(path)
	}

	r := &Reader{log: log, dir: dir, max: maxBytes, stop: make(chan struct{}), copies: map[string]*heldCopy{}}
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
		return nil, "", "", fmt.Errorf("more than %d branches change", maxUpdates)
	}

	bare := filepath.Join(r.dir, filepath.FromSlash(dir))

	c := r.take(bare)
	defer r.leave(bare)

	if err = r.refresh(ctx, c, bare, url, token); err != nil {
		return nil, "", "", err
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
		return nil, "", "", err
	}

	return g.compare(ctx, updates)
}

// refresh brings a copy up to date. The fetch goes on when ctx ends, so that
// the first push to a large repo leaves a copy for the next one.
func (r *Reader) refresh(ctx context.Context, c *heldCopy, bare, url, token string) error {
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
		done <- fetch(fetchCtx, bare, url, token)

		cancel()
		<-c.busy
		r.leave(bare)
		r.trim(context.WithoutCancel(ctx)) // only a fetch makes copies grow
	})

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("the copy of the repo is still being fetched: %w", ctx.Err())
	}
}

// fetch brings a copy up to date. One that fails leaves nothing behind, or a
// repo that never gets here in time would take more room with every push.
func fetch(ctx context.Context, bare, url, token string) error {
	err := update(ctx, bare, url, token)
	if err != nil {
		err = errors.Join(err, removeLeftovers(bare))
	}

	return err
}

func update(ctx context.Context, bare, url, token string) error {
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
	g := git{dir: bare, env: []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=" + auth}}

	// A connection that went dead would otherwise hold the copy for good.
	// GitHub can be quiet for a while before it sends a large repo.
	quiet := []string{"-c", "http.lowSpeedLimit=1", "-c", "http.lowSpeedTime=60"}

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

type git struct {
	dir string
	env []string
	// limited caps git's memory. What a client uploads can unpack to far more
	// than it sent.
	limited bool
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
		return "", false, fmt.Errorf("git: %w: %.200s", errors.Join(err, ctx.Err()), stderr.String())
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
	hidden := 0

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

			// One byte more than is kept, so that Cut says it was cut.
			text, _, diffErr := g.runUpTo(ctx, maxDiff+1-min(len(diff), maxDiff), nil, "diff", "--no-ext-diff", "--no-textconv", from, c.NewCommit)
			if diffErr != nil {
				return nil, "", "", diffErr
			}

			diff += text
		}

		list = append(list, c)
	}

	if hidden > 0 {
		missing = fmt.Sprintf("the diff leaves out %d changed files that are large or not text", hidden)
	}

	return list, Cut(diff), missing, nil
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
			return nil, 0, fmt.Errorf("more than %d files change", maxFiles)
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

// Cut shortens a diff to what an approval keeps, and says so.
func Cut(diff string) string {
	diff = strings.ToValidUTF8(diff, "�")
	if len(diff) <= maxDiff {
		return diff
	}

	cut := maxDiff
	for !utf8.RuneStart(diff[cut]) {
		cut--
	}

	return diff[:cut] + "\n[cut: the rest of the diff is not shown]\n"
}
