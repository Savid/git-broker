package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/internal/changes"
	"github.com/savid/git-broker/internal/github"
	"github.com/savid/git-broker/pkg/policy"
)

// maxMessage is what fits in one line of git's side band.
const maxMessage = 900

// hold asks for approval and waits a while for the answer. It returns nil on
// a yes.
func (x *exchange) hold(ask []policy.Need, details func() broker.Details) error {
	id, err := x.Broker.Raise(x.r.Context(), x.client, ask, details)
	if err != nil {
		return err
	}

	x.tell(fmt.Sprintf("waiting for approval %s: %s", id, ask[0]))

	status, err := x.Broker.Wait(x.r.Context(), id, x.Hold)

	switch {
	case err != nil:
		return err
	case status == broker.Allowed, status == broker.Used:
		x.tell("allowed")

		return nil
	case status == broker.Pending:
		return broker.RefusedError{Reason: fmt.Sprintf("%s needs approval, and nobody has answered yet (%s). Run the same command again after a yes", ask[0], id)}
	}

	return broker.RefusedError{Reason: fmt.Sprintf("%s was not allowed (%s is %s)", ask[0], id, status)}
}

// maxShown is how much of a request's body an approval shows.
const maxShown = 64 << 10

// details works out what the request would change, for whoever answers. If it
// cannot, it says so, and the question is still asked.
func (x *exchange) details() broker.Details {
	d := broker.Details{Request: (*broker.APIRequest)(x.call.Write)}

	var notes []string

	if d.Request != nil && len(d.Request.Body) > maxShown {
		cut := *d.Request
		cut.Body = cut.Body[:maxShown] + " [cut]"
		d.Request = &cut
		notes = append(notes, "the request is longer than what is shown")
	}

	if d.Request != nil && x.call.Merge == nil && slices.ContainsFunc(x.call.Needs, func(n policy.Need) bool { return n.Action == policy.Push }) {
		notes = append(notes, "this changes a branch through the API, and git-broker shows the request, not what it changes")
	}

	ctx, cancel := context.WithTimeout(x.r.Context(), readDetails)
	defer cancel()

	var err error

	switch {
	case x.call.Push != nil && len(x.call.Push.Updates) > 0:
		err = x.pushDetails(ctx, &d)
	case x.call.Merge != nil:
		err = x.mergeDetails(ctx, &d)
	}

	if err != nil {
		x.log.WarnContext(ctx, "could not work out the changes", "error", err)

		note := "git-broker could not work out the changes"
		if reason := changes.Reason(err); reason != "" {
			note += ": " + reason
		}

		notes = append(notes, note)
	}

	if d.Note != "" {
		notes = append(notes, d.Note)
	}

	d.Note = strings.Join(notes, "; ")

	return d
}

func (x *exchange) pushDetails(ctx context.Context, d *broker.Details) error {
	repo := x.call.Needs[0].Repo

	token, err := x.GitHub.Token(x.call.Needs)
	if err != nil {
		d.Note = "its token for this repo could not be read"

		return err
	}

	kept, ok := x.r.Body.(*keptPush)
	if !ok {
		return errors.New("the push was not kept")
	}

	updates := make([]changes.Update, len(x.call.Push.Updates))
	for i, u := range x.call.Push.Updates {
		updates[i] = changes.Update(u)
	}

	if err = kept.toPack(); err != nil {
		return err
	}

	address := strings.TrimSuffix(x.GitHub.Web.String(), "/") + "/" + strings.TrimPrefix(repo, x.GitHub.Server+"/")
	d.Changes, d.Diff, d.Note, err = x.Changes.Read(ctx, repo, address, token, updates, kept.File)

	return errors.Join(err, kept.rewind())
}

