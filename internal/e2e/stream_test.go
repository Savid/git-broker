package e2e_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/internal/broker"
)

type subscriber struct {
	t     *testing.T
	body  io.ReadCloser
	lines *bufio.Scanner
}

type message struct {
	id, kind string
	event    event
}

func (l *lab) subscribe(srv *httptest.Server, login, query, lastID string) (*subscriber, int) {
	l.t.Helper()

	ctx, cancel := context.WithTimeout(l.t.Context(), 20*time.Second)
	l.t.Cleanup(cancel)

	r, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/events/stream"+query, http.NoBody)
	if err != nil {
		l.t.Fatal(err)
	}

	r.Header.Set("Authorization", "Bearer "+login)

	if lastID != "" {
		r.Header.Set("Last-Event-ID", lastID)
	}

	res, err := srv.Client().Do(r)
	if err != nil {
		l.t.Fatal(err)
	}

	l.t.Cleanup(func() { _ = res.Body.Close() })

	return &subscriber{t: l.t, body: res.Body, lines: bufio.NewScanner(res.Body)}, res.StatusCode
}

// next returns the next event, or false when the stream ends.
func (s *subscriber) next() (message, bool) {
	s.t.Helper()

	var m message

	for s.lines.Scan() {
		line := s.lines.Text()

		if v, ok := strings.CutPrefix(line, "id: "); ok {
			m.id = v
		} else if v, ok = strings.CutPrefix(line, "event: "); ok {
			m.kind = v
		} else if v, ok = strings.CutPrefix(line, "data: "); ok {
			if err := json.Unmarshal([]byte(v), &m.event); err != nil {
				s.t.Fatal(err)
			}
		} else if line == "" && m.kind != "" {
			return m, true
		}
	}

	return m, false
}

func (s *subscriber) want(kind string) message {
	s.t.Helper()

	m, ok := s.next()
	if !ok || m.kind != kind || m.id != strconv.FormatInt(m.event.ID, 10) {
		s.t.Fatalf("got %+v (%v), want %s", m, ok, kind)
	}

	return m
}

func TestStream(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{hold: 50 * time.Millisecond})
	savid := l.admin()
	reader := l.login("reader", broker.ReadEvents)
	srv := httptest.NewServer(from(toolIP, l.manage))
	t.Cleanup(srv.Close)

	login := savid.account("container", "12h", grants())
	savid.account("other", "12h", grants())

	// A live subscriber to one kind of event of one account.
	approvals, code := l.subscribe(srv, reader, "?type=approval.requested&type=approval.allowed&account=container", "")
	if code != http.StatusOK {
		t.Fatalf("subscribing = %d", code)
	}

	first := approvals.want("stream.ready")

	c := l.container(agentIP, login)
	c.clone()
	c.refused("cd a && git push origin HEAD:main", "(a-1)")

	if m := approvals.want("approval.requested"); m.event.Approval != "a-1" || m.event.Account != "container" {
		t.Errorf("got %+v", m.event)
	}

	// It goes away and misses the answer.
	_ = approvals.body.Close()

	savid.answer("allow", "")
	c.ok("cd a && git push origin HEAD:main")

	again, _ := l.subscribe(srv, reader, "?type=approval.requested&type=approval.allowed", first.id)
	again.want("stream.ready")
	again.want("approval.requested")

	if m := again.want("approval.allowed"); m.event.By != "savid" {
		t.Errorf("got %+v", m.event)
	}

	// Everything since the start, by the other way to say so, matches the log.
	all, _ := l.subscribe(srv, reader, "?after=0", "")
	all.want("stream.ready")

	for _, e := range savid.events() {
		if m := all.want(e.Type); m.event.ID != e.ID {
			t.Errorf("the stream has %d where the log has %d", m.event.ID, e.ID)
		}
	}

	// It ends with its login.
	if err := l.broker.RemoveLogin(t.Context(), "reader"); err != nil {
		t.Fatal(err)
	}

	for {
		if _, ok := all.next(); !ok {
			break
		}
	}

	if _, code = l.subscribe(srv, reader, "", ""); code != http.StatusUnauthorized {
		t.Errorf("subscribing with a removed login = %d", code)
	}

	if _, code = l.subscribe(srv, login, "", ""); code != http.StatusUnauthorized {
		t.Errorf("a service account subscribing = %d", code)
	}
}

