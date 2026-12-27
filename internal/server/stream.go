package server

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/ogen-go/ogen/sse"

	"github.com/savid/git-broker/api/rest"
	"github.com/savid/git-broker/internal/broker"
)

const (
	// streamKeepalive is shorter than common proxy idle timeouts.
	streamKeepalive = 15 * time.Second
	// streamRetry is the reconnect delay sent to clients, in milliseconds.
	streamRetry = 2000
	// streamRecheck is how often a quiet stream makes sure its login still
	// exists. It is removed by another process, which wakes nobody here.
	streamRecheck = 5 * time.Second
	// streamBatch is how many events are read from the log at once.
	streamBatch = 100
)

func filter(types []rest.EventType, accounts []string) broker.EventFilter {
	f := broker.EventFilter{Accounts: accounts}
	for _, t := range types {
		f.Types = append(f.Types, broker.EventType(t))
	}

	return f
}

func (a *operations) ListEvents(ctx context.Context, params rest.ListEventsParams) (*rest.ListEventsOK, error) {
	if err := a.Broker.CheckEvent(ctx, params.After.Value); err != nil {
		return nil, err
	}

	page, err := a.Broker.ReadLog(ctx, params.After.Value, filter(params.Type, params.Account), params.Limit.Value)
	if err != nil {
		return nil, err
	}

	return present[rest.ListEventsOK](map[string]any{"events": page.Events, "readTo": page.Through, "prunedThrough": page.Pruned})
}

// StreamEvents follows the log. Each stream reads it from the database at its
// own pace, so there is no queue that a slow reader could fill, and nothing
// that a request has to wait for.
func (a *operations) StreamEvents(ctx context.Context, params rest.StreamEventsParams) (*rest.StreamEventsOK, error) {
	after := params.After
	if params.LastEventID.Set {
		after = params.LastEventID
	}

	if err := a.Broker.CheckEvent(ctx, after.Value); err != nil {
		return nil, err
	}

	if !after.Set {
		last, err := a.Broker.LastEvent(ctx)
		if err != nil {
			return nil, err
		}

		after.Value = last
	}

	from := callerOf(ctx)

	return &rest.StreamEventsOK{
		Events: func(ctx context.Context, sender rest.StreamEventsOKSender) error {
			return a.follow(ctx, sender, from, after.Value, filter(params.Type, params.Account))
		},
		KeepAlive: func(ctx context.Context, sender rest.StreamEventsOKSender) error {
			// ogen supplies the colon. Keep the spec's ": ping" comment.
			return sse.KeepAliveEvery(ctx, sender, streamKeepalive, " ping")
		},
	}, nil
}

func (a *operations) follow(ctx context.Context, sender rest.StreamEventsOKSender, from caller, after int64, f broker.EventFilter) error {
	if err := sender.Send(ctx, rest.StreamEventsOKEvent{
		ID: strconv.FormatInt(after, 10), Type: string(rest.EventTypeStreamReady), Retry: rest.NewOptInt(streamRetry),
		Data: rest.Event{ID: after, At: a.Now().UTC(), Type: rest.EventTypeStreamReady},
	}); err != nil {
		return err
	}

	recheck := time.NewTicker(streamRecheck)
	defer recheck.Stop()

	// seen is how far the log has been read, past events that the filter leaves
	// out. Of what is removed, only the events after it were missed.
	seen, told := after, int64(0)

	for {
		changed := a.Broker.Changed() // before reading, so that nothing is missed

		if _, err := a.Broker.AuthenticateLogin(ctx, from.secret, from.Machine); err != nil {
			return nil
		}

		page, err := a.Broker.ReadLog(ctx, seen, f, streamBatch)
		if err != nil {
			return err
		}

		if page.Pruned > max(seen, told) {
			if err = a.sendMissed(ctx, sender, after, page.Pruned); err != nil {
				return err
			}

			told = page.Pruned
		}

		if err = sendEvents(ctx, sender, page.Events); err != nil {
			return err
		}

		if n := len(page.Events); n > 0 {
			after = page.Events[n-1].ID
		}

		seen = page.Through

		if len(page.Events) == streamBatch {
			continue
		}

		select {
		case <-ctx.Done():
			return nil
		case <-a.shutdown:
			return nil
		case <-changed:
		case <-recheck.C:
		}
	}
}

func sendEvents(ctx context.Context, sender rest.StreamEventsOKSender, events []broker.Event) error {
	for _, e := range events {
		data, err := present[rest.Event](e)
		if err != nil {
			return err
		}

		if err = sender.Send(ctx, rest.StreamEventsOKEvent{ID: strconv.FormatInt(e.ID, 10), Type: string(e.Type), Data: *data}); err != nil {
			return err
		}
	}

	return nil
}

// sendMissed tells a reader that events were removed before it got to them. The
// message has the ID of the last event that was sent, so a reader that saves it
// skips nothing that is left.
func (a *operations) sendMissed(ctx context.Context, sender rest.StreamEventsOKSender, after, through int64) error {
	return sender.Send(ctx, rest.StreamEventsOKEvent{
		ID: strconv.FormatInt(after, 10), Type: string(rest.EventTypeStreamMissed),
		Data: rest.Event{
			ID: after, At: a.Now().UTC(), Type: rest.EventTypeStreamMissed,
			Reason: rest.NewOptString(fmt.Sprintf("events up to %d were removed from the log", through)),
		},
	})
}
