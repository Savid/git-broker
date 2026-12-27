package changes_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/changes"
)

// wantCopies waits until these are left: room is made after the answer.
func wantCopies(t *testing.T, dir string, repos ...string) {
	t.Helper()

	var got []string

	for range 200 {
		got = nil

		found, _ := filepath.Glob(filepath.Join(dir, "example.com", "savid", "*"))
		for _, path := range found {
			got = append(got, filepath.Base(path))
		}

		if slices.Equal(got, repos) {
			return
		}

		time.Sleep(25 * time.Millisecond)
	}

	t.Errorf("the copies are %v, want %v", got, repos)
}

// The copies that were used longest ago make room. The last one used stays,
// however large it is, and so does one that a fetch still works in.
func TestCopiesMakeRoom(t *testing.T) {
	t.Parallel()

	fake, slow, reached := github(t), make(chan struct{}), make(chan struct{}, 1)
	if err := fake.AddRepo("savid/slow", true); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/savid/slow/git-upload-pack") {
			select {
			case reached <- struct{}{}:
			default:
			}

			<-slow
		}

		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	r := changes.NewReader(t.Context(), slog.New(slog.DiscardHandler), dir, 1)
	id, pack := commit(t, map[string][]byte{"f": []byte("x\n")})

	read := func(repo string) error {
		_, _, _, err := r.Read(t.Context(), "example.com/savid/"+repo, srv.URL+"/savid/"+repo, "real",
			[]changes.Update{{Old: none, New: id, Ref: "refs/heads/x"}}, bytes.NewReader(pack))

		return err
	}

	busy := make(chan error, 1)
	go func() { busy <- read("slow") }()

	<-reached

	for _, repo := range []string{"a", "b"} {
		if err := read(repo); err != nil {
			t.Fatal(err)
		}

		wantCopies(t, dir, repo, "slow")
	}

	close(slow)

	if err := <-busy; err != nil {
		t.Errorf("the one in use: %v", err)
	}

	// Once removed, it is fetched again.
	if err := read("a"); err != nil {
		t.Fatal(err)
	}

	wantCopies(t, dir, "a")
	r.Close()

	if left, _ := filepath.Glob(filepath.Join(dir, "push-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

// Starting with a lower limit makes room at once, and no limit keeps all.
func TestCopiesAtStart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	long := time.Now().Add(-time.Hour)

	for i, name := range []string{"new", "older", "oldest"} {
		path := filepath.Join(dir, "example.com", "savid", name)
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(path, "HEAD"), make([]byte, 1000), 0o600); err != nil {
			t.Fatal(err)
		}

		used := long.Add(-time.Duration(i) * time.Hour)
		if err := os.Chtimes(path, used, used); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		size int64
		left []string
	}{
		{0, []string{"new", "older", "oldest"}},
		{3000, []string{"new", "older", "oldest"}},
		{2999, []string{"new", "older"}},
		{1, []string{"new"}},
	} {
		r := changes.NewReader(t.Context(), slog.New(slog.DiscardHandler), dir, tc.size)
		wantCopies(t, dir, tc.left...)
		r.Close()
	}
}
