package changes_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/changes"
	"github.com/savid/git-broker/internal/testutil/fakegithub"
)

const none = "0000000000000000000000000000000000000000"

func github(t *testing.T) *fakegithub.Server {
	t.Helper()

	fake, err := fakegithub.New(t.TempDir(), map[string]string{"savid": "real"})
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"savid/a", "savid/b"} {
		if err = fake.AddRepo(name, true); err != nil {
			t.Fatal(err)
		}
	}

	return fake
}

// commit makes a commit with files in a new repo, and returns it with its pack.
func commit(t *testing.T, files map[string][]byte) (string, []byte) {
	t.Helper()

	dir := t.TempDir()

	git := func(in string, args ...string) []byte {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "user.name=x", "-c", "user.email=x@example.com", "-c", "commit.gpgSign=false"}, args...)...) //nolint:gosec // the test's own words
		cmd.Stdin = strings.NewReader(in)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")

		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}

		return out
	}

	git("", "init", "-q")

	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	git("", "add", ".")
	git("", "commit", "-qm", "x")

	id := strings.TrimSpace(string(git("", "rev-parse", "HEAD")))

	return id, git(id+"\n", "pack-objects", "-q", "--revs", "--stdout")
}

func newReader(t *testing.T) (*changes.Reader, string) {
	t.Helper()

	dir := t.TempDir()
	r := changes.NewReader(dir, nil)
	t.Cleanup(r.Close)

	return r, dir
}

// A small upload can unpack to a lot. It must not end up in memory, and what
// is not shown has to be said.
func TestLargeFiles(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(github(t))
	t.Cleanup(srv.Close)

	big := bytes.Repeat([]byte("the same line again and again\n"), 5_000_000) // 150 MB
	id, pack := commit(t, map[string][]byte{"big": big, "small": []byte("one\n"), "long": bytes.Repeat([]byte("a line\n"), 100_000)})

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	r, _ := newReader(t)

	list, diff, missing, err := r.Read(t.Context(), "a", srv.URL+"/savid/a", "real",
		[]changes.Update{{Old: none, New: id, Ref: "refs/heads/x"}}, bytes.NewReader(pack))
	if err != nil {
		t.Fatal(err)
	}

	runtime.ReadMemStats(&after)

	if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > 50 {
		t.Errorf("used %d MB", used)
	}

	if len(list) != 1 || len(list[0].Files) != 3 {
		t.Errorf("changes %+v", list)
	}

	if !strings.Contains(missing, "1 changed files") || !strings.Contains(diff, "[cut:") || len(diff) > 250_000 {
		t.Errorf("missing %q, diff of %d bytes", missing, len(diff))
	}
}

// A fetch that was killed leaves a lock, which must not stop the next ones.
func TestLeftoverLocks(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(github(t))
	t.Cleanup(srv.Close)

	r, dir := newReader(t)
	id, pack := commit(t, map[string][]byte{"f": []byte("x\n")})

	for range 2 {
		if _, _, _, err := r.Read(t.Context(), "a", srv.URL+"/savid/a", "real", []changes.Update{{Old: none, New: id, Ref: "refs/heads/x"}}, bytes.NewReader(pack)); err != nil {
			t.Fatal(err)
		}

		for _, lock := range []string{"packed-refs.lock", "HEAD.lock", "config.lock"} {
			if err := os.WriteFile(filepath.Join(dir, "a", lock), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A connection to GitHub that goes dead holds up nobody else, and not even the
// push it was for beyond its time.
func TestDeadConnection(t *testing.T) {
	t.Parallel()

	fake, dead := github(t), make(chan struct{})
	t.Cleanup(func() { close(dead) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/savid/a/git-upload-pack") {
			<-dead

			return
		}

		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.CloseClientConnections)

	r, _ := newReader(t)
	id, pack := commit(t, map[string][]byte{"f": []byte("x\n")})

	read := func(repo string, wait time.Duration) (time.Duration, error) {
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()

		start := time.Now()
		_, _, _, err := r.Read(ctx, repo, srv.URL+"/savid/"+repo, "real", []changes.Update{{Old: none, New: id, Ref: "refs/heads/x"}}, bytes.NewReader(pack))

		return time.Since(start), err
	}

	for range 2 {
		if took, err := read("a", 500*time.Millisecond); err == nil || took > 5*time.Second {
			t.Errorf("a dead connection: %v after %s", err, took)
		}
	}

	if took, err := read("b", 20*time.Second); err != nil {
		t.Errorf("another repo meanwhile: %v after %s", err, took)
	}
}

// The copy is fetched through the proxy that git-broker's own requests use,
// and through no other.
func TestFetchThroughProxy(t *testing.T) {
	fake := github(t)

	var asked atomic.Int64

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := (&http.Request{Header: http.Header{"Authorization": r.Header["Proxy-Authorization"]}}).BasicAuth(); user != "me" || password != "secret" {
			w.Header().Set("Proxy-Authenticate", "Basic")
			w.WriteHeader(http.StatusProxyAuthRequired)

			return
		}

		if r.URL.Host != "github.invalid" {
			t.Errorf("asked for %s", r.URL)
		}

		asked.Add(1)
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	address, err := url.Parse(strings.Replace(proxy.URL, "http://", "http://me:secret@", 1))
	if err != nil {
		t.Fatal(err)
	}

	// Only what git-broker decided counts, not what is around it.
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("ALL_PROXY", proxy.URL)

	id, pack := commit(t, map[string][]byte{"f": []byte("x\n")})

	for name, tc := range map[string]struct {
		proxy changes.Proxy
		works bool
	}{
		"through it":     {http.ProxyURL(address), true},
		"none for this":  {http.ProxyURL(nil), false}, // the name does not exist
		"none at all":    {nil, false},
		"a broken proxy": {func(*http.Request) (*url.URL, error) { return nil, errors.New("broken") }, false},
	} {
		asked.Store(0)

		r := changes.NewReader(t.TempDir(), tc.proxy)
		_, diff, _, readErr := r.Read(t.Context(), "a", "http://github.invalid/savid/a", "real", []changes.Update{{Old: none, New: id, Ref: "refs/heads/x"}}, bytes.NewReader(pack))

		r.Close()

		if (readErr == nil) != tc.works || strings.Contains(diff, "+x") != tc.works || (asked.Load() > 0) != tc.works {
			t.Errorf("%s: %v, %d requests, diff %q", name, readErr, asked.Load(), diff)
		}
	}
}
