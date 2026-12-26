package github

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/formatter"
	"github.com/vektah/gqlparser/v2/parser"
	"github.com/vektah/gqlparser/v2/validator"
	"github.com/vektah/gqlparser/v2/validator/rules"

	"github.com/savid/git-broker/pkg/policy"
)

// schemaText is GitHub's published schema
// (https://docs.github.com/public/fpt/schema.docs.graphql) without its
// descriptions and @deprecated notes.
//
//go:embed schema.graphql
var schemaText string

var schema = gqlparser.MustLoadSchema(&ast.Source{Name: "schema.graphql", Input: schemaText})

const (
	maxQuery  = 1 << 20
	maxTokens = 20000 // also bounds how deep a query nests
)

// queryRules are the standard rules without one that GitHub does not apply and
// that gh pr view breaks.
var queryRules = sync.OnceValue(func() *rules.Rules {
	r := rules.NewDefaultRules()
	r.RemoveRule("OverlappingFieldsCanBeMerged")

	return r
})

// mutations maps the mutations git-broker serves to actions. Anything else is
// refused. Left out on purpose: auto-merge, which merges later than it was
// approved, and everything about keys, settings, projects and transfers.
var mutations = map[policy.Action][]string{
	policy.PR: words(`createPullRequest updatePullRequest closePullRequest reopenPullRequest
		markPullRequestReadyForReview convertPullRequestToDraft requestReviews requestReviewsByLogin
		resolveReviewThread unresolveReviewThread createIssue updateIssue closeIssue reopenIssue addComment
		updateIssueComment deleteIssueComment addLabelsToLabelable removeLabelsFromLabelable
		clearLabelsFromLabelable addAssigneesToAssignable removeAssigneesFromAssignable
		replaceActorsForAssignable addReaction removeReaction lockLockable unlockLockable minimizeComment
		unminimizeComment pinIssue unpinIssue`),
	policy.Review: words(`addPullRequestReview submitPullRequestReview updatePullRequestReview
		deletePullRequestReview dismissPullRequestReview addPullRequestReviewThread
		addPullRequestReviewThreadReply`),
	policy.Merge: words(`mergePullRequest disablePullRequestAutoMerge dequeuePullRequest updatePullRequestBranch`),
	policy.Push: words(`createCommitOnBranch createRef updateRef updateRefs deleteRef mergeBranch
		revertPullRequest createLinkedBranch`),
}

// pinned mutations take the pull request's newest commit, so that GitHub
// refuses them if it has moved since it was checked.
var pinned = words(`mergePullRequest updatePullRequestBranch`)

type request struct {
	Query         string         `json:"query"`
	OperationName string         `json:"operationName,omitempty"`
	Variables     map[string]any `json:"variables,omitempty"`
}

// ReadGraphQL reads one GraphQL request. The call's Body is printed again from
// what was parsed, so GitHub cannot read the text differently.
func (c *Client) ReadGraphQL(ctx context.Context, body []byte) (*Call, error) {
	op, doc, vars, err := parseRequest(body)
	if err != nil {
		return nil, err
	}

	call := &Call{}
	write := &Write{Method: string(op.Operation)}
	w := walker{vars: vars, seen: map[visit]bool{}}

	for _, f := range rootFields(op.SelectionSet, map[string]bool{}) {
		if op.Operation == ast.Mutation {
			err = c.readMutation(ctx, call, write, f, vars)
		} else {
			err = c.readQuery(ctx, call, f, vars)
		}

		if err == nil {
			err = w.root(f)
		}

		if err != nil {
			return nil, err
		}
	}

	out := request{Query: printed(doc), Variables: vars}
	if call.Body, err = json.Marshal(out); err != nil {
		return nil, refuse("the GraphQL request could not be read")
	}

	if op.Operation == ast.Mutation {
		// The digest covers the whole request, commit included.
		id := digest(string(call.Body))
		for i := range call.Needs {
			if call.Needs[i].Action != policy.Read {
				call.Needs[i].Digest = id
			}
		}

		call.Write = write
	}

	return call, nil
}

// root checks what is read from one of the operation's own fields.
func (w walker) root(f *ast.Field) error {
	if strings.HasPrefix(f.Name, "__") || f.Name == "rateLimit" {
		return nil // the schema and the quota, not data
	}

	in := inRepo
	if f.Name == "viewer" {
		in = person
	}

	var err error

	f.SelectionSet, err = w.check(f.SelectionSet, in, false)

	return err
}

