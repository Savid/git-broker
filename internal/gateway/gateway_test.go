package gateway

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/internal/github"
	"github.com/savid/git-broker/pkg/policy"
)

// Nothing is passed on without a decision, whatever a later change here gets
// wrong.
func TestForwardNeedsADecision(t *testing.T) {
	t.Parallel()

	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("it reached GitHub") }))
	t.Cleanup(up.Close)

	api, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}

	tokens := t.TempDir()
	if err = os.WriteFile(filepath.Join(tokens, "default"), []byte("real"), 0o600); err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.DiscardHandler)

	b, err := broker.Open(t.Context(), log, filepath.Join(t.TempDir(), "db"), broker.Options{})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = b.Close() })

	gh := github.New(github.Config{Server: "github.com", Web: api, API: api, Uploads: api, Tokens: tokens})
	g := New(log, Config{Broker: b, Servers: []Server{gh}, API: gh})

	for range 50 {
		w := httptest.NewRecorder()
		x := &exchange{Gateway: g, server: gh, w: w, r: httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/repos/savid/a/git/refs/heads/main", http.NoBody)}
		x.call = &github.Call{Needs: []policy.Need{{Action: policy.Push, Repo: "github.com/savid/a"}}}
		x.forward(broker.Ticket{})

		if w.Code != http.StatusForbidden {
			t.Fatalf("answered %d", w.Code)
		}
	}
}
