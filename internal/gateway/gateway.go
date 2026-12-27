// Package gateway serves git, gh and commit signing to service accounts. It
// reads what each request would do, has internal/broker decide, and only then
// adds the real token and passes it on.
//
// It never serves the management API, which has an address of its own.
package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/internal/changes"
	"github.com/savid/git-broker/internal/github"
	"github.com/savid/git-broker/internal/machine"
	"github.com/savid/git-broker/internal/signing"
	"github.com/savid/git-broker/pkg/policy"
)

const (
	// maxUpload is the largest push that is kept while it waits.
	maxUpload = 200 << 20
	// readDetails bounds working out what a request changes. With the usual
	// Hold it stays under two minutes, when Claude Code gives up on a command.
	readDetails = 25 * time.Second
	// maxRequests is how many requests one account can have running, and
	// maxKept how many of its pushes can wait, each in a file.
	maxRequests = 32
	maxKept     = 3
)

// Config is what the gateway needs.
type Config struct {
	Broker *broker.Broker
	// GitHub is served with its API, at the gateway's own address.
	GitHub *github.Client
	// Others are served for git only, each under its own name.
	Others  []Server
	Signer  signing.Signer
	Machine machine.Namer
	Changes *changes.Reader
	// URL is where clients reach the gateway, such as
	// https://git-broker.example.ts.net.
	URL string
	// Hold is how long a request waits for an approval.
	Hold time.Duration
	// Temp is where a push is kept while it waits.
	Temp string
}

// Gateway is the handler for service accounts.
type Gateway struct {
	Config
	log     *slog.Logger
	running slots
	kept    slots
}

// New returns the gateway's handler.
func New(log *slog.Logger, cfg Config) *Gateway {
	return &Gateway{
		Config: cfg, log: log,
		running: slots{max: maxRequests, taken: map[string]int{}}, kept: slots{max: maxKept, taken: map[string]int{}},
	}
}

// ServeHTTP answers one request.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	x := &exchange{Gateway: g, w: w, r: r, git: r.URL.Host != "", server: g.GitHub, call: &github.Call{}}
	x.limitBody()

	if x.git {
		x.server = g.server(r.URL.Host)
	}

	// Git reaches a server through this as an HTTP proxy. No other host is
	// served, and neither are tunnels.
	if r.Method == http.MethodConnect || x.git && (r.URL.Scheme != "http" || x.server == nil) {
		x.refuse(http.StatusForbidden, "that host is not served here")

		return
	}

	name, err := g.Machine.Name(r.Context(), r.RemoteAddr)
	if err != nil {
		g.log.WarnContext(r.Context(), "unknown machine", "error", err)
		x.refuse(http.StatusForbidden, "this machine is not known")

		return
	}

	secret := credential(r)

	if !x.git && r.URL.Path == "/broker/v1/token" && r.Method == http.MethodPost {
		x.issueToken(secret, name)

		return
	}

	var until time.Time
	if secret != "" {
		x.client, until, err = g.Broker.Authenticate(r.Context(), secret, name)
	}

	if secret == "" || errors.Is(err, broker.ErrUnauthenticated) {
		w.Header().Set("WWW-Authenticate", `Basic realm="git-broker"`)
		x.refuse(http.StatusUnauthorized, "no valid git-broker token for this machine")

		return
	}

	if err != nil {
		x.fail(err)

		return
	}

	if !g.running.take(x.client.Account) {
		x.refuse(http.StatusTooManyRequests, "this account has too many requests running")

		return
	}
	defer g.running.free(x.client.Account)

	switch {
	case x.git || !strings.HasPrefix(r.URL.Path, "/broker/"):
		x.relay()
	case r.URL.Path == "/broker/v1/token" && r.Method == http.MethodGet:
		x.describe(until)
	case r.URL.Path == "/broker/v1/ask" && r.Method == http.MethodPost:
		x.askAhead()
	case r.URL.Path == "/broker/v1/sign" && r.Method == http.MethodPost:
		x.sign()
	default:
		x.refuse(http.StatusNotFound, "no such address")
	}
}

// credential returns the token or login a client sent: git sends it as a
// password, gh as "token", signing as "Bearer".
func credential(r *http.Request) string {
	kind, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")

	switch strings.ToLower(kind) {
	case "basic":
		b, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return ""
		}

		_, password, _ := strings.Cut(string(b), ":")

		return password
	case "bearer", "token":
		return strings.TrimSpace(value)
	}

	return ""
}

