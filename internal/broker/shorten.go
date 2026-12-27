package broker

import (
	"fmt"
	"strings"

	"github.com/savid/git-broker/internal/changes"
	"github.com/savid/git-broker/pkg/policy"
)

// What a request makes git-broker keep is bounded here, in bytes as they are
// stored: a client picks the names, and one byte of a name can take six in
// JSON.
const (
	maxField  = 1 << 10 // of one name in an event
	maxLogged = 4 << 10 // of an event's needs
	maxReason = 4 << 10 // of an event's reason
	maxFiles  = 128 << 10
)

// shorten bounds an event.
func (e Event) shorten() Event {
	e.Reason = cut(e.Reason, maxReason)

	kept, size := []policy.Need(nil), 0

	for _, n := range e.Needs {
		n.Repo, n.Ref, n.Detail = cut(n.Repo, maxField), cut(n.Ref, maxField), cut(n.Detail, maxField)

		// The first one always fits, because its fields do.
		if size += len(toJSON(n)); size > maxLogged {
			break
		}

		kept = append(kept, n)
	}

	e.Needs, e.NeedsOmitted = kept, len(e.Needs)-len(kept)

	return e
}

// cut shortens s until it takes no more than most bytes as JSON.
func cut(s string, most int) string {
	size := len(toJSON(s))
	if size <= most {
		return s
	}

	const mark = "[cut]"

	for size > most {
		s = strings.ToValidUTF8(s[:min(len(s)*(most-len(mark))/size, len(s)-1)], "")
		size = len(toJSON(s + mark))
	}

	return s + mark
}

// limitFiles bounds the list of files that an approval shows. Each branch gets
// the same share, so that a long list cannot hide what happens to another one.
func (d Details) limitFiles() Details {
	list, left := make([]changes.Change, len(d.Changes)), 0

	for i, c := range d.Changes {
		size, kept := 0, 0

		for ; kept < len(c.Files); kept++ {
			if size += len(toJSON(c.Files[kept])) + 1; size > maxFiles/len(d.Changes) {
				break
			}
		}

		left += len(c.Files) - kept
		c.Files = c.Files[:kept]
		list[i] = c
	}

	d.Changes = list

	if left > 0 {
		d = d.noting(fmt.Sprintf("the lists of files leave out %d changed files", left))
	}

	return d
}

func (d Details) noting(text string) Details {
	if d.Note != "" {
		text = d.Note + "; " + text
	}

	d.Note = text

	return d
}

// ended is what is kept of the details once the approval has ended: which
// commits it was about, without the lists and the request's body.
func (d Details) ended() Details {
	list, dropped := make([]changes.Change, len(d.Changes)), false

	for i, c := range d.Changes {
		dropped = dropped || len(c.Files) > 0
		c.Files = []changes.File{}
		list[i] = c
	}

	d.Changes = list

	if d.Request != nil && d.Request.Body != "" {
		d.Request, dropped = &APIRequest{Method: d.Request.Method, Path: d.Request.Path}, true
	}

	if dropped {
		d = d.noting("the files and the request's body are only kept until the approval ends")
	}

	return d
}