// Subscribers that never read do not hold up git.
func TestStuckSubscriber(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{})
	savid := l.admin()
	reader := l.login("reader", broker.ReadEvents)
	srv := httptest.NewServer(from(toolIP, l.manage))
	t.Cleanup(srv.Close)

	c := l.container(agentIP, savid.account("container", "12h", grants()))
	c.clone()

	for range 20 {
		l.subscribe(srv, reader, "?after=0", "")
	}

	// Far more events than the connections can buffer.
	client := broker.Client{Account: "container", Session: "container"}
	long := strings.Repeat("x", 4000)

	for range 2000 {
		if err := l.broker.NoteRefusal(t.Context(), client, nil, long); err != nil {
			t.Fatal(err)
		}
	}

	start := time.Now()

	c.ok("cd a && git fetch && git push origin HEAD:agent/x")

	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("git took %s", took)
	}

	if !slices.ContainsFunc(savid.events("request.finished"), func(e event) bool { return e.Status == http.StatusOK }) {
		t.Error("no request finished")
	}
}

// A reader that was away for longer than events are kept is told that it missed
// some, once, and then gets what is left. One that saw them all is not, even if
// its filter left them out.
func TestStreamAfterPruning(t *testing.T) {
	t.Parallel()

	l := newLab(t, options{keepLog: 48 * time.Hour})
	savid := l.admin()
	reader := l.login("reader", broker.ReadEvents)
	srv := httptest.NewServer(from(toolIP, l.manage))
	t.Cleanup(srv.Close)

	savid.account("container", "12h", grants())

	note := func(account, reason string) {
		if err := l.broker.NoteRefusal(t.Context(), broker.Client{Account: account}, nil, reason); err != nil {
			t.Fatal(err)
		}
	}

	note("container", "old")
	note("other", "old, and for the reader")
	note("container", "old, and left out by its filter")

	// All of them are there before the reader begins. So once it has the one it
	// asked for, it has read past the last one too.
	watching, _ := l.subscribe(srv, reader, "?after=0&type=request.refused&account=other", "")
	watching.want("stream.ready")
	first := watching.want("request.refused")

	for range 3 { // as it passes while git-broker runs
		if err := l.broker.Prune(t.Context()); err != nil {
			t.Fatal(err)
		}

		l.later(24*time.Hour - time.Minute)
	}

	note("container", "new")

	if err := l.broker.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}

	note("other", "for the reader")
	watching.want("request.refused")

	for _, last := range []string{"0", first.id} {
		away, _ := l.subscribe(srv, reader, "?type=request.refused", last)
		away.want("stream.ready")

		if m := away.want("stream.missed"); m.id != last || !strings.Contains(m.event.Reason, "were removed") {
			t.Errorf("got %+v", m)
		}

		if m := away.want("request.refused"); m.event.Reason != "new" {
			t.Errorf("got %+v", m.event)
		}

		away.want("request.refused")
	}

	var page struct {
		Events        []event
		ReadTo        int64
		PrunedThrough int64
	}

	if code := savid.call(http.MethodGet, "/events?after="+first.id, nil, &page); code != http.StatusOK || len(page.Events) == 0 || page.PrunedThrough <= first.event.ID {
		t.Errorf("got %+v", page)
	}

	// A filter that finds nothing does not hold a reader back.
	if code := savid.call(http.MethodGet, "/events?type=login.refused", nil, &page); code != http.StatusOK || len(page.Events) != 0 || page.ReadTo <= page.PrunedThrough {
		t.Errorf("got %+v", page)
	}

	// Whoever saw the last one that was removed missed nothing.
	current, _ := l.subscribe(srv, reader, "?type=request.refused", strconv.FormatInt(page.PrunedThrough, 10))
	current.want("stream.ready")
	current.want("request.refused")
}