func parseRequest(body []byte) (*ast.OperationDefinition, *ast.QueryDocument, map[string]any, error) {
	fail := func(why string) (*ast.OperationDefinition, *ast.QueryDocument, map[string]any, error) {
		return nil, nil, nil, refuse("the GraphQL request %s", why)
	}

	var in request

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	if len(body) > maxQuery || dec.Decode(&in) != nil || dec.More() {
		return fail("could not be read")
	}

	// Parsers can disagree about unusual characters and block strings. gh
	// sends text in variables, so queries do without both.
	odd := func(r rune) bool { return r > '~' || r < ' ' && r != '\n' && r != '\t' && r != '\r' }
	if strings.ContainsFunc(in.Query, odd) || strings.Contains(in.Query, `"""`) {
		return fail("has to keep text in variables")
	}

	first, err := parser.ParseQueryWithTokenLimit(&ast.Source{Input: in.Query}, maxTokens)
	if err != nil {
		return fail("is not valid")
	}

	doc, err := parser.ParseQueryWithTokenLimit(&ast.Source{Input: printed(first)}, maxTokens)
	if err != nil {
		return fail("is not valid")
	}

	if len(doc.Operations) != 1 || doc.Operations[0].Operation == ast.Subscription {
		return fail("has to hold one query or mutation")
	}

	if errs := validator.ValidateWithRules(schema, doc, queryRules()); len(errs) > 0 {
		return fail("does not match GitHub's schema: " + problem(errs[0].Rule))
	}

	op := doc.Operations[0]

	vars, err := validator.VariableValues(schema, op, in.Variables)
	if err != nil {
		return fail("has variables that do not match its query")
	}

	return op, doc, vars, nil
}

// problem names the broken rule. The full message can quote the request.
func problem(rule string) string {
	if rule == "" {
		return "it is not valid"
	}

	return "rule " + rule
}

func printed(doc *ast.QueryDocument) string {
	var b strings.Builder

	formatter.NewFormatter(&b, formatter.WithCompacted()).FormatQueryDocument(doc)

	return b.String()
}

// rootFields returns the operation's own fields, through fragments.
func rootFields(set ast.SelectionSet, seen map[string]bool) []*ast.Field {
	var out []*ast.Field

	for _, s := range set {
		switch x := s.(type) {
		case *ast.Field:
			out = append(out, x)
		case *ast.InlineFragment:
			out = append(out, rootFields(x.SelectionSet, seen)...)
		case *ast.FragmentSpread:
			if !seen[x.Name] {
				seen[x.Name] = true
				out = append(out, rootFields(x.Definition.SelectionSet, seen)...)
			}
		}
	}

	return out
}

func (c *Client) readQuery(ctx context.Context, call *Call, f *ast.Field, vars map[string]any) error {
	args := f.ArgumentMap(vars)

	switch f.Name {
	case "__schema", "__type", "__typename", "rateLimit", "viewer":
		call.need(policy.Need{Action: policy.Read, Detail: f.Name})

		return nil
	case "repository":
		owner, _ := args["owner"].(string)
		name, _ := args["name"].(string)

		repo, err := c.repo(owner, name)
		if err != nil {
			return err
		}

		call.need(policy.Need{Action: policy.Read, Repo: repo})

		return nil
	case "node", "nodes":
		ids, _ := args["ids"].([]any)
		if f.Name == "node" {
			ids = []any{args["id"]}
		}

		if len(ids) == 0 || len(ids) > 100 {
			return refuse("a query has to name 1 to 100 nodes")
		}

		for _, id := range ids {
			obj, err := c.lookup(ctx, fmt.Sprint(id))
			if err != nil {
				return err
			}

			if obj.Repo == "" {
				return refuse("a %s is not inside a repo", obj.Kind)
			}

			call.need(policy.Need{Action: policy.Read, Repo: obj.Repo})
			call.Found = append(call.Found, obj.Repo)
		}

		return nil
	}

	return refuse("the query %s is not inside a repo", f.Name)
}

func (c *Client) readMutation(ctx context.Context, call *Call, write *Write, f *ast.Field, vars map[string]any) error {
	var action policy.Action

	for a, names := range mutations {
		if slices.Contains(names, f.Name) {
			action = a
		}
	}

	if action == "" {
		return refuse("nobody may %s through git-broker", f.Name)
	}

	args := f.ArgumentMap(vars)
	in := input{client: c, action: action}

	for _, a := range f.Definition.Arguments {
		if err := in.read(ctx, a.Type, a.Name, args[a.Name]); err != nil {
			return err
		}
	}

	if len(in.repos) == 0 {
		return refuse("%s names no repo", f.Name)
	}

	if slices.Contains(pinned, f.Name) {
		if err := pin(f, vars, in.pull); err != nil {
			return err
		}
	}

	if f.Name == "mergePullRequest" {
		call.Merge = &Merge{Repo: in.pull.Repo, Number: in.pull.Number, Head: in.pull.Head}
	}

	in.describe(call, f.Name)
	call.Found = append(call.Found, in.found...)

	// Read after pinning, so that whoever approves it sees the commit.
	text, err := json.Marshal(f.ArgumentMap(vars))
	if err != nil {
		return refuse("the GraphQL request could not be read")
	}

	write.Path = strings.TrimPrefix(write.Path+", "+f.Name, ", ")
	write.Body += string(text)

	return nil
}

