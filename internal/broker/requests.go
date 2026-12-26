package broker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/savid/git-broker/pkg/policy"
)

// Ticket is an admitted request. Its log entry exists before the request is
// passed on.
type Ticket struct {
	Client Client
	event  int64
	needs  []policy.Need
	at     time.Time
	used   []string
}

// Admitted reports whether Check issued the ticket.
func (t Ticket) Admitted() bool { return t.event != 0 }

// Standing says whether a client can do anything at all.
func (b *Broker) Standing(ctx context.Context, c Client) (policy.Decision, error) {
	r, err := load(ctx, b.read, c, b.opt.Now(), nil)
	if err != nil {
		return policy.Decision{}, err
	}

	return policy.Standing(r), nil
}

// Check decides on a request. An allowed one is logged and spends any
// single-use approval it relied on; a refused one is logged. One that needs an
// approval is neither, until Raise.
func (b *Broker) Check(ctx context.Context, c Client, needs []policy.Need) (Ticket, policy.Decision, error) {
	var (
		ticket Ticket
		d      policy.Decision
	)

	err := b.write(ctx, func(ctx context.Context, t *tx) error {
		r, err := load(ctx, t, c, t.now, nil)
		if err != nil {
			return err
		}

		r.Needs = needs
		d = policy.Decide(r)

		switch d.Verdict {
		case policy.Ask:
			return nil
		case policy.Refuse:
			_, err = t.event(ctx, Event{Type: RequestRefused, Needs: needs, Reason: d.Reason}.of(c))

			return err
		case policy.Allow:
		}

		for _, id := range d.Used {
			a, readErr := readApproval(ctx, t, id)
			if readErr != nil {
				return readErr
			}

			if err = t.endApproval(ctx, a, Used, Event{Type: ApprovalEnded, Reason: "used"}); err != nil {
				return err
			}
		}

		ticket = Ticket{Client: c, needs: needs, at: t.now, used: d.Used}
		ticket.event, err = t.event(ctx, Event{Type: RequestAllowed, Needs: needs, Approval: strings.Join(d.Relied, " ")}.of(c))

		return err
	})

	return ticket, d, err
}

// NoteRefusal logs a request that was refused before or after the policy.
func (b *Broker) NoteRefusal(ctx context.Context, c Client, needs []policy.Need, reason string) error {
	return b.write(ctx, func(ctx context.Context, t *tx) error {
		_, err := t.event(ctx, Event{Type: RequestRefused, Needs: needs, Reason: reason}.of(c))

		return err
	})
}

// Finish logs how an admitted request ended.
func (b *Broker) Finish(ctx context.Context, t Ticket, status int, reason string) error {
	return b.write(ctx, func(ctx context.Context, w *tx) error {
		_, err := w.event(ctx, Event{Type: RequestFinished, Request: t.event, Status: status, Reason: reason}.of(t.Client))

		return err
	})
}

// Watch returns once an admitted request may no longer run, with the reason,
// or when ctx ends, with "". A new limit, a removed grant or a revoked token,
// approval or session stops it. Running out of time does not: an upload that
// has started can finish.
func (b *Broker) Watch(ctx context.Context, t Ticket) string {
	for {
		changed := b.Changed()

		// Judged at the time it was admitted, so that only changes count.
		r, err := load(ctx, b.read, t.Client, t.at, t.used)
		if ctx.Err() != nil {
			return ""
		}

		r.Needs = t.needs

		switch d := policy.Decide(r); {
		case errors.Is(err, ErrUnauthenticated):
			return "its token was revoked"
		case err != nil:
			return fmt.Sprintf("its access could not be checked: %v", err)
		case d.Verdict == policy.Refuse:
			return d.Reason
		case d.Verdict == policy.Ask:
			return "its approval was revoked"
		}

		select {
		case <-changed:
		case <-ctx.Done():
			return ""
		}
	}
}

// Preview decides on needs without logging or spending anything.
func (b *Broker) Preview(ctx context.Context, c Client, needs []policy.Need) (policy.Decision, error) {
	r, err := load(ctx, b.read, c, b.opt.Now(), nil)
	if err != nil {
		return policy.Decision{}, err
	}

	r.Needs = needs

	return policy.Decide(r), nil
}