func (x *exchange) mergeDetails(ctx context.Context, d *broker.Details) error {
	token, err := x.GitHub.Token(x.call.Needs)
	if err != nil {
		d.Note = "its token for this repo could not be read"

		return err
	}

	files, missing, err := x.GitHub.MergeFiles(ctx, *x.call.Merge, token)
	if err != nil {
		d.Note = "GitHub did not say what the pull request changes"

		return err
	}

	c := changes.Change{Ref: "pull request #" + x.call.Merge.Number + " into " + x.call.Merge.Base, NewCommit: x.call.Merge.Head, Files: []changes.File{}}

	var diff strings.Builder

	for _, f := range files {
		c.Files = append(c.Files, changes.File{Path: f.Filename, Additions: f.Additions, Deletions: f.Deletions})
		// No line of a patch starts with an equals sign, and a quoted name
		// has no line end, so neither can make up a heading.
		fmt.Fprintf(&diff, "=== %q (%s)\n%s\n", f.Filename, f.Status, f.Patch)
	}

	d.Changes = []changes.Change{c}
	d.Diff, d.Note = changes.Cut(diff.String(), missing, false)

	return nil
}

// keptPush is an upload that has been read to the end, so that git-broker can
// look inside while the client waits.
type keptPush struct {
	*os.File
}

// keepPush stores the upload in a file that disappears with the request.
func (x *exchange) keepPush() error {
	if _, done := x.r.Body.(*keptPush); done {
		return nil
	}

	if !x.kept.take(x.client.Account) {
		return broker.RefusedError{Reason: "this account already has too many pushes waiting"}
	}

	kept, size, err := x.save()
	if err != nil {
		x.kept.free(x.client.Account)

		return err
	}

	x.r.Body, x.r.ContentLength, x.r.TransferEncoding = kept, size, nil

	return nil
}

func (x *exchange) save() (*keptPush, int64, error) {
	f, err := os.CreateTemp(x.Temp, "push-")
	if err != nil {
		return nil, 0, err
	}

	_ = os.Remove(f.Name())

	// Reading fails if the client leaves, and writing if the disk is full.
	upload := &readError{Reader: http.MaxBytesReader(nil, x.r.Body, maxUpload)}

	size, err := io.Copy(f, upload)
	if err == nil {
		kept := &keptPush{f}

		return kept, size, kept.rewind()
	}

	_ = f.Close()

	if upload.err != nil {
		return nil, 0, broker.RefusedError{Reason: "the push broke off, or is too large to wait for an approval"}
	}

	return nil, 0, fmt.Errorf("keeping a push: %w", err)
}

// readError remembers that reading failed.
type readError struct {
	io.Reader
	err error
}

func (r *readError) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}

	return n, err
}

func (k *keptPush) rewind() error {
	_, err := k.Seek(0, io.SeekStart)

	return err
}

// toPack moves past the branch names, and any push options, to the commits.
func (k *keptPush) toPack() error {
	if err := k.rewind(); err != nil {
		return err
	}

	return github.SkipToPack(k)
}

// tell shows a message in the terminal of someone who pushes, while the push
// waits. Nothing else can show one.
func (x *exchange) tell(text string) {
	if x.call == nil || x.call.Push == nil || !x.call.Push.SideBand {
		return
	}

	if !x.telling {
		x.telling = true
		x.w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		x.w.Header().Set("Cache-Control", "no-cache")
		x.w.WriteHeader(http.StatusOK)
	}

	_, _ = io.WriteString(x.w, pktLine("\x02"+message(text)))
	_ = http.NewResponseController(x.w).Flush()
}

func message(text string) string {
	if len(text) > maxMessage {
		text = strings.ToValidUTF8(text[:maxMessage], "") + "…"
	}

	return "git-broker: " + text + "\n"
}

func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// reject answers a refused request in the form its client shows best.
func (x *exchange) reject(why string) {
	if x.call == nil || x.call.Push == nil || len(x.call.Push.Updates) == 0 {
		x.refuse(http.StatusForbidden, why)

		return
	}

	// Git shows the reason only once its upload has been read.
	if _, kept := x.r.Body.(*keptPush); !kept {
		_, _ = io.Copy(io.Discard, http.MaxBytesReader(nil, x.r.Body, maxUpload))
	}

	var report strings.Builder

	report.WriteString(pktLine("unpack ok\n"))

	for _, u := range x.call.Push.Updates {
		report.WriteString(pktLine("ng " + u.Ref + " refused by git-broker\n"))
	}

	report.WriteString("0000")

	if x.call.Push.SideBand {
		x.tell(why)
		_, _ = io.WriteString(x.w, pktLine("\x01"+report.String())+"0000")

		return
	}

	x.w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	_, _ = io.WriteString(x.w, report.String())
}