// exchange is one request and its answer.
type exchange struct {
	*Gateway
	w   http.ResponseWriter
	r   *http.Request
	git bool
	// server is where the request goes. For an API call it is GitHub.
	server Server
	client broker.Client
	call   *github.Call
	// telling is set once messages have been sent to a waiting push.
	telling bool
	// errors is set when GitHub's answer to a mutation holds errors.
	errors bool
}

type tokenReply struct {
	Token     string    `json:"token"`
	ID        string    `json:"id"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// describe tells a client about its own token and how its commits are signed.
func (x *exchange) describe(until time.Time) {
	key, err := x.Signer.Public(x.client.Account)
	if err != nil {
		x.log.ErrorContext(x.r.Context(), "account has no signing key", "account", x.client.Account, "error", err)
	}

	x.answer(map[string]any{
		"account": x.client.Account, "id": x.client.Token, "expiresAt": until,
		"signingKey": key, "signingEmail": x.Signer.Emails[x.GitHub.Name()],
		"servers": x.served(),
	})
}

func (x *exchange) issueToken(login, name string) {
	var in struct {
		Only json.RawMessage `json:"only"`
		For  string          `json:"for"`
	}
	if !x.decode(&in) {
		return
	}

	var only policy.Scope

	// Whoever sends it wants less than everything.
	if in.Only != nil {
		if err := strictJSON(bytes.NewReader(in.Only), &only); err != nil || len(only.Repos)+len(only.Can)+len(only.Branches) == 0 {
			x.refuse(http.StatusBadRequest, "only has to name repos, can or branches, and holds no other field")

			return
		}
	}

	life, err := time.ParseDuration(in.For)
	if in.For != "" && (err != nil || life < time.Minute) { // shorter ones would hardly count towards how many it can have
		x.refuse(http.StatusBadRequest, "for is a duration such as 30m, and at least 1m")

		return
	}

	secret, token, err := x.Broker.IssueToken(x.r.Context(), login, name, only, life)
	if err != nil {
		x.fail(err)

		return
	}

	x.answer(tokenReply{Token: secret, ID: token.ID, ExpiresAt: token.Until})
}

// askAhead asks once for a whole task before it starts.
func (x *exchange) askAhead() {
	var in struct {
		Needs []policy.Need `json:"needs"`
	}
	if !x.decode(&in) {
		return
	}

	if len(in.Needs) == 0 || len(in.Needs) > 10 {
		x.refuse(http.StatusBadRequest, "ask for 1 to 10 things")

		return
	}

	for i, n := range in.Needs {
		n = policy.Need{Action: n.Action, Repo: strings.ToLower(n.Repo), Ref: n.Ref}
		onBranch := n.Action == policy.Push || n.Action == policy.Merge

		if n.Action == policy.Sign {
			n.Repo = "" // a signature belongs to none
		}

		on := x.serverOf(n.Repo)

		// Merging to any branch stands for commanding a bot, which has to be
		// seen before it is allowed.
		if !slices.Contains(policy.Actions, n.Action) || n.Action != policy.Sign && (on == nil || on.CheckRepo(n.Repo) != nil) ||
			onBranch != (n.Action == policy.Push && n.Ref == policy.AnyBranch || policy.ValidBranch(n.Ref)) {
			x.refuse(http.StatusBadRequest, "ask for an action on a repo, with a branch for push and merge, such as merge:main")

			return
		}

		in.Needs[i] = n
	}

	if err := x.markPublic(x.r.Context(), in.Needs); err != nil {
		x.fail(err)

		return
	}

	x.call.Needs = in.Needs

	for waited := false; ; {
		d, err := x.Broker.Preview(x.r.Context(), x.client, in.Needs)

		switch {
		case err != nil:
			x.fail(err)

			return
		case d.Verdict == policy.Allow:
			x.answer(map[string]string{"message": "allowed"})

			return
		case d.Verdict == policy.Refuse:
			x.deny(in.Needs, d.Reason)

			return
		case waited:
			x.deny(in.Needs, "that approval did not cover all of it")

			return
		}

		if err = x.hold(d.Ask, func() broker.Details { return broker.Details{} }); err != nil {
			x.failHeld(err)

			return
		}

		waited = d.Ask[0].Action != policy.Extend
	}
}

var (
	// signedObject is how a commit or a tag starts.
	signedObject = regexp.MustCompile(`^(tree|object) [0-9a-f]{40,64}`)
	// signedAt is when it was made.
	signedAt = regexp.MustCompile(`(?m)^((?:author|committer|tagger) .*>) \d+ [+-]\d{4}$`)
)

func (x *exchange) sign() {
	payload, err := io.ReadAll(http.MaxBytesReader(x.w, x.r.Body, 1<<20))
	if err != nil {
		x.refuse(http.StatusRequestEntityTooLarge, "too large to sign")

		return
	}

	// Without the times: a commit that is made again after a yes has new ones.
	head, text, _ := bytes.Cut(payload, []byte("\n\n"))
	id := sha256.New()
	id.Write(signedAt.ReplaceAll(head, []byte("$1")))
	id.Write([]byte("\n\n"))
	id.Write(text)

	n := policy.Need{Action: policy.Sign, Digest: hex.EncodeToString(id.Sum(nil))}
	if m := signedObject.FindSubmatch(payload); m != nil {
		n.Detail = string(m[0]) // the log says which commit
	}

	x.call.Needs = []policy.Need{n}
	x.call.Write = &github.Write{Method: "sign", Path: "commit or tag", Body: string(payload)}

	ticket, ok := x.admit(nil)
	if !ok {
		return
	}

	signature, err := x.Signer.Sign(x.client.Account, payload)
	if err != nil {
		x.finish(ticket, http.StatusForbidden, err.Error())

		if !errors.Is(err, signing.ErrNotSigned) {
			x.fail(err)

			return
		}

		x.refuse(http.StatusForbidden, err.Error())

		return
	}

	x.finish(ticket, http.StatusOK, "")
	x.w.Header().Set("Content-Type", "text/plain")
	_, _ = x.w.Write(signature)
}

// relay reads, decides and passes on a request for a server.
func (x *exchange) relay() {
	// First, so that a client that is stopped costs no calls to GitHub, and
	// so that asking to extend a session says nothing about the request.
	if !x.standing() {
		return
	}

	// While it waits, a pull request or a branch can move, so an API call is
	// read again. A push names its commits itself, and cannot be read twice.
	read := func() (*github.Call, error) { return x.GitHub.ReadREST(x.r, x.mayRead) }
	again := read

	switch {
	case x.git:
		read, again = func() (*github.Call, error) { return x.server.ReadGit(x.r) }, nil
	case strings.HasPrefix(x.r.URL.Path, github.UploadsPrefix+"/"):
		again = nil
	case x.r.URL.Path == "/graphql" && x.r.Method == http.MethodPost:
		if err := github.PlainJSON(x.r); err != nil {
			x.denyRead(err)

			return
		}

		body, err := io.ReadAll(http.MaxBytesReader(x.w, x.r.Body, 1<<20))
		if err != nil {
			x.refuse(http.StatusRequestEntityTooLarge, "the request broke off, or is too large")

			return
		}

		x.r.URL.RawQuery = ""
		read = func() (*github.Call, error) { return x.GitHub.ReadGraphQL(x.r.Context(), body, x.mayRead) }
		again = read
	}

	call, err := read()
	if call != nil {
		x.call = call // a refused push is answered for each of its branches
	}

	if err != nil {
		x.denyRead(err)

		return
	}

	ticket, ok := x.admit(again)

	if kept, isKept := x.r.Body.(*keptPush); isKept {
		defer func() {
			_ = kept.Close()

			x.kept.free(x.client.Account)
		}()
	}

	if !ok {
		return
	}

	x.forward(ticket)
}

// standing waits until the session can do anything at all. It has answered the
// client when it returns false.
func (x *exchange) standing() bool {
	for {
		d, err := x.Broker.Standing(x.r.Context(), x.client)

		switch {
		case err != nil:
			x.fail(err)

			return false
		case d.Verdict == policy.Allow:
			return true
		case d.Verdict == policy.Refuse:
			x.deny(nil, d.Reason)

			return false
		}

		if err = x.hold(d.Ask, func() broker.Details { return broker.Details{} }); err != nil {
			x.failHeld(err)

			return false
		}
	}
}

// mayRead reports whether the client can read a repo now, without asking.
func (x *exchange) mayRead(ctx context.Context, repo string) (bool, error) {
	needs := []policy.Need{{Action: policy.Read, Repo: repo}}
	if err := x.markPublic(ctx, needs); err != nil {
		return false, err
	}

	d, err := x.Broker.Preview(ctx, x.client, needs)

	return d.Verdict == policy.Allow, err
}

// denyRead answers a request that could not be read. The log can hold more
// than the client is told. The text of a failure goes to the daemon's log.
func (x *exchange) denyRead(err error) {
	if errors.Is(err, broker.ErrUnauthenticated) { // its token has just ended
		x.fail(err)

		return
	}

	refused, ok := errors.AsType[github.RefusedError](err)
	if !ok {
		x.log.WarnContext(x.r.Context(), "could not check a request with GitHub", "error", err)

		refused.Reason = "git-broker could not check this with GitHub, so it was not passed on"
	}

	x.note(x.call.Needs, cmp.Or(refused.Log, refused.Reason))
	x.reject(refused.Reason)
}

// admit decides on x.call, waiting for an approval if it needs one. It has
// answered the client when it returns false.
func (x *exchange) admit(again func() (*github.Call, error)) (broker.Ticket, bool) {
	for waited := false; ; {
		if err := x.markPublic(x.r.Context(), x.call.Needs); err != nil {
			x.fail(err)

			return broker.Ticket{}, false
		}

		ticket, d, err := x.Broker.Check(x.r.Context(), x.client, x.call.Needs)

		switch {
		case err != nil:
			x.fail(err)

			return ticket, false
		case d.Verdict == policy.Allow:
			return ticket, true
		case d.Verdict == policy.Refuse:
			x.reject(d.Reason)

			return ticket, false
		case waited:
			x.deny(x.call.Needs, "it changed while it waited, or the approval did not cover it: "+d.Ask[0].String()+". Run the same command again to ask for it")

			return ticket, false
		}

		if x.call.Push != nil {
			if err = x.keepPush(); err != nil {
				x.failHeld(err)

				return ticket, false
			}
		}

		if err = x.hold(d.Ask, x.details); err != nil {
			x.failHeld(err)

			return ticket, false
		}

		if again != nil {
			call, readErr := again()
			if readErr != nil {
				x.denyRead(readErr)

				return ticket, false
			}

			x.call = call
		}

		// Extending a session can lead to a second question, for the request.
		waited = d.Ask[0].Action != policy.Extend
	}
}

// markPublic notes which repos anyone can read, where a grant depends on it. A
// repo that GitHub cannot be asked about counts as private.
func (x *exchange) markPublic(ctx context.Context, needs []policy.Need) error {
	account, err := x.Broker.Account(ctx, x.client.Account)
	if err != nil {
		return err
	}

	// Asked anew for each request, or a repo that was made private would stay
	// open for a while.
	seen := map[string]bool{}

	for i, n := range needs {
		if !policy.NeedsPublic(account.Grants, n) {
			continue
		}

		public, asked := seen[n.Repo]
		if !asked {
			if public, err = x.isPublic(ctx, n); err != nil {
				x.log.WarnContext(ctx, "could not check a repo's visibility", "repo", n.Repo, "error", err)
			}

			seen[n.Repo] = public
		}

		needs[i].Public = public
	}

	return nil
}

func (x *exchange) isPublic(ctx context.Context, n policy.Need) (bool, error) {
	on := x.serverOf(n.Repo)
	if on == nil {
		return false, errors.New("its server is not served")
	}

	token, err := on.Token([]policy.Need{n})
	if err != nil {
		return false, err
	}

	return on.Public(ctx, n.Repo, token)
}

// passed are the request headers GitHub sees. The rest stay here, above all
// the client's own credentials and anything that changes the method.
var passed = []string{
	"Accept", "Content-Encoding", "Content-Type", "Git-Protocol", "Graphql-Features", "If-Modified-Since",
	"If-None-Match", "User-Agent", "X-Github-Api-Version",
}

// forward passes an admitted request on, and cuts it off if its access ends
// for any reason but time.
func (x *exchange) forward(ticket broker.Ticket) {
	if !ticket.Admitted() {
		x.fail(errors.New("a request was about to be passed on without a decision"))

		return
	}

	token, err := x.server.Token(x.call.Needs)
	if err != nil {
		x.finish(ticket, http.StatusForbidden, "no token for this repo")
		x.fail(err)

		return
	}

	ctx, cancel := context.WithCancel(x.r.Context())
	defer cancel()

	cut := make(chan string, 1)

	go func() {
		why := x.Broker.Watch(ctx, ticket)
		cut <- why

		if why != "" {
			cancel()
		}
	}()

	sw := &statusWriter{ResponseWriter: x.w, telling: x.telling, push: x.call.Push != nil}
	problem, unanswered, unsure := "", false, false

	proxy := &httputil.ReverseProxy{
		Transport:     x.server,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(x.log.Handler(), slog.LevelDebug),
		Rewrite:       func(p *httputil.ProxyRequest) { x.rewrite(p, token) },
		ModifyResponse: func(res *http.Response) error {
			return x.returned(res)
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, proxyErr error) {
			problem, unsure = x.explain(proxyErr)
			x.log.WarnContext(ctx, "forwarding failed", "error", proxyErr)
		},
	}

	func() {
		// The proxy panics to drop the connection when an answer breaks off,
		// which has to be logged first.
		defer func() {
			broken := recover()

			cancel()

			switch why := <-cut; {
			case why != "":
				problem, unsure = "cut off: "+why, x.writes()
			case broken != nil:
				problem = "the connection broke off"
			case sw.refused:
				problem = "GitHub refused the push"
			case x.errors:
				problem = "GitHub answered with errors"
			}

			if sw.status == 0 && problem != "" {
				sw.status, unanswered = http.StatusBadGateway, true
			}

			x.finish(ticket, sw.status, problem)

			if broken != nil {
				panic(broken)
			}
		}()

		proxy.ServeHTTP(sw, x.r.WithContext(ctx))
	}()

	switch {
	case !unanswered:
	case x.telling && unsure:
		x.tell(problem)
		// git waits for a report for good, unless the connection breaks.
		panic(http.ErrAbortHandler)
	case x.telling: // git reads a report now, not a status
		x.reject(problem)
	default:
		x.refuse(http.StatusBadGateway, problem)
	}
}

// writes reports whether the request can change something at GitHub.
func (x *exchange) writes() bool {
	return x.r.Method != http.MethodGet && slices.ContainsFunc(x.call.Needs, func(n policy.Need) bool { return n.Action != policy.Read })
}

// explain says what a client is told about a request that got no answer, and
// whether GitHub may have carried it out all the same.
func (x *exchange) explain(err error) (why string, unsure bool) {
	if known, ok := errors.AsType[answerError](err); ok {
		return known.Error(), false
	}

	dial, ok := errors.AsType[*net.OpError](err)
	if ok && dial.Op == "dial" || !x.writes() {
		return "GitHub could not be reached", false
	}

	return "the connection to GitHub broke off, so this may or may not have happened. Check before you try again", true
}

func (x *exchange) rewrite(p *httputil.ProxyRequest, token string) {
	up := x.GitHub.API
	if x.git {
		up = x.server.GitAddress()
	} else if rest, ok := strings.CutPrefix(p.Out.URL.Path, github.UploadsPrefix+"/"); ok {
		up = x.GitHub.Uploads
		p.Out.URL.Path, p.Out.URL.RawPath = "/"+rest, ""
	}

	p.SetURL(up)
	p.Out.Host = up.Host

	sent := p.Out.Header
	p.Out.Header = http.Header{}

	for _, name := range passed {
		if v := sent.Values(name); len(v) > 0 {
			p.Out.Header[name] = v
		}
	}

	if x.git {
		p.Out.SetBasicAuth("x-access-token", token)
	} else {
		p.Out.Header.Set("Authorization", "Bearer "+token)
		// Answers are read to point their addresses back here.
		p.Out.Header.Set("Accept-Encoding", "identity")
	}

	// What was written here is sent as what it is, or GitHub could read a form
	// in it that nobody has checked.
	if x.call.Body != nil {
		p.Out.Header.Del("Content-Encoding")
		p.Out.Header.Del("Content-Type")

		if len(x.call.Body) > 0 {
			p.Out.Header.Set("Content-Type", "application/json; charset=utf-8")
		}

		p.Out.Body, p.Out.ContentLength = io.NopCloser(bytes.NewReader(x.call.Body)), int64(len(x.call.Body))
	}
}

// answerError is an answer from GitHub that is not passed on.
type answerError string

func (e answerError) Error() string { return string(e) }

const (
	errNotAccepted answerError = "GitHub did not accept git-broker's own token"
	errMoved       answerError = "GitHub says that this has moved to another repo or name. Use the new name, which has to be granted too"
	errScript      answerError = "GitHub answered with a script"
)

// rawFile matches what GitHub serves as it is, if asked to. A file can be JSON
// itself, or say so and not be.
var rawFile = regexp.MustCompile(`^/repos/[^/]+/[^/]+/(contents/|readme|git/blobs/)`)

func (x *exchange) returned(res *http.Response) error {
	// Passed on, this would make git throw its own login away.
	if res.StatusCode == http.StatusUnauthorized {
		return errNotAccepted
	}

	if x.telling && res.StatusCode != http.StatusOK {
		if res.StatusCode < http.StatusInternalServerError {
			return answerError("GitHub refused the push: " + res.Status)
		}

		return fmt.Errorf("GitHub answered a push with %s", res.Status)
	}

	res.Header.Del("Set-Cookie")

	if to := res.Header.Get("Location"); to != "" {
		// A renamed or transferred repo, or a transferred issue: the grants
		// are for the old name.
		if x.git || byNumber.MatchString(to) {
			return errMoved
		}

		res.Header.Set("Location", x.pointBack(to))
	}

	if v := res.Header.Get("Link"); v != "" {
		repo := strings.TrimPrefix(x.call.Needs[0].Repo, x.GitHub.Name())
		res.Header.Set("Link", byNumber.ReplaceAllString(x.pointBack(v), "/repos"+repo+"$1"))
	}

	kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))

	switch {
	case x.git, x.r.URL.Path == "/graphql" && !x.writes(), strings.Contains(kind, ".raw") && rawFile.MatchString(x.r.URL.Path):
		return nil
	case strings.Contains(kind, "script"): // it can hold what cleanJSON takes out
		return errScript
	case !strings.HasSuffix(kind, "json"):
		return nil
	}

	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}

	_ = res.Body.Close()

	clean := raw

	if x.r.URL.Path == "/graphql" {
		x.errors = hasErrors(raw)
	} else if clean, err = x.cleanJSON(raw); err != nil {
		return err
	}

	res.Body, res.ContentLength = io.NopCloser(bytes.NewReader(clean)), int64(len(clean))
	res.Header.Del("Content-Length")

	return nil
}

// hasErrors reports whether a GraphQL answer says that something went wrong.
// Its status is 200 all the same.
func hasErrors(raw []byte) bool {
	var answer struct {
		Errors []json.RawMessage `json:"errors"`
	}

	return json.Unmarshal(raw, &answer) != nil || len(answer.Errors) > 0
}

// cleanJSON takes credentials out of an API answer and points GitHub's API
// addresses back here, or gh would follow them straight to GitHub.
func (x *exchange) cleanJSON(raw []byte) ([]byte, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw, nil
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}

	var walk func(any)

	walk = func(v any) {
		switch t := v.(type) {
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			// GitHub adds this to a repo: it can clone it without git-broker.
			delete(t, "temp_clone_token")

			for key, e := range t {
				if s, ok := e.(string); ok && strings.HasSuffix(key, "url") {
					// The address of a private file carries a token for it.
					s, _, _ = strings.Cut(s, "?token=")
					t[key] = x.pointBack(s)
				} else {
					walk(e)
				}
			}
		}
	}
	walk(v)

	var out bytes.Buffer

	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)

	err := enc.Encode(v)

	// gh joins the pages of a list by their last byte, so no newline follows.
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), err
}

// byNumber is how GitHub names a repo in the addresses of further pages.
var byNumber = regexp.MustCompile(`/repositories/\d+([/?>]|$)`)

func (x *exchange) pointBack(s string) string {
	base := func(u *url.URL) string { return strings.TrimSuffix(u.String(), "/") + "/" }
	here := strings.TrimSuffix(x.URL, "/")
	s = strings.ReplaceAll(s, base(x.GitHub.Uploads), here+github.UploadsPrefix+"/")

	return strings.ReplaceAll(s, base(x.GitHub.API), here+"/")
}

// statusWriter records the status, and keeps headers back once a waiting push
// has had messages.
type statusWriter struct {
	http.ResponseWriter
	telling bool
	status  int
	// refused is set when GitHub's answer to a push refuses a branch. Its
	// status is 200 all the same.
	push, refused bool
	last          []byte // the end of what was written, for a line cut in two
}

func (w *statusWriter) WriteHeader(code int) {
	if code >= http.StatusOK && w.status == 0 {
		w.status = code
	}

	if !w.telling {
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}

	if no := "ng refs/"; w.push {
		seen := slices.Concat(w.last, b)
		w.refused = w.refused || bytes.Contains(seen, []byte(no))
		w.last = seen[max(0, len(seen)-len(no)+1):]
	}

	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
