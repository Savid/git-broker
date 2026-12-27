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
	rc *http.ResponseController
	// upload can take as long as it moves. Anything else has until, which
	// starts when it is first read: a session may have to be extended before.
	upload bool
	until  time.Time
}

// limitBody bounds how long the request's body can take.
func (x *exchange) limitBody() {
	if x.r.Body == http.NoBody {
		return
	}

	x.r.Body = &timedBody{
		ReadCloser: x.r.Body, rc: http.NewResponseController(x.w),
		upload: x.git || strings.HasPrefix(x.r.URL.Path, github.UploadsPrefix+"/"),
	}
}

func (b *timedBody) Read(p []byte) (int, error) {
	if b.upload || b.until.IsZero() {
		b.until = time.Now().Add(bodyWait)
	}

	_ = b.rc.SetReadDeadline(b.until) // not every test's connection has one

	n, err := b.ReadCloser.Read(p)
	if err != nil {
		// The server now watches the connection for the client leaving.
		_ = b.rc.SetReadDeadline(time.Time{})
	}

	return n, err
}
