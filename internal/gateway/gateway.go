// Package gateway serves git, gh and commit signing to service accounts. It
// reads what each request would do, has internal/broker decide, and only then
// adds the real token and passes it on.
//
// It never serves the management API, which has an address of its own.
package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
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
	// readDetails bounds working out what a request changes.
	readDetails = time.Minute
)

// Config is what the gateway needs.
type Config struct {
	Broker  *broker.Broker
	GitHub  *github.Client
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
	log    *slog.Logger
	public publicRepos
}

// New returns the gateway's handler.
func New(log *slog.Logger, cfg Config) *Gateway {
	return &Gateway{Config: cfg, log: log, public: publicRepos{seen: map[string]visibility{}}}
}

// ServeHTTP answers one request.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	x := &exchange{Gateway: g, w: w, r: r, git: r.URL.Host != ""}

	// Git reaches GitHub through this as an HTTP proxy. No other host is
	// served, and neither are tunnels.
	if r.Method == http.MethodConnect || x.git && (r.URL.Scheme != "http" || !strings.EqualFold(r.URL.Host, g.GitHub.Server)) {
		x.refuse(http.StatusForbidden, "only "+g.GitHub.Server+" is served here")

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

	switch {
	case x.git || !strings.HasPrefix(r.URL.Path, "/broker/"):
		x.github()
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
	w      http.ResponseWriter
	r      *http.Request
	git    bool
	client broker.Client
	call   *github.Call
	// telling is set once messages have been sent to a waiting push.
	telling bool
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
		x.fail(err)

		return
	}

	x.answer(map[string]any{
		"account": x.client.Account, "id": x.client.Token, "expiresAt": until,
		"signingKey": key, "signingEmail": x.Signer.Email,
	})
}

