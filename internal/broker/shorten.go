package broker

import (
	"fmt"
	"slices"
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
	maxPath   = 4 << 10 // of the path of an API call
	maxFiles  = 128 << 10
)

// shorten bounds an event.
func (e Event) shorten() Event {
	e.Reason = cut(e.Reason, maxReason)

	needs := make([]policy.Need, len(e.Needs))
	for i, n := range e.Needs {
		n.Repo, n.Ref, n.Detail = cut(n.Repo, maxField), cut(n.Ref, maxField), cut(n.Detail, maxField)
		needs[i] = n
	}

	// At least one fits, because its fields do.
	needs = fit(needs, maxLogged)
	e.Needs, e.NeedsOmitted = needs, len(e.Needs)-len(needs)

	return e
}

// fit returns the items that fit into most bytes, in their order. The shortest
// go first: whoever made the list picks its order and can put anything into it,
// but one long name takes no short one's place.
func fit[T any](list []T, most int) []T {
	sizes, order := make([]int, len(list)), make([]int, len(list))
	for i := range list {
		sizes[i], order[i] = len(toJSON(list[i]))+1, i
	}

	slices.SortStableFunc(order, func(a, b int) int { return sizes[a] - sizes[b] })

	kept, size := 0, 0
	for kept < len(order) && size+sizes[order[kept]] <= most {
		size += sizes[order[kept]]
		kept++
	}

	order = order[:kept]
	slices.Sort(order)

	out := make([]T, kept)
	for i, from := range order {
		out[i] = list[from]
	}

	return out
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

// shorten bounds what an approval shows. Each branch gets the same share for its
// files, so that a long list cannot hide what happens to another one.
func (d Details) shorten() Details {
	list, left := make([]changes.Change, len(d.Changes)), 0

	for i, c := range d.Changes {
		files := make([]changes.File, len(c.Files))
		for k, f := range c.Files {
			f.Path = cut(f.Path, maxField)
			files[k] = f
		}

		c.Files = fit(files, maxFiles/len(d.Changes))
		left += len(files) - len(c.Files)
		list[i] = c
	}

	d.Changes = list

	if left > 0 {
		d = d.noting(fmt.Sprintf("the lists of files leave out %d changed files", left))
	}

	if d.Request != nil {
		r := *d.Request
		r.Path = cut(r.Path, maxPath)
		d.Request = &r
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
