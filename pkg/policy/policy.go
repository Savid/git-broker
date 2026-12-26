// Package policy decides what a service account may do. It is a pure function
// of the account's grants, the limits and approvals in force, and the time.
//
// Limits only take access away and are checked first. Grants are what an
// account can do without asking. Approvals go past the grants, for one
// session, until they end.
package policy

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Action is one kind of access. Servers other than GitHub use the same list.
type Action string

// The actions a grant, a limit or an approval can name.
const (
	Read    Action = "read"
	PR      Action = "pr"      // write issues, pull requests, comments and labels
	Review  Action = "review"  // approve or reject a pull request
	Push    Action = "push"    // change a branch
	Merge   Action = "merge"   // merge a pull request
	CI      Action = "ci"      // run workflows and set statuses
	Release Action = "release" // tags and releases
	Sign    Action = "sign"    // sign commits and tags; belongs to no repo
	// Extend continues a session that ran out. It is asked for, never granted.
	Extend Action = "extend"
)

// Actions are the actions a grant or a limit may list.
var Actions = []Action{Read, PR, Review, Push, Merge, CI, Release, Sign}

// AnyBranch is the Ref of an API write that could change any branch, or of
// text that tells a bot to do something.
const AnyBranch = "*"

// Need is one thing a request would do, read from the request itself.
type Need struct {
	Action Action `json:"action"`
	// Repo starts with its server: github.com/savid/a. It is lower case.
	Repo string `json:"repo,omitempty"`
	// Ref is the branch a push changes or a merge goes into. It is AnyBranch
	// if that is not known, and empty before git has said which it will push.
	Ref string `json:"ref,omitempty"`
	// Detail tells a person what this is, such as a commit or a pull request.
	Detail string `json:"detail,omitempty"`
	// Digest identifies the exact request, so that approving one commit does
	// not approve another. It is empty when a client asks ahead.
	Digest string `json:"digest,omitempty"`
	// Public says that anyone can read Repo.
	Public bool `json:"-"`
}

func (n Need) String() string {
	verb := map[Action]string{
		PR: "write issues and pull requests", Review: "review pull requests", CI: "run workflows",
		Release: "change tags and releases", Sign: "sign commits", Extend: "extend its session",
	}[n.Action]
	if verb == "" {
		verb = string(n.Action)
	}

	switch {
	case n.Detail != "":
		verb += " (" + n.Detail + ")"
	case n.Ref == AnyBranch:
		verb += " to any branch"
	case n.Ref != "":
		verb += " to " + n.Ref
	}

	if n.Repo != "" {
		verb += " in " + n.Repo
	}

	return verb
}

// Scope is a set of repos, actions and branches.
type Scope struct {
	Repos    []string `json:"repos,omitempty"`    // github.com/savid/a, github.com/savid/*
	Can      []Action `json:"can,omitempty"`      // the actions above
	Branches []string `json:"branches,omitempty"` // main, agent/*, *, !main
}

func (s Scope) repo(name string) bool {
	return slices.ContainsFunc(s.Repos, func(pattern string) bool {
		owner, all := strings.CutSuffix(pattern, "/*")
		if !all {
			return pattern == name
		}

		rest, ok := strings.CutPrefix(name, owner+"/")

		return ok && rest != "" && !strings.Contains(rest, "/")
	})
}

// branch reports whether ref is in the scope. An exclusion always wins, and
// also rules out AnyBranch.
func (s Scope) branch(ref string) bool {
	in := false

	for _, pattern := range s.Branches {
		name, not := strings.CutPrefix(pattern, "!")
		match := matchesBranch(name, ref)

		if not && (match || ref == AnyBranch) {
			return false
		}

		in = in || match && !not
	}

	return in
}

func matchesBranch(pattern, ref string) bool {
	dir, tree := strings.CutSuffix(pattern, "/*")

	return pattern == "*" || pattern == ref || tree && strings.HasPrefix(ref, dir+"/")
}

// Grant is standing access.
type Grant struct {
	Scope
	// Ask makes the account wait for an approval each time.
	Ask bool `json:"ask,omitempty"`
	// PublicOnly leaves out private repos, so that one created later under an
	// owner pattern is not exposed.
	PublicOnly bool `json:"publicOnly,omitempty"`
}

