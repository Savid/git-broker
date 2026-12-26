package gateway

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/savid/git-broker/internal/github"
)

// slots counts what each account has running.
type slots struct {
	max int

	mu    sync.Mutex
	taken map[string]int
}

func (s *slots) take(account string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.taken[account] >= s.max {
		return false
	}

	s.taken[account]++

	return true
}

func (s *slots) free(account string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.taken[account]--; s.taken[account] == 0 {
		delete(s.taken, account)
	}
}

// bodyWait is how long a client can take to send an API call, or to send
// anything more of an upload.
const bodyWait = time.Minute

// timedBody gives up on a client that does not send its request.
type timedBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	until time.Time // zero for an upload, which can take as long as it moves
}

// limitBody bounds how long the request's body can take.
func (x *exchange) limitBody() {
	if x.r.Body == http.NoBody {
		return
	}

	b := &timedBody{ReadCloser: x.r.Body, rc: http.NewResponseController(x.w)}
	if !x.git && !strings.HasPrefix(x.r.URL.Path, github.UploadsPrefix+"/") {
		b.until = time.Now().Add(bodyWait)
	}

	x.r.Body = b
}

func (b *timedBody) Read(p []byte) (int, error) {
	until := b.until
	if until.IsZero() {
		until = time.Now().Add(bodyWait)
	}

	_ = b.rc.SetReadDeadline(until) // not every test's connection has one

	n, err := b.ReadCloser.Read(p)
	if err != nil {
		// The server now watches the connection for the client leaving.
		_ = b.rc.SetReadDeadline(time.Time{})
	}

	return n, err
}
