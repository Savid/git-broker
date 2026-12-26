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
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	maxDiff  = 200_000 // bytes
	maxFiles = 1000
)

// Reader keeps a bare copy of each repo it is asked about, because an upload
// holds only what the server does not have yet.
type Reader struct {
	// Dir holds the copies.
	Dir string

	mu sync.Mutex // one fetch into a copy at a time
}

// Read returns what pack would change in the repo at url. dir names the copy.
func (r *Reader) Read(ctx context.Context, dir, url, token string, updates []Update, pack io.Reader) ([]Change, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	bare := filepath.Join(r.Dir, filepath.FromSlash(dir))
	if err := os.MkdirAll(bare, 0o700); err != nil {
		return nil, "", err
	}

	g := git{dir: bare}
	if _, err := g.run(ctx, nil, "init", "-q", "--bare"); err != nil {
		return nil, "", err
	}

	auth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	fetch := git{dir: bare, env: []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=" + auth}}

	if _, err := fetch.run(ctx, nil, "fetch", "-q", "--prune", "--no-write-fetch-head", url, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"); err != nil {
		return nil, "", err
	}

	// The new objects stay out of the copy.
	aside, err := os.MkdirTemp(r.Dir, "push-")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = os.RemoveAll(aside) }()

	if err = os.Mkdir(filepath.Join(aside, "pack"), 0o700); err != nil {
		return nil, "", err
	}

	g.env = []string{"GIT_OBJECT_DIRECTORY=" + aside, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(bare, "objects")}

	if err = g.unpack(ctx, pack); err != nil {
		return nil, "", err
	}

	return g.compare(ctx, updates)
}

type git struct {
	dir string
	env []string
}

// run runs git with none of the host's or the user's configuration.
func (g git) run(ctx context.Context, in io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", g.dir}, args...)...) //nolint:gosec // the arguments are commit IDs that were checked and fixed words
	cmd.Stdin = in
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1",
	}, g.env...)

	var stderr bytes.Buffer

	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %.200s", args[0], err, stderr.String())
	}

	return string(out), nil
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

func (g git) compare(ctx context.Context, updates []Update) ([]Change, string, error) {
	var (
		out  = make([]Change, 0, len(updates))
		diff strings.Builder
	)

	for _, u := range updates {
		c := Change{Ref: u.Ref, OldCommit: commit(u.Old), NewCommit: commit(u.New), Files: []File{}}

		if c.NewCommit != "" {
			from, err := g.base(ctx, c)
			if err != nil {
				return nil, "", err
			}

			c.RewritesHistory = c.OldCommit != "" && from != c.OldCommit
			if c.RewritesHistory {
				from = c.OldCommit
			}

			if c.Files, err = g.files(ctx, from, c.NewCommit); err != nil {
				return nil, "", err
			}

			text, err := g.run(ctx, nil, "diff", "--no-ext-diff", "--no-textconv", from, c.NewCommit)
			if err != nil {
				return nil, "", err
			}

			diff.WriteString(text)
		}

		out = append(out, c)
	}

	return out, Cut(diff.String()), nil
}

// base returns the commit to compare with: for a new branch, where it left the
// branches the server has; otherwise what both sides share.
func (g git) base(ctx context.Context, c Change) (string, error) {
	with := []string{c.OldCommit}

	if c.OldCommit == "" {
		heads, err := g.run(ctx, nil, "for-each-ref", "--format=%(objectname)", "refs/heads")
		if err != nil {
			return "", err
		}

		with = strings.Fields(heads)
	}

	if len(with) > 0 {
		// It fails when they share nothing.
		if shared, err := g.run(ctx, nil, append([]string{"merge-base", c.NewCommit}, with...)...); err == nil {
			return strings.TrimSpace(shared), nil
		}
	}

	empty, err := g.run(ctx, strings.NewReader(""), "hash-object", "-t", "tree", "-w", "--stdin")

	return strings.TrimSpace(empty), err
}

func (g git) files(ctx context.Context, from, to string) ([]File, error) {
	text, err := g.run(ctx, nil, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z", from, to)
	if err != nil {
		return nil, err
	}

	files := []File{}

	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\x00"), "\x00") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			continue
		}

		if len(files) == maxFiles {
			return nil, fmt.Errorf("more than %d files change", maxFiles)
		}

		added, _ := strconv.Atoi(f[0]) // "-" for a binary file
		deleted, _ := strconv.Atoi(f[1])
		files = append(files, File{Path: strings.ToValidUTF8(f[2], "�"), Additions: added, Deletions: deleted})
	}

	return files, nil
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