func (g Grant) covers(n Need) bool {
	// Git asks for push access before it says what it pushes, which can be a
	// tag. The push itself is checked again, with its names.
	probe := n.Action == Push && n.Ref == ""
	if probe && slices.Contains(g.Can, Release) {
		n.Action = Release
	}

	if !slices.Contains(g.Can, n.Action) {
		return false
	}

	if n.Repo == "" { // signing, or reading facts that belong to no repo
		return true
	}

	if !g.repo(n.Repo) || g.PublicOnly && !n.Public {
		return false
	}

	return !n.Action.onBranch() || probe || g.branch(n.Ref)
}

// asksFor reports whether the account may ask for n. Telling a bot to do
// something names no branch, so any grant to merge in the repo lets it ask.
func (g Grant) asksFor(n Need) bool {
	if n.Action == Merge && n.Ref == AnyBranch {
		g.Branches = []string{"*"}
	}

	return g.covers(n)
}

// MayAsk reports whether grants still let an account ask for needs. Whether
// their repos are public was decided when it asked.
func MayAsk(grants []Grant, needs []Need) bool {
	return !slices.ContainsFunc(needs, func(n Need) bool {
		n.Public = true

		return !slices.ContainsFunc(grants, func(g Grant) bool { return g.asksFor(n) })
	})
}

// NeedsPublic reports whether it matters that n's repo is public: a grant
// would cover it only then, and none covers it anyway.
func NeedsPublic(grants []Grant, n Need) bool {
	n.Public = false
	if n.Repo == "" || slices.ContainsFunc(grants, func(g Grant) bool { return !g.Ask && g.covers(n) }) {
		return false
	}

	n.Public = true

	return slices.ContainsFunc(grants, func(g Grant) bool { return g.PublicOnly && g.asksFor(n) })
}

// onBranch reports whether an action is limited by branch.
func (a Action) onBranch() bool { return a == Push || a == Merge }

// TargetKind is what a limit applies to.
type TargetKind string

// The targets of a limit.
const (
	OnToken    TargetKind = "token"
	OnSession  TargetKind = "session"
	OnAccount  TargetKind = "account"
	OnEveryone TargetKind = "everyone"
)

// Target names what a limit applies to. ID is empty for everyone.
type Target struct {
	Kind TargetKind `json:"kind"`
	ID   string     `json:"id,omitempty"`
}

func (t Target) String() string {
	if t.Kind == OnEveryone {
		return "everyone"
	}

	return string(t.Kind) + " " + t.ID
}

// Limit takes access away. Only is what is left; an empty list in it does not
// restrict. Stop leaves nothing.
type Limit struct {
	On    Target
	Stop  bool
	Only  Scope
	By    string
	Why   string
	Until time.Time // zero: until lifted
}

func (l Limit) blocks(n Need) bool {
	return l.Stop ||
		len(l.Only.Repos) > 0 && n.Repo != "" && !l.Only.repo(n.Repo) ||
		len(l.Only.Can) > 0 && !slices.Contains(l.Only.Can, n.Action) ||
		len(l.Only.Branches) > 0 && n.Action.onBranch() && n.Ref != "" && !l.Only.branch(n.Ref)
}

func (l Limit) reason() string {
	left := "stopped"

	if !l.Stop {
		parts := slices.Concat(names(l.Only.Can), l.Only.Repos, l.Only.Branches)
		left = "only " + strings.Join(parts, ", ")
	}

	if !l.Until.IsZero() {
		left += " until " + l.Until.UTC().Format("15:04 MST")
	}

	if l.On.Kind == OnToken {
		return "blocked by this token's own limit (" + left + ")"
	}

	why := ""
	if l.Why != "" {
		why = ": " + l.Why
	}

	return fmt.Sprintf("blocked by a limit on %s, set by %s%s (%s)", l.On, l.By, why, left)
}

// Approval is access a person allowed past the grants, for one session.
type Approval struct {
	ID    string
	Needs []Need
	// Once covers the exact requests in Needs, one time. Otherwise Needs are
	// covered by action, repo and branch until the approval ends.
	Once  bool
	Until time.Time
}

func (a Approval) covers(n Need) bool {
	return slices.ContainsFunc(a.Needs, func(ok Need) bool {
		return ok.Action == n.Action && ok.Repo == n.Repo && ok.Ref == n.Ref &&
			(!a.Once || ok.Digest != "" && ok.Digest == n.Digest)
	})
}

// Verdict is the outcome of a decision.
type Verdict int

// The verdicts. The zero value refuses.
const (
	Refuse Verdict = iota
	Ask
	Allow
)

// Request is everything a decision depends on.
type Request struct {
	Now          time.Time
	Account      string
	Session      string
	Token        string
	SessionUntil time.Time
	Grants       []Grant
	Limits       []Limit
	Approvals    []Approval // this session's
	Needs        []Need
}

