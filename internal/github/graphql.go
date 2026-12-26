package github

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/formatter"
	"github.com/vektah/gqlparser/v2/gqlerror"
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
	maxQuery  = 64 << 10 // the query alone; its variables can hold files
	maxTokens = 20000    // also bounds how deep a query nests
	// maxGraphQL is the largest request.
	maxGraphQL = 1 << 20
	maxIDs     = 100
)

// queryRules are the standard rules without one that GitHub does not apply and
// that gh pr view breaks. They make no suggestions, which take minutes to work
// out for a long name.
var queryRules = sync.OnceValue(func() *rules.Rules {
	r := rules.NewDefaultRules()
	r.RemoveRule("OverlappingFieldsCanBeMerged")

	for _, plain := range []validator.Rule{
		rules.FieldsOnCorrectTypeRuleWithoutSuggestions, rules.KnownArgumentNamesRuleWithoutSuggestions,
		rules.KnownTypeNamesRuleWithoutSuggestions, rules.ScalarLeafsRuleWithoutSuggestions,
		rules.ValuesOfCorrectTypeRuleWithoutSuggestions,
	} {
		r.ReplaceRule(strings.TrimSuffix(plain.Name, "WithoutSuggestions"), plain.RuleFunc)
	}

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
	policy.Merge: words(`mergePullRequest disablePullRequestAutoMerge dequeuePullRequest`),
	policy.Push: words(`createCommitOnBranch createRef updateRef updateRefs deleteRef mergeBranch
		revertPullRequest createLinkedBranch updatePullRequestBranch`),
}

// pinned mutations take the pull request's newest commit in this field, so that
// GitHub refuses them, or judges that commit, if it has moved since.
var pinned = map[string]string{
	"mergePullRequest":        "expectedHeadOid",
	"updatePullRequestBranch": "expectedHeadOid",
	"addPullRequestReview":    "commitOID",
}

type request struct {
	Query         string         `json:"query"`
	OperationName string         `json:"operationName,omitempty"`
	Variables     map[string]any `json:"variables,omitempty"`
}

// ReadGraphQL reads one GraphQL request. The call's Body is printed again from
// what was parsed, so GitHub cannot read the text differently.
func (c *Client) ReadGraphQL(ctx context.Context, body []byte, mayRead MayRead) (*Call, error) {
	op, doc, vars, err := parseRequest(body)
	if err != nil {
		return nil, err
	}

	roots := rootFields(op.SelectionSet, map[string]bool{})

	// Whoever approves a mutation is shown one thing, so it does one thing.
	if op.Operation == ast.Mutation && len(roots) != 1 {
		return nil, refuse("a request can hold one mutation")
	}

	// Everything that can be refused without asking GitHub comes first, so that
	// a refusal says nothing about an ID.
	ids := idList{}
	w := walker{vars: vars, seen: map[visit]bool{}, ids: &ids}

	for _, f := range roots {
		if err = w.root(f); err != nil {
			return nil, err
		}

		for _, a := range f.Definition.Arguments {
			ids.collect(a.Type, f.ArgumentMap(vars)[a.Name])
		}
	}

	objects, err := c.resolve(ctx, ids, mayRead)
	if err != nil {
		return nil, err
	}

	call := &Call{}

	if op.Operation == ast.Mutation {
		err = c.readMutation(call, roots[0], vars, objects)
	} else {
		err = c.readQueries(call, roots, vars, objects)
	}

	if err == nil {
		err = call.tooMuch()
	}

	if err != nil {
		return nil, err
	}

	if call.Body, err = json.Marshal(request{Query: printed(doc), Variables: vars}); err != nil {
		return nil, refuse("the GraphQL request could not be read")
	}

	if op.Operation == ast.Mutation {
		call.seal(string(call.Body), call.facts)
	}

	return call, nil
}

// idList are the distinct IDs in a request's arguments.
type idList []string

func (l *idList) collect(t *ast.Type, v any) {
	switch x := v.(type) {
	case nil:
	case []any:
		for _, e := range x {
			l.collect(t, e)
		}
	case map[string]any:
		for key, e := range x {
			if f := schema.Types[t.Name()].Fields.ForName(key); f != nil {
				l.collect(f.Type, e)
			}
		}
	default:
		if id := fmt.Sprint(v); t.Name() == "ID" && !slices.Contains(*l, id) && len(*l) <= maxIDs {
			*l = append(*l, id)
		}
	}
}

// unusableID is the one answer for every ID that the client cannot use, so that
// it does not learn which exist, or where.
const unusableID = "an ID in the request does not belong to a repo this account may read"

// resolve looks the IDs up, and refuses any that belongs to a repo the client
// cannot read already.
func (c *Client) resolve(ctx context.Context, ids idList, mayRead MayRead) (map[string]object, error) {
	if len(ids) == 0 {
		return nil, nil //nolint:nilnil // no IDs, no objects
	}

	if len(ids) > maxIDs {
		return nil, refuse("a request can name up to %d IDs", maxIDs)
	}

	objects, err := c.lookup(ctx, ids)
	if err != nil {
		return nil, err
	}

	may := map[string]bool{}

	for _, id := range ids {
		obj := objects[id]

		switch {
		case obj.Repo != "":
			if may[obj.Repo] {
				continue
			}

			if may[obj.Repo], err = mayRead(ctx, obj.Repo); err != nil {
				return nil, err
			}

			if !may[obj.Repo] {
				return nil, RefusedError{Reason: unusableID, Log: unusableID + ": it is in " + obj.Repo}
			}
		case !slices.Contains([]string{"User", "Mannequin", "Team", "Bot"}, obj.Kind):
			return nil, refuse(unusableID)
		}
	}

	return objects, nil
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

	if len(body) > maxGraphQL || dec.Decode(&in) != nil || dec.More() || len(in.Query) > maxQuery {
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
		return fail("does not match GitHub's schema: " + problem(errs[0]))
	}

	op := doc.Operations[0]

	vars, err := validator.VariableValues(schema, op, in.Variables)
	if err != nil {
		return fail("has variables that do not match its query")
	}

	return op, doc, vars, nil
}

// unknownField finds the names in the validator's message.
var unknownField = regexp.MustCompile(`^Cannot query field "(\w{1,64})" on type "(\w{1,64})"`)

// problem names the broken rule, and the field if that is what GitHub's schema
// here does not know. The full message can quote the request.
func problem(err *gqlerror.Error) string {
	if m := unknownField.FindStringSubmatch(err.Message); m != nil {
		return "it has no field " + m[2] + "." + m[1]
	}

	if err.Rule == "" {
		return "it is not valid"
	}

	return "rule " + err.Rule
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

func (c *Client) readQueries(call *Call, roots []*ast.Field, vars map[string]any, objects map[string]object) error {
	for _, f := range roots {
		if err := c.readQuery(call, f, vars, objects); err != nil || len(call.Needs) > maxNeeds {
			return err
		}
	}

	return nil
}

func (c *Client) readQuery(call *Call, f *ast.Field, vars map[string]any, objects map[string]object) error {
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

		noRenames(f)
		call.need(policy.Need{Action: policy.Read, Repo: repo})

		return nil
	case "node", "nodes":
		ids, _ := args["ids"].([]any)
		if f.Name == "node" {
			ids = []any{args["id"]}
		}

		for _, id := range ids {
			obj := objects[fmt.Sprint(id)]
			if obj.Repo == "" {
				return refuse(unusableID)
			}

			call.need(policy.Need{Action: policy.Read, Repo: obj.Repo})
		}

		if len(ids) == 0 {
			return refuse("a query has to name its nodes")
		}

		return nil
	}

	return refuse("the query %s is not inside a repo", f.Name)
}

// noRenames keeps GitHub from answering for a repo that has another name now,
// which the grants may not cover.
func noRenames(f *ast.Field) {
	no := &ast.Value{Kind: ast.BooleanValue, Raw: "false"}

	if arg := f.Arguments.ForName("followRenames"); arg != nil {
		arg.Value = no
	} else {
		f.Arguments = append(f.Arguments, &ast.Argument{Name: "followRenames", Value: no})
	}
}

func (c *Client) readMutation(call *Call, f *ast.Field, vars map[string]any, objects map[string]object) error {
	action := mutationAction(f.Name)
	if action == "" {
		return refuse("nobody may %s through git-broker", f.Name)
	}

	args := f.ArgumentMap(vars)
	in := input{client: c, action: action, name: f.Name, objects: objects}

	for _, a := range f.Definition.Arguments {
		if err := in.read(a.Type, a.Name, args[a.Name]); err != nil {
			return err
		}
	}

	if len(in.repos) == 0 {
		return refuse("%s names no repo", f.Name)
	}

	if field, ok := pinned[f.Name]; ok {
		if err := pin(f, vars, field, in.pull); err != nil {
			return err
		}
	}

	if err := in.describe(call); err != nil {
		return err
	}

	if f.Name == "mergePullRequest" {
		call.Merge = &Merge{Repo: in.pull.Repo, Number: in.pull.Number, Base: in.pull.Base, Head: in.pull.Head}
	}

	// Read after pinning, so that whoever approves it sees the commit.
	text, err := json.Marshal(f.ArgumentMap(vars))
	if err != nil {
		return refuse("the GraphQL request could not be read")
	}

	call.Write = &Write{Method: "mutation", Path: f.Name, Body: string(text)}
	call.facts = fmt.Sprintf("%+v", in.pull)

	return nil
}

func mutationAction(name string) policy.Action {
	for action, names := range mutations {
		if slices.Contains(names, name) {
			return action
		}
	}

	return ""
}

// input collects what a mutation's arguments refer to.
type input struct {
	client  *Client
	action  policy.Action
	name    string
	objects map[string]object
	repos   []string
	pull    object
	newBase string
	texts   []string
	bot     bool
	// tag is set if it can change a ref that is not a branch.
	tag bool
}

// describe turns what was found into needs.
func (in *input) describe(call *Call) error {
	n := policy.Need{Action: in.action, Detail: in.name}
	if in.pull.Number != "" {
		n.Detail += " " + in.pull.String()
	}

	switch {
	case in.name == "updatePullRequestBranch":
		// It writes to the pull request's own branch, wherever that is.
		if in.pull.HeadRepo == "" {
			return refuse("the pull request's branch is gone")
		}

		call.need(policy.Need{Action: policy.Read, Repo: in.pull.Repo})

		in.repos, n.Ref = []string{in.pull.HeadRepo}, in.pull.HeadRef
	case in.action == policy.Push:
		n.Ref = policy.AnyBranch
	case in.action == policy.Merge:
		n.Ref = in.pull.Base
	}

	for _, repo := range in.repos {
		n.Repo = repo
		call.need(policy.Need{Action: policy.Read, Repo: repo})
		call.need(n)

		if in.tag {
			call.need(policy.Need{Action: policy.Release, Repo: repo, Detail: n.Detail + ", which can change a tag"})
		}

		if in.bot && (in.action == policy.PR || in.action == policy.Review) {
			call.need(policy.Need{Action: policy.Merge, Repo: repo, Ref: policy.AnyBranch, Detail: n.Detail + ", which can command a bot"})
		}
	}

	// Otherwise a merge that was allowed into one branch could be turned to
	// another in the moment before GitHub carries it out.
	if in.newBase != "" {
		call.need(policy.Need{Action: policy.Merge, Repo: in.pull.Repo, Ref: in.newBase, Detail: "point #" + in.pull.Number + " at " + in.newBase})
	}

	if in.action == policy.Push || in.action != policy.Review && strings.Contains(in.name, "PullRequest") {
		for _, text := range in.texts {
			if len(call.Needs) > maxNeeds {
				break
			}

			call.needToClose(in.client.closes(text, in.repos[0]))
		}
	}

	return nil
}

func (in *input) add(repo string) {
	if repo != "" && !slices.Contains(in.repos, repo) {
		in.repos = append(in.repos, repo)
	}
}

// read walks one argument by its schema type.
func (in *input) read(t *ast.Type, name string, v any) error {
	switch x := v.(type) {
	case nil:
		return nil
	case []any:
		for _, e := range x {
			if err := in.read(t, name, e); err != nil {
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

			if err := in.read(f.Type, key, x[key]); err != nil {
				return err
			}
		}

		return nil
	}

	return in.value(t.Name(), name, fmt.Sprint(v))
}

func (in *input) value(typeName, name, v string) error {
	switch {
	case typeName == "ID":
		in.tag = in.tag || name == "refId" // it does not say what it is
		in.id(v)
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
	case in.name == "mergeBranch" && name == "head" && !objectID.MatchString(v):
		return refuse("mergeBranch has to name the commit in head, not a branch")
	case in.name == "updatePullRequest" && name == "baseRefName":
		in.newBase = v
	case name == "name" && (in.name == "createRef" || in.name == "updateRefs"):
		in.tag = in.tag || !strings.HasPrefix(v, "refs/heads/")
	case name == "botLogins":
		in.bot = true
	case typeName == "String":
		in.bot = in.bot || commandsBot(v)
		in.texts = append(in.texts, v)
	}

	return nil
}

func (in *input) id(id string) {
	obj := in.objects[id]
	in.bot = in.bot || obj.Kind == "Bot"
	in.add(obj.Repo) // none for a person: an assignee or a reviewer

	if obj.Number != "" {
		in.pull = obj
	}
}

// pin adds the commit that was checked to a mutation on a pull request.
func pin(f *ast.Field, vars map[string]any, field string, pull object) error {
	arg := f.Arguments.ForName("input")
	if arg == nil || pull.Head == "" {
		return refuse("%s names no pull request", f.Name)
	}

	given, _ := f.ArgumentMap(vars)["input"].(map[string]any)
	if head, ok := given[field]; ok && head != nil {
		if head != pull.Head {
			return refuse("the pull request has a newer commit than the one named")
		}

		return nil
	}

	if arg.Value.Kind != ast.Variable {
		return refuse("%s has to name the commit in %s", f.Name, field)
	}

	given[field] = pull.Head
	vars[arg.Value.Raw] = given

	return nil
}