func (x *exchange) issueToken(login, name string) {
	var in struct {
		Only policy.Scope `json:"only"`
		For  string       `json:"for"`
	}
	if !x.decode(&in) {
		return
	}

	life, err := time.ParseDuration(in.For)
	if in.For != "" && (err != nil || life <= 0) {
		x.refuse(http.StatusBadRequest, "for is a duration such as 30m")

		return
	}

	secret, token, err := x.Broker.IssueToken(x.r.Context(), login, name, in.Only, life)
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
		if !slices.Contains(policy.Actions, n.Action) || n.Action != policy.Sign && !policy.ValidRepo(n.Repo) ||
			(n.Action == policy.Push) != (n.Ref == policy.AnyBranch || policy.ValidBranch(n.Ref)) {
			x.refuse(http.StatusBadRequest, "ask for an action on a repo, with a branch for push, such as push:main")

			return
		}

		in.Needs[i] = n
	}

	if err := x.markPublic(in.Needs); err != nil {
		x.fail(err)

		return
	}

	x.call = &github.Call{Needs: in.Needs}

	for waited := false; ; {
		d, err := x.Broker.AskAhead(x.r.Context(), x.client, in.Needs)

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

func (x *exchange) sign() {
	payload, err := io.ReadAll(http.MaxBytesReader(x.w, x.r.Body, 1<<20))
	if err != nil {
		x.refuse(http.StatusRequestEntityTooLarge, "too large to sign")

		return
	}

	x.call = &github.Call{Needs: []policy.Need{{Action: policy.Sign}}}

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

// github reads, decides and passes on a request for GitHub.
func (x *exchange) github() {
	var again func() (*github.Call, error)

	read := func() (*github.Call, error) { return x.GitHub.ReadREST(x.r) }

	switch {
	case x.git:
		read = func() (*github.Call, error) { return x.GitHub.ReadGit(x.r) }
	case x.r.URL.Path == "/graphql" && x.r.Method == http.MethodPost:
		body, err := io.ReadAll(http.MaxBytesReader(x.w, x.r.Body, 1<<20))
		if err != nil {
			x.refuse(http.StatusRequestEntityTooLarge, "the request is too large")

			return
		}

		x.r.URL.RawQuery = ""
		read = func() (*github.Call, error) { return x.GitHub.ReadGraphQL(x.r.Context(), body) }
		// While it waits, a pull request can move. A push and a REST merge
		// name their commits themselves.
		again = read
	}

	var err error
	if x.call, err = read(); err != nil {
		x.log.DebugContext(x.r.Context(), "refused", "error", err)
		x.deny(nil, reason(err))

		return
	}

	ticket, ok := x.admit(again)

	if kept, isKept := x.r.Body.(*keptPush); isKept {
		defer func() { _ = kept.Close() }()
	}

	if !ok {
		return
	}

	x.forward(ticket)
}

// reason is the text of a refusal, or a plain one for a failure, whose own
// text goes to the daemon's log.
func reason(err error) string {
	if refused, ok := errors.AsType[github.RefusedError](err); ok {
		return refused.Reason
	}

	return "git-broker could not check this with GitHub, so it was not passed on"
}

// admit decides on x.call, waiting for an approval if it needs one. It has
// answered the client when it returns false.
func (x *exchange) admit(again func() (*github.Call, error)) (broker.Ticket, bool) {
	for waited := false; ; {
		if err := x.markPublic(x.call.Needs); err != nil {
			x.log.WarnContext(x.r.Context(), "could not check a repo's visibility", "error", err)
			x.deny(x.call.Needs, reason(err))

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
			x.reject(x.shown(d))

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
			if x.call, err = again(); err != nil {
				x.deny(nil, reason(err))

				return ticket, false
			}
		}

		// Extending a session can lead to a second question, for the request.
		waited = d.Ask[0].Action != policy.Extend
	}
}

// shown is a refusal in words for the client. The log has the full one: a
// client that sent an ID does not learn which repo it belongs to.
func (x *exchange) shown(d policy.Decision) string {
	if d.Refused.Action == policy.Read && slices.Contains(x.call.Found, d.Refused.Repo) {
		return "blocked by account " + x.client.Account + ": an ID belongs to a repo it may not read, and may not ask to"
	}

	return d.Reason
}

// markPublic notes which repos anyone can read, if the account has a grant
// that depends on it.
func (x *exchange) markPublic(needs []policy.Need) error {
	account, err := x.Broker.Account(x.r.Context(), x.client.Account)
	if err != nil {
		return err
	}

	if !slices.ContainsFunc(account.Grants, func(g policy.Grant) bool { return g.PublicOnly }) {
		return nil
	}

	for i, n := range needs {
		if n.Repo == "" {
			continue
		}

		if needs[i].Public, err = x.public.check(x.r.Context(), x.GitHub, n); err != nil {
			return err
		}
	}

	return nil
}

// publicRepos remembers for a minute which repos are public.
type publicRepos struct {
	mu   sync.Mutex
	seen map[string]visibility
}

type visibility struct {
	public bool
	at     time.Time
}

func (p *publicRepos) check(ctx context.Context, gh *github.Client, n policy.Need) (bool, error) {
	p.mu.Lock()
	v, ok := p.seen[n.Repo]
	p.mu.Unlock()

	if ok && time.Since(v.at) < time.Minute {
		return v.public, nil
	}

	token, err := gh.Token([]policy.Need{n})
	if err != nil {
		return false, err
	}

	public, err := gh.Public(ctx, n.Repo, token)
	if err != nil {
		return false, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.seen[n.Repo] = visibility{public, time.Now()}

	return public, nil
}

// passed are the request headers GitHub sees. The rest stay here, above all
// the client's own credentials and anything that changes the method.
var passed = []string{
	"Accept", "Content-Encoding", "Content-Type", "Git-Protocol", "Graphql-Features", "If-Modified-Since",
	"If-None-Match", "Range", "User-Agent", "X-Github-Api-Version",
}

// forward passes an admitted request on, and cuts it off if its access ends
// for any reason but time.
func (x *exchange) forward(ticket broker.Ticket) {
	token, err := x.GitHub.Token(x.call.Needs)
	if err != nil {
		x.finish(ticket, http.StatusBadGateway, "no token for this repo")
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

	sw := &statusWriter{ResponseWriter: x.w, telling: x.telling}
	problem := ""

	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(x.log.Handler(), slog.LevelDebug),
		Rewrite:       func(p *httputil.ProxyRequest) { x.rewrite(p, token) },
		ModifyResponse: func(res *http.Response) error {
			return x.returned(res)
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, proxyErr error) {
			problem = "GitHub could not be reached"
			if errors.Is(proxyErr, errBadToken) {
				problem = errBadToken.Error()
			}

			x.log.WarnContext(ctx, "forwarding failed", "error", proxyErr)
		},
	}

	func() {
		// The proxy panics to drop the connection when an answer breaks off,
		// which has to be logged first.
		defer func() {
			broken := recover()

			cancel()

			if why := <-cut; why != "" {
				problem = "cut off: " + why
			} else if broken != nil {
				problem = "the connection broke off"
			}

			x.finish(ticket, sw.status, problem)

			if broken != nil {
				panic(broken)
			}
		}()

		proxy.ServeHTTP(sw, x.r.WithContext(ctx))
	}()

	switch {
	case sw.status != 0 || problem == "":
	case x.telling: // git reads a report now, not a status
		x.reject(problem)
	default:
		x.refuse(http.StatusBadGateway, problem)
	}
}

func (x *exchange) rewrite(p *httputil.ProxyRequest, token string) {
	up := x.GitHub.API
	if x.git {
		up = x.GitHub.Web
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

	if x.call.Body != nil {
		p.Out.Body, p.Out.ContentLength = io.NopCloser(bytes.NewReader(x.call.Body)), int64(len(x.call.Body))
	}
}

var errBadToken = errors.New("GitHub did not accept git-broker's own token")

func (x *exchange) returned(res *http.Response) error {
	// Passed on, this would make git throw its own login away.
	if res.StatusCode == http.StatusUnauthorized {
		return errBadToken
	}

	if x.telling && res.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub answered a push with %s", res.Status)
	}

	res.Header.Del("Set-Cookie")

	for _, name := range []string{"Link", "Location"} {
		if v := res.Header.Get(name); v != "" {
			repo := strings.TrimPrefix(x.call.Needs[0].Repo, x.GitHub.Server)
			res.Header.Set(name, byNumber.ReplaceAllString(x.pointBack(v), "/repos"+repo+"$1"))
		}
	}

	if x.git || x.r.URL.Path == "/graphql" || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		return nil
	}

	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}

	_ = res.Body.Close()

	clean, err := x.cleanJSON(raw)
	if err != nil {
		return err
	}

	res.Body, res.ContentLength = io.NopCloser(bytes.NewReader(clean)), int64(len(clean))
	res.Header.Del("Content-Length")

	return nil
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

	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