// Decision says whether a request may go ahead.
type Decision struct {
	Verdict Verdict
	Reason  string   // why it was refused, naming the layer that said no
	Refused Need     // the need no grant covers, if that is why
	Ask     []Need   // what a person has to approve
	Used    []string // the single-use approvals an allowed request spends
	Relied  []string // every approval an allowed request needed
}

// Decide checks a request against the limits, the grants and the approvals.
func Decide(r Request) Decision {
	if len(r.Needs) == 0 {
		return Decision{Reason: "the request asks for nothing git-broker knows"}
	}

	if reason := limited(r); reason != "" {
		return Decision{Reason: reason}
	}

	if !r.Now.Before(r.SessionUntil) {
		return Decision{Verdict: Ask, Ask: []Need{{Action: Extend}}}
	}

	d := Decision{Verdict: Allow}

	for _, n := range r.Needs {
		if slices.ContainsFunc(r.Grants, func(g Grant) bool { return !g.Ask && g.covers(n) }) {
			continue
		}

		if a, ok := r.approved(n); ok {
			d.relyOn(a)

			continue
		}

		if !slices.ContainsFunc(r.Grants, func(g Grant) bool { return g.asksFor(n) }) {
			return r.refuse(n, d.Ask)
		}

		// Nothing to approve until git names the branch.
		if n.Action != Push || n.Ref != "" {
			d.Ask = append(d.Ask, n)
		}
	}

	if len(d.Ask) > 0 {
		return Decision{Verdict: Ask, Ask: d.Ask}
	}

	return d
}

func (d *Decision) relyOn(a Approval) {
	if slices.Contains(d.Relied, a.ID) {
		return
	}

	d.Relied = append(d.Relied, a.ID)

	if a.Once {
		d.Used = append(d.Used, a.ID)
	}
}

func (r Request) approved(n Need) (Approval, bool) {
	i := slices.IndexFunc(r.Approvals, func(a Approval) bool { return r.Now.Before(a.Until) && a.covers(n) })
	if i < 0 {
		return Approval{}, false
	}

	return r.Approvals[i], true
}

func (r Request) refuse(n Need, ask []Need) Decision {
	// The detail can hold a pull request's title. Leave it out while reading
	// the repo is itself in question.
	if slices.ContainsFunc(ask, func(a Need) bool { return a.Action == Read && a.Repo == n.Repo }) {
		n.Detail = ""
	}

	return Decision{
		Reason:  fmt.Sprintf("blocked by account %s: it may not %s, and may not ask to%s", r.Account, n, hint(r.Grants, n)),
		Refused: n,
	}
}

// Standing says whether a session can do anything at all: a limit can have
// stopped it, or it ran out and has to be extended.
func Standing(r Request) Decision {
	if reason := Stopped(r); reason != "" {
		return Decision{Reason: reason}
	}

	if !r.Now.Before(r.SessionUntil) {
		return Decision{Verdict: Ask, Ask: []Need{{Action: Extend}}}
	}

	return Decision{Verdict: Allow}
}

// Stopped returns why a limit stops a session altogether, or "".
func Stopped(r Request) string {
	for _, l := range r.Limits {
		if l.Stop && l.applies(r) {
			return l.reason()
		}
	}

	return ""
}

// limited returns why a limit blocks the request, or "".
func limited(r Request) string {
	for _, l := range r.Limits {
		if l.applies(r) && slices.ContainsFunc(r.Needs, l.blocks) {
			return l.reason()
		}
	}

	return ""
}

func (l Limit) applies(r Request) bool {
	if !l.Until.IsZero() && !r.Now.Before(l.Until) {
		return false
	}

	return l.On.Kind == OnEveryone ||
		l.On == Target{OnAccount, r.Account} ||
		l.On == Target{OnSession, r.Session} ||
		l.On == Target{OnToken, r.Token}
}

func hint(grants []Grant, n Need) string {
	if !n.Action.onBranch() {
		return ""
	}

	var out strings.Builder

	for _, g := range grants {
		if slices.Contains(g.Can, n.Action) && g.repo(n.Repo) {
			out.WriteString(". It may " + string(n.Action) + " to " + strings.Join(g.Branches, ", "))

			if g.Ask {
				out.WriteString(" if it asks")
			}
		}
	}

	return out.String()
}

func names(actions []Action) []string {
	out := make([]string, len(actions))
	for i, a := range actions {
		out[i] = string(a)
	}

	return out
}
