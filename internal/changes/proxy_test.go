package changes_test

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/savid/git-broker/internal/changes"
)

// The copy is fetched through the proxy that git-broker's own requests use,
// and through no other.
func TestFetchThroughProxy(t *testing.T) {
	fake := github(t)

	var asked, refusal atomic.Int64

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := (&http.Request{Header: http.Header{"Authorization": r.Header["Proxy-Authorization"]}}).BasicAuth(); user != "me" || password != odd && password != "" {
			// Some offer more than one way in, or do not say that a login helps.
			w.Header().Add("Proxy-Authenticate", "Negotiate")
			w.Header().Add("Proxy-Authenticate", `Basic realm="x"`)
			w.WriteHeader(int(refusal.Load()))

			return
		}

		if r.URL.Host != "github.invalid" {
			t.Errorf("asked for %s", r.URL)
		}

		asked.Add(1)
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	host := strings.TrimPrefix(proxy.URL, "http://")
	login := url.UserPassword("me", odd)

	// Only what git-broker decided counts, not what is around it.
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("ALL_PROXY", proxy.URL)

	id, pack := commit(t, map[string][]byte{"f": []byte("x\n")})

	for name, tc := range map[string]struct {
		proxy changes.Proxy
		works bool
	}{
		"through it":            {http.ProxyURL(&url.URL{Scheme: "http", User: login, Host: host}), true},
		"no password":           {http.ProxyURL(&url.URL{Scheme: "http", User: url.User("me"), Host: host}), true},
		"a path and a question": {http.ProxyURL(&url.URL{Scheme: "http", User: login, Host: host, Path: "/x", RawQuery: "y=1"}), true},
		"none for this":         {http.ProxyURL(nil), false}, // the name does not exist
		"none at all":           {nil, false},
		"a broken proxy":        {func(*http.Request) (*url.URL, error) { return nil, errors.New("broken " + odd) }, false},
		"an unknown kind":       {http.ProxyURL(&url.URL{Scheme: "socks4", User: login, Host: host}), false},
	} {
		for _, status := range []int64{http.StatusProxyAuthRequired, http.StatusForbidden} {
			refusal.Store(status)
			asked.Store(0)

			r := changes.NewReader(t.Context(), slog.New(slog.DiscardHandler), t.TempDir(), 0, tc.proxy)
			_, diff, _, readErr := r.Read(t.Context(), "a", "http://github.invalid/savid/a", "real", []changes.Update{{Old: none, New: id, Ref: "refs/heads/x"}}, bytes.NewReader(pack))

			r.Close()

			if (readErr == nil) != tc.works || strings.Contains(diff, "+x") != tc.works || (asked.Load() > 0) != tc.works {
				t.Errorf("%s, %d: %v, %d requests, diff %q", name, status, readErr, asked.Load(), diff)
			}

			if readErr != nil && strings.Contains(readErr.Error(), "p@ss") {
				t.Errorf("%s: the error holds the password: %v", name, readErr)
			}
		}
	}
}

// odd is a password that is spelt differently in an address.
const odd = `p@ss:w/o?r#d%+ &é"'\`

// What git says about a proxy goes to the daemon's log, without its login.
func TestProxyLoginIsNotLogged(t *testing.T) {
	t.Parallel()

	id, pack := commit(t, map[string][]byte{"f": []byte("x\n")})

	for _, address := range []url.URL{
		{Scheme: "http", User: url.UserPassword("me", odd), Host: "127.0.0.1:1"},
		{Scheme: "http", User: url.UserPassword("me", odd+"\n"), Host: "127.0.0.1:1"}, // git refuses a line end, and shows it all
		{Scheme: "http", User: url.UserPassword("me", odd+"\r"), Host: "127.0.0.1:1"},
		{Scheme: "https", User: url.UserPassword("me", odd), Host: "127.0.0.1:1", Path: "/x"},
		{Scheme: "socks5", User: url.UserPassword("me", odd), Host: "127.0.0.1:1"},
		{Scheme: "http", User: url.UserPassword("p@ss\n", ""), Host: "127.0.0.1:1"},
		{Scheme: "http", User: url.User("p@ss\n"), Host: "nosuch.invalid:1"},
	} {
		r := changes.NewReader(t.Context(), slog.New(slog.DiscardHandler), t.TempDir(), 0, http.ProxyURL(&address))
		_, _, _, err := r.Read(t.Context(), "a", "https://github.invalid/savid/a", "real", []changes.Update{{Old: none, New: id, Ref: "refs/heads/x"}}, bytes.NewReader(pack))

		r.Close()

		if err == nil {
			t.Fatalf("%q worked", address.Redacted())
		}

		for _, part := range []string{"p@ss", "p%40ss", "w/o", "w%2Fo", "r#d", "r%23d"} {
			if strings.Contains(err.Error(), part) {
				t.Errorf("%q: the error holds %q: %v", address.Redacted(), part, err)
			}
		}
	}
}

// Without a port, a proxy is where Go looks for it. git would take 1080.
func TestProxyWithoutPort(t *testing.T) {
	t.Parallel()

	id, pack := commit(t, map[string][]byte{"f": []byte("x\n")})

	for scheme, port := range map[string]string{"http": "80", "https": "443", "socks5": "1080"} {
		r := changes.NewReader(t.Context(), slog.New(slog.DiscardHandler), t.TempDir(), 0, http.ProxyURL(&url.URL{Scheme: scheme, Host: "nosuch.invalid"}))
		by, err := changes.Through(r, "https://github.invalid/savid/a")

		_, _, _, readErr := r.Read(t.Context(), "a", "https://github.invalid/savid/a", "real", []changes.Update{{Old: none, New: id, Ref: "refs/heads/x"}}, bytes.NewReader(pack))

		r.Close()

		if err != nil || readErr == nil || !slices.ContainsFunc(by, func(s string) bool { return strings.HasSuffix(s, "nosuch.invalid:"+port) }) {
			t.Errorf("%s: %v, %v, %v", scheme, by, err, readErr)
		}
	}
}

// The token stays with the server it is for.
func TestRedirectIsNotFollowed(t *testing.T) {
	t.Parallel()

	var strayed atomic.Int64

	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { strayed.Add(1) }))
	t.Cleanup(other.Close)

	fake := github(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/savid/moved/"):
			w.Header().Set("Location", other.URL+r.URL.RequestURI())
			w.WriteHeader(http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/savid/old/"): // a renamed repo
			w.Header().Set("Location", "/savid/a/"+strings.TrimPrefix(r.URL.RequestURI(), "/savid/old/"))
			w.WriteHeader(http.StatusMovedPermanently)
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	r, _ := newReader(t)
	id, pack := commit(t, map[string][]byte{"f": []byte("x\n")})

	for name, works := range map[string]bool{"moved": false, "old": false, "a": true} {
		if _, _, _, err := r.Read(t.Context(), name, srv.URL+"/savid/"+name, "real", []changes.Update{{Old: none, New: id, Ref: "refs/heads/x"}}, bytes.NewReader(pack)); (err == nil) != works {
			t.Errorf("%s: %v", name, err)
		}
	}

	if n := strayed.Load(); n != 0 {
		t.Errorf("another server got %d requests", n)
	}
}
