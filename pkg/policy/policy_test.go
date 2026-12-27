package policy_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savid/git-broker/pkg/policy"
)

const (
	repoA = "github.com/savid/a"
	repoB = "github.com/savid/b"
)

var now = time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

// orbs is the example account of the design.
func orbs() []policy.Grant {
	return []policy.Grant{
		{Repos: []string{repoA, "github.com/ethpandaops/x"}, Can: []policy.Action{policy.Read, policy.PR}},
		{Repos: []string{repoA}, Can: []policy.Action{policy.Push}, Branches: []string{"agent/*"}},
		{Can: []policy.Action{policy.Sign}},
		{Repos: []string{"github.com/savid/*"}, Can: []policy.Action{policy.Read}, PublicOnly: true},
		{
			Repos: []string{"github.com/savid/*"}, Can: []policy.Action{policy.Read, policy.Push, policy.Merge},
			Branches: []string{"main"},
			Ask:      true,
		},
	}
}

func decide(change func(*policy.Request), needs ...policy.Need) policy.Decision {
	r := policy.Request{
		Now: now, Account: "orbs", Session: "s", Token: "t-1", SessionUntil: now.Add(time.Hour), Grants: orbs(), Needs: needs,
	}
	if change != nil {
		change(&r)
	}

	return policy.Decide(r)
}

func push(repo, ref string) policy.Need {
	return policy.Need{Action: policy.Push, Repo: repo, Ref: ref}
}

func TestStandingGrants(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		need policy.Need
		want policy.Verdict
	}{
		"listed repo":                 {policy.Need{Action: policy.Read, Repo: repoA}, policy.Allow},
		"same name on another server": {policy.Need{Action: policy.Read, Repo: "git.example/savid/a"}, policy.Refuse},
		"repo below a listed name":    {policy.Need{Action: policy.PR, Repo: repoA + "/sub"}, policy.Refuse},
		"longer repo name":            {policy.Need{Action: policy.PR, Repo: repoA + "b"}, policy.Refuse},
		"public repo by owner":        {policy.Need{Action: policy.Read, Repo: repoB, Public: true}, policy.Allow},
		"private repo by owner asks":  {policy.Need{Action: policy.Read, Repo: repoB}, policy.Ask},
		"owner pattern stays shallow": {policy.Need{Action: policy.Read, Repo: "github.com/savid/b/c", Public: true}, policy.Refuse},
		"another owner":               {policy.Need{Action: policy.Read, Repo: "github.com/savidx/b", Public: true}, policy.Refuse},
		"action not granted":          {policy.Need{Action: policy.CI, Repo: repoA}, policy.Refuse},
		"signing":                     {policy.Need{Action: policy.Sign}, policy.Allow},
		"branch in the prefix":        {push(repoA, "agent/x/y"), policy.Allow},
		"the bare prefix":             {push(repoA, "agent"), policy.Refuse},
		"almost the prefix":           {push(repoA, "agentx/y"), policy.Refuse},
		"main asks":                   {push(repoA, "main"), policy.Ask},
		"a rule for main is exact":    {push(repoA, "main-anything"), policy.Refuse},
		"case differs":                {push(repoA, "Main"), policy.Refuse},
		"an API write to any branch":  {push(repoA, policy.AnyBranch), policy.Refuse},
		"before the branch is named":  {push(repoA, ""), policy.Allow},
		"a branch called refs/...":    {push(repoA, "refs/heads/agent/x"), policy.Refuse},
		"no push grant at all":        {push("github.com/ethpandaops/x", ""), policy.Refuse},
	} {
		if d := decide(nil, tc.need); d.Verdict != tc.want {
			t.Errorf("%s: %+v, want verdict %d", name, d, tc.want)
		}
	}
}

// One request can need several things. Every one has to be covered, and an
// unknown request, which needs nothing, is refused.
func TestEveryNeedCounts(t *testing.T) {
	t.Parallel()

	if d := decide(nil); d.Verdict != policy.Refuse {
		t.Errorf("no needs: %+v", d)
	}

	if d := decide(nil, push(repoA, "agent/x"), push(repoA, "other")); d.Verdict != policy.Refuse {
		t.Errorf("one refused branch: %+v", d)
	}

	d := decide(nil, push(repoA, "agent/x"), push(repoA, "main"))
	if d.Verdict != policy.Ask || !slices.Equal(d.Ask, []policy.Need{push(repoA, "main")}) {
		t.Errorf("one branch to ask about: %+v", d)
	}
}