// input collects what a mutation's arguments refer to.
type input struct {
	client *Client
	action policy.Action
	repos  []string
	found  []string
	pull   object
	bot    bool
}

func (in *input) describe(call *Call, name string) {
	detail := name
	if in.pull.Number != "" {
		detail += " " + in.pull.String()
	}

	for _, repo := range in.repos {
		call.need(policy.Need{Action: policy.Read, Repo: repo})

		n := policy.Need{Action: in.action, Repo: repo, Detail: detail}
		if in.action == policy.Push {
			n.Ref = policy.AnyBranch
		}

		call.need(n)

		if in.bot && (in.action == policy.PR || in.action == policy.Review) {
			n.Action, n.Detail = policy.Merge, detail+", which can command a bot"
			call.need(n)
		}
	}
}

func (in *input) add(repo string) {
	if repo != "" && !slices.Contains(in.repos, repo) {
		in.repos = append(in.repos, repo)
	}
}

// read walks one argument by its schema type. Every ID is looked up at GitHub,
// because an ID does not say which repo it belongs to.
func (in *input) read(ctx context.Context, t *ast.Type, name string, v any) error {
	switch x := v.(type) {
	case nil:
		return nil
	case []any:
		for _, e := range x {
			if err := in.read(ctx, t, name, e); err != nil {
				return err
			}
		}

		return nil
	case map[string]any:
		if t.Name() == "AgentAssignmentInput" { // hands the issue to a coding agent
			in.bot = true
		}

		// In order, so that the same request always reads the same.
		for _, key := range slices.Sorted(maps.Keys(x)) {
			f := schema.Types[t.Name()].Fields.ForName(key)
			if f == nil {
				return refuse("%s has an unknown field", t.Name())
			}

			if err := in.read(ctx, f.Type, key, x[key]); err != nil {
				return err
			}
		}

		return nil
	}

	return in.value(ctx, t.Name(), name, fmt.Sprint(v))
}

func (in *input) value(ctx context.Context, typeName, name, v string) error {
	switch {
	case typeName == "ID":
		return in.id(ctx, v)
	case typeName == "URI":
		return refuse("%s names its target by address", name)
	case name == "repositoryNameWithOwner":
		owner, repo, _ := strings.Cut(v, "/")

		full, err := in.client.repo(owner, repo)
		if err != nil {
			return err
		}

		in.add(full)
	case name == "headRefName" && strings.Contains(v, ":"):
		return refuse("a pull request has to come from a branch in the same repo")
	case name == "botLogins":
		in.bot = true
	case typeName == "String" && commandsBot(v):
		in.bot = true
	}

	return nil
}

func (in *input) id(ctx context.Context, id string) error {
	obj, err := in.client.lookup(ctx, id)
	if err != nil {
		return err
	}

	switch obj.Kind {
	case "User", "Mannequin", "Team":
		return nil // an assignee or a reviewer
	case "Bot":
		in.bot = true

		return nil
	}

	if obj.Repo == "" {
		return refuse("a %s is not inside a repo", obj.Kind)
	}

	in.add(obj.Repo)
	in.found = append(in.found, obj.Repo, obj.HeadRepo)

	if obj.Kind == "PullRequest" {
		in.pull = obj

		// These change the pull request's own branch, wherever it is.
		if in.action == policy.Merge || in.action == policy.Push {
			in.add(obj.HeadRepo)
		}
	}

	return nil
}

// pin adds the commit that was checked to a merge.
func pin(f *ast.Field, vars map[string]any, pull object) error {
	arg := f.Arguments.ForName("input")
	if arg == nil || pull.Head == "" {
		return refuse("%s names no pull request", f.Name)
	}

	given, _ := f.ArgumentMap(vars)["input"].(map[string]any)
	if head, ok := given["expectedHeadOid"]; ok && head != nil {
		if head != pull.Head {
			return refuse("the pull request has a newer commit than the one named")
		}

		return nil
	}

	if arg.Value.Kind != ast.Variable {
		return refuse("%s has to name the commit in expectedHeadOid", f.Name)
	}

	given["expectedHeadOid"] = pull.Head
	vars[arg.Value.Raw] = given

	return nil
}