// deny logs a refusal that the policy did not make, and answers it.
func (x *exchange) deny(needs []policy.Need, why string) {
	x.note(needs, why)
	x.reject(why)
}

func (x *exchange) note(needs []policy.Need, why string) {
	if err := x.Broker.NoteRefusal(x.r.Context(), x.client, needs, why); err != nil {
		x.log.ErrorContext(x.r.Context(), "could not log a refusal", "error", err)
	}
}

// failHeld answers a request that did not get its approval.
func (x *exchange) failHeld(err error) {
	if refused, ok := errors.AsType[broker.RefusedError](err); ok {
		x.deny(x.call.Needs, refused.Reason)

		return
	}

	x.fail(err)
}

// fail answers an error. What went wrong inside goes to the daemon's log.
func (x *exchange) fail(err error) {
	if refused, ok := errors.AsType[broker.RefusedError](err); ok {
		x.reject(refused.Reason)

		return
	}

	switch {
	case errors.Is(err, broker.ErrUnauthenticated):
		x.w.Header().Set("WWW-Authenticate", `Basic realm="git-broker"`)
		x.refuse(http.StatusUnauthorized, "no valid git-broker login or token")
	case errors.Is(err, broker.ErrInvalid):
		x.refuse(http.StatusBadRequest, err.Error())
	default:
		x.log.ErrorContext(x.r.Context(), "request failed", "error", err)
		x.reject("git-broker had a problem, so nothing was passed on")
	}
}

func (x *exchange) finish(t broker.Ticket, status int, why string) {
	if err := x.Broker.Finish(x.r.Context(), t, status, why); err != nil {
		x.log.ErrorContext(x.r.Context(), "could not log how a request ended", "error", err)
	}
}

// refusal is GitHub's shape for an error, for REST and GraphQL alike.
type refusal struct {
	Message string        `json:"message"`
	Errors  []errorDetail `json:"errors"`
}

type errorDetail struct {
	Message string `json:"message"`
}

// refuse sends a reason. Git prints plain text, and gh reads JSON.
func (x *exchange) refuse(status int, why string) {
	why = strings.TrimSpace(message(why))

	if x.git {
		x.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		x.w.WriteHeader(status)
		_, _ = io.WriteString(x.w, why+"\n") //nolint:gosec // sent as plain text

		return
	}

	// gh prints a GraphQL error cleanly only with a 200.
	if x.r.URL.Path == "/graphql" && status == http.StatusForbidden {
		status = http.StatusOK
	}

	x.w.Header().Set("Content-Type", "application/json")
	x.w.WriteHeader(status)
	_ = json.NewEncoder(x.w).Encode(refusal{Message: why, Errors: []errorDetail{{why}}}) //nolint:errchkjson // a client that left cannot be told
}

func (x *exchange) answer(v any) {
	x.w.Header().Set("Content-Type", "application/json")
	x.w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(x.w).Encode(v) //nolint:errchkjson // this package's own plain types
}

// decode reads a small JSON body. An empty one leaves into as it is.
func (x *exchange) decode(into any) bool {
	if err := strictJSON(http.MaxBytesReader(x.w, x.r.Body, 64<<10), into); err != nil && !errors.Is(err, io.EOF) {
		x.refuse(http.StatusBadRequest, "the request is not valid JSON, or has a field that is not known")

		return false
	}

	return true
}

// strictJSON reads one value and nothing else. A misspelt limit would be no
// limit.
func strictJSON(r io.Reader, into any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()

	if err := dec.Decode(into); err != nil {
		return err
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("more than one value")
	}

	return nil
}