// A title is not shown to an account that would have to ask to read the repo.
func TestRefusalKeepsTitles(t *testing.T) {
	t.Parallel()

	need := policy.Need{Action: policy.Review, Repo: repoB, Detail: "SECRETTITLE"}
	if d := decide(nil, policy.Need{Action: policy.Read, Repo: repoB}, need); d.Verdict != policy.Refuse || strings.Contains(d.Reason, "SECRETTITLE") {
		t.Errorf("not readable yet: %+v", d)
	}

	need.Repo = repoA
	if d := decide(nil, policy.Need{Action: policy.Read, Repo: repoA}, need); !strings.Contains(d.Reason, "SECRETTITLE") {
		t.Errorf("readable: %+v", d)
	}
}

// Branches limit merges as they do pushes.
func TestMergesGoIntoGrantedBranches(t *testing.T) {
	t.Parallel()

	merge := func(ref string) policy.Need { return policy.Need{Action: policy.Merge, Repo: repoA, Ref: ref} }
	grant := func(ask bool, branches ...string) func(*policy.Request) {
		return func(r *policy.Request) {
			r.Grants = []policy.Grant{{Repos: []string{repoA}, Can: []policy.Action{policy.Merge}, Branches: branches, Ask: ask}}
		}
	}

	for name, tc := range map[string]struct {
		change func(*policy.Request)
		ref    string
		want   policy.Verdict
	}{
		"into its branch":              {grant(false, "agent/*"), "agent/x", policy.Allow},
		"into another":                 {grant(false, "agent/*"), "main", policy.Refuse},
		"asks for its branch":          {grant(true, "main"), "main", policy.Ask},
		"cannot ask for another":       {grant(true, "main"), "release", policy.Refuse},
		"a bot, with some branches":    {grant(false, "agent/*"), policy.AnyBranch, policy.Ask},
		"a bot, with every branch":     {grant(false, "*"), policy.AnyBranch, policy.Allow},
		"a bot asks":                   {grant(true, "main"), policy.AnyBranch, policy.Ask},
		"no branch named is no branch": {grant(false, "agent/*"), "", policy.Refuse},
	} {
		if d := decide(tc.change, merge(tc.ref)); d.Verdict != tc.want {
			t.Errorf("%s: %+v, want verdict %d", name, d, tc.want)
		}
	}

	limited := func(r *policy.Request) {
		grant(false, "*")(r)
		r.Limits = []policy.Limit{{On: policy.Target{Kind: policy.OnEveryone}, Only: policy.Scope{Branches: []string{"agent/*"}}}}
	}
	if d := decide(limited, merge("main")); d.Verdict != policy.Refuse {
		t.Errorf("past a limit on branches: %+v", d)
	}
}

func TestExclusionWins(t *testing.T) {
	t.Parallel()

	for ref, want := range map[string]policy.Verdict{
		"x": policy.Allow, "main": policy.Refuse, "main2": policy.Allow, policy.AnyBranch: policy.Refuse,
		"release/1": policy.Refuse, "release": policy.Allow,
	} {
		d := decide(func(r *policy.Request) {
			r.Grants = []policy.Grant{{
				Repos: []string{repoA}, Can: []policy.Action{policy.Push}, Branches: []string{"*", "!main", "!release/*"},
			}}
		}, push(repoA, ref))
		if d.Verdict != want {
			t.Errorf("push to %q: %+v, want verdict %d", ref, d, want)
		}
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()

	readOnly := policy.Scope{Can: []policy.Action{policy.Read}}
	read := policy.Need{Action: policy.Read, Repo: repoA}

	for name, tc := range map[string]struct {
		limit policy.Limit
		need  policy.Need
		want  policy.Verdict
	}{
		"read-only blocks a push":     {policy.Limit{On: policy.Target{Kind: policy.OnSession, ID: "s"}, Only: readOnly}, push(repoA, "agent/x"), policy.Refuse},
		"read-only blocks the asking": {policy.Limit{On: policy.Target{Kind: policy.OnSession, ID: "s"}, Only: readOnly}, push(repoA, "main"), policy.Refuse},
		"read-only blocks signing":    {policy.Limit{On: policy.Target{Kind: policy.OnToken, ID: "t-1"}, Only: readOnly}, policy.Need{Action: policy.Sign}, policy.Refuse},
		"read-only leaves reads":      {policy.Limit{On: policy.Target{Kind: policy.OnAccount, ID: "orbs"}, Only: readOnly}, read, policy.Allow},
		"other repos":                 {policy.Limit{On: policy.Target{Kind: policy.OnEveryone}, Only: policy.Scope{Repos: []string{repoB}}}, read, policy.Refuse},
		"other branches":              {policy.Limit{On: policy.Target{Kind: policy.OnEveryone}, Only: policy.Scope{Branches: []string{"agent/y"}}}, push(repoA, "agent/x"), policy.Refuse},
		"stop":                        {policy.Limit{On: policy.Target{Kind: policy.OnEveryone}, Stop: true}, read, policy.Refuse},
		"another token":               {policy.Limit{On: policy.Target{Kind: policy.OnToken, ID: "t-2"}, Stop: true}, read, policy.Allow},
		"a session with that name":    {policy.Limit{On: policy.Target{Kind: policy.OnSession, ID: "orbs"}, Stop: true}, read, policy.Allow},
		"ended":                       {policy.Limit{On: policy.Target{Kind: policy.OnEveryone}, Stop: true, Until: now}, read, policy.Allow},
		"not ended yet":               {policy.Limit{On: policy.Target{Kind: policy.OnEveryone}, Stop: true, Until: now.Add(1)}, read, policy.Refuse},
	} {
		if d := decide(func(r *policy.Request) { r.Limits = []policy.Limit{tc.limit} }, tc.need); d.Verdict != tc.want {
			t.Errorf("%s: %+v, want verdict %d", name, d, tc.want)
		}
	}
}

// A limit beats an approval, and a limit never adds access.
func TestLimitsBeatApprovals(t *testing.T) {
	t.Parallel()

	main := push(repoA, "main")
	approved := func(r *policy.Request) {
		r.Approvals = []policy.Approval{{ID: "a-1", Needs: []policy.Need{main}, Until: now.Add(time.Hour)}}
	}

	if d := decide(approved, main); d.Verdict != policy.Allow {
		t.Fatalf("approved: %+v", d)
	}

	d := decide(func(r *policy.Request) {
		approved(r)
		r.Limits = []policy.Limit{{
			On: policy.Target{Kind: policy.OnSession, ID: "s"}, Only: policy.Scope{Can: []policy.Action{policy.Read}},
			By: "watchdog", Why: "6 pushes in 10 minutes", Until: now.Add(15 * time.Minute),
		}}
	}, main)
	if want := "blocked by a limit on session s, set by watchdog: 6 pushes in 10 minutes (only read until 09:15 UTC)"; d.Reason != want {
		t.Errorf("reason %q, want %q", d.Reason, want)
	}

	d = decide(func(r *policy.Request) {
		r.Limits = []policy.Limit{{
			On: policy.Target{Kind: policy.OnToken, ID: "t-1"}, Only: policy.Scope{Can: []policy.Action{policy.CI}},
		}}
	}, policy.Need{Action: policy.CI, Repo: repoA})
	if d.Verdict != policy.Refuse || !strings.Contains(d.Reason, "account orbs") {
		t.Errorf("a token that asked for more than its account: %+v", d)
	}
}

func TestApprovals(t *testing.T) {
	t.Parallel()

	asked := policy.Need{Action: policy.Push, Repo: repoA, Ref: "main", Digest: "one"}
	other := asked
	other.Digest = "two"
	ahead := asked
	ahead.Digest = ""

	for name, tc := range map[string]struct {
		approval policy.Approval
		need     policy.Need
		want     policy.Verdict
		used     bool
	}{
		"once, the same commit":         {policy.Approval{Once: true, Needs: []policy.Need{asked}, Until: now.Add(1)}, asked, policy.Allow, true},
		"once, another commit":          {policy.Approval{Once: true, Needs: []policy.Need{asked}, Until: now.Add(1)}, other, policy.Ask, false},
		"once never matches no digest":  {policy.Approval{Once: true, Needs: []policy.Need{ahead}, Until: now.Add(1)}, ahead, policy.Ask, false},
		"for a while, another commit":   {policy.Approval{Needs: []policy.Need{asked}, Until: now.Add(1)}, other, policy.Allow, false},
		"for a while, another branch":   {policy.Approval{Needs: []policy.Need{asked}, Until: now.Add(1)}, push(repoA, "dev"), policy.Refuse, false},
		"for a while, another repo":     {policy.Approval{Needs: []policy.Need{asked}, Until: now.Add(1)}, push(repoB, "main"), policy.Ask, false},
		"for a while, another action":   {policy.Approval{Needs: []policy.Need{asked}, Until: now.Add(1)}, policy.Need{Action: policy.Merge, Repo: repoA, Ref: "main"}, policy.Ask, false},
		"for a while, but it has ended": {policy.Approval{Needs: []policy.Need{asked}, Until: now}, asked, policy.Ask, false},
	} {
		tc.approval.ID = "a-1"
		d := decide(func(r *policy.Request) { r.Approvals = []policy.Approval{tc.approval} }, tc.need)

		if d.Verdict != tc.want || (len(d.Used) == 1) != tc.used {
			t.Errorf("%s: %+v, want verdict %d, used %v", name, d, tc.want, tc.used)
		}
	}
}

// When a session has run out, the only thing to ask for is more time, but a
// limit still refuses first.
func TestExpiredSession(t *testing.T) {
	t.Parallel()

	expired := func(r *policy.Request) { r.SessionUntil = now }
	read := policy.Need{Action: policy.Read, Repo: repoA}

	if d := decide(expired, read); d.Verdict != policy.Ask || !slices.Equal(d.Ask, []policy.Need{{Action: policy.Extend}}) {
		t.Errorf("expired: %+v", d)
	}

	d := decide(func(r *policy.Request) {
		expired(r)
		r.Limits = []policy.Limit{{On: policy.Target{Kind: policy.OnEveryone}, Stop: true}}
	}, read)
	if d.Verdict != policy.Refuse {
		t.Errorf("expired and stopped: %+v", d)
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	read := []policy.Action{policy.Read}

	for name, tc := range map[string]struct {
		grant policy.Grant
		ok    bool
	}{
		"one repo":           {policy.Grant{Repos: []string{repoA}, Can: read}, true},
		"nested groups":      {policy.Grant{Repos: []string{"git.example:8443/a/b/c"}, Can: read}, true},
		"an owner":           {policy.Grant{Repos: []string{"github.com/savid/*"}, Can: read}, true},
		"signing":            {policy.Grant{Can: []policy.Action{policy.Sign}}, true},
		"no server":          {policy.Grant{Repos: []string{"savid/a"}, Can: read}, false},
		"a whole server":     {policy.Grant{Repos: []string{"github.com/*"}, Can: read}, false},
		"wildcard inside":    {policy.Grant{Repos: []string{"github.com/*/a"}, Can: read}, false},
		"partial wildcard":   {policy.Grant{Repos: []string{"github.com/savid/a*"}, Can: read}, false},
		"upper case":         {policy.Grant{Repos: []string{"github.com/Savid/a"}, Can: read}, false},
		"dots":               {policy.Grant{Repos: []string{"github.com/savid/.."}, Can: read}, false},
		"no repos":           {policy.Grant{Can: read}, false},
		"no actions":         {policy.Grant{Repos: []string{repoA}}, false},
		"extend":             {policy.Grant{Repos: []string{repoA}, Can: []policy.Action{policy.Extend}}, false},
		"push, no branches":  {policy.Grant{Repos: []string{repoA}, Can: []policy.Action{policy.Push}}, false},
		"merge, no branches": {policy.Grant{Repos: []string{repoA}, Can: []policy.Action{policy.Merge}}, false},
		"branches, no push":  {policy.Grant{Repos: []string{repoA}, Can: read, Branches: []string{"main"}}, false},
		"all but one branch": {policy.Grant{Repos: []string{repoA}, Can: []policy.Action{policy.Push}, Branches: []string{"*", "!main"}}, true},
		"prefix without /":   {policy.Grant{Repos: []string{repoA}, Can: []policy.Action{policy.Push}, Branches: []string{"agent*"}}, false},
		"only an exclusion":  {policy.Grant{Repos: []string{repoA}, Can: []policy.Action{policy.Push}, Branches: []string{"!main"}}, false},
		"a full ref":         {policy.Grant{Repos: []string{repoA}, Can: []policy.Action{policy.Push}, Branches: []string{"refs/heads/main"}}, false},
		"excluding one":      {policy.Grant{Repos: []string{repoA}, Can: []policy.Action{policy.Push}, Branches: []string{"*", "!refs/heads/main"}}, false},
		"a clone address":    {policy.Grant{Repos: []string{repoA + ".git"}, Can: read}, false},
	} {
		if err := tc.grant.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: Validate() = %v, want ok %v", name, err, tc.ok)
		}
	}
}

// A standing grant must not quietly take the asking out of another one.
func TestOverridden(t *testing.T) {
	t.Parallel()

	grant := func(repo string, can policy.Action, branches ...string) policy.Grant {
		return policy.Grant{Repos: []string{repo}, Can: []policy.Action{can}, Branches: branches}
	}
	public := grant(repoA, policy.Read)
	public.PublicOnly = true

	for name, tc := range map[string]struct {
		standing, ask policy.Grant
		ok            bool
	}{
		"every branch":            {grant(repoA, policy.Push, "*"), grant(repoA, policy.Push, "main"), false},
		"the owner's repos":       {grant("github.com/savid/*", policy.Merge, "main"), grant(repoA, policy.Merge, "main"), false},
		"the same tree":           {grant(repoA, policy.Push, "agent/*"), grant(repoA, policy.Push, "main", "agent/x/*"), false},
		"another exclusion":       {grant(repoA, policy.Push, "*", "!release"), grant(repoA, policy.Push, "main"), false},
		"reading":                 {grant(repoA, policy.Read), grant(repoA, policy.Read), false},
		"signing":                 {policy.Grant{Can: []policy.Action{policy.Sign}}, policy.Grant{Can: []policy.Action{policy.Sign}}, false},
		"main left out":           {grant(repoA, policy.Push, "*", "!main"), grant(repoA, policy.Push, "main"), true},
		"part of a tree":          {grant(repoA, policy.Push, "agent/*", "!agent/x"), grant(repoA, policy.Push, "agent/*"), true},
		"a tree left out":         {grant(repoA, policy.Push, "*", "!agent/*"), grant(repoA, policy.Push, "agent/*", "!agent/x"), true},
		"narrower":                {grant(repoA, policy.Push, "agent/*"), grant(repoA, policy.Push, "*"), true},
		"another repo":            {grant(repoB, policy.Push, "*"), grant(repoA, policy.Push, "main"), true},
		"one of the owner's":      {grant(repoA, policy.Read), grant("github.com/savid/*", policy.Read), true},
		"another action":          {grant(repoA, policy.Push, "*"), grant(repoA, policy.Merge, "main"), true},
		"while the repo's public": {public, grant(repoA, policy.Read), true},
	} {
		tc.ask.Ask = true

		if err := policy.Overridden([]policy.Grant{tc.ask, tc.standing}); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok %v", name, err, tc.ok)
		}
	}
}

// Git asks for push access before it says that it pushes a tag.
func TestPushingATag(t *testing.T) {
	t.Parallel()

	release := func(r *policy.Request) {
		r.Grants = []policy.Grant{{Repos: []string{repoA}, Can: []policy.Action{policy.Release}}}
	}

	for need, want := range map[policy.Need]policy.Verdict{
		push(repoA, ""):                              policy.Allow,
		push(repoB, ""):                              policy.Refuse,
		push(repoA, "main"):                          policy.Refuse,
		push(repoA, policy.AnyBranch):                policy.Refuse,
		{Action: policy.Release, Repo: repoA}:        policy.Allow,
		{Action: policy.Merge, Repo: repoA, Ref: ""}: policy.Refuse,
	} {
		if d := decide(release, need); d.Verdict != want {
			t.Errorf("%+v: %+v, want verdict %d", need, d, want)
		}
	}
}
