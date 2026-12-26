package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/savid/git-broker/pkg/policy"
)

// UploadsPrefix is where the gateway serves GitHub's separate host for release
// files.
const UploadsPrefix = "/uploads"

const maxBody = 8 << 20

// restReads are the paths below repos/{owner}/{name} that show only that repo.
// Left out on purpose: forks, timelines and linked issues, which show other
// repos, and settings such as keys, hooks and collaborators.
var restReads = compile(
	``,
	`branches(/.+)?`,
	`commits(/[^/]+(/(status|statuses|check-runs|check-suites|comments))?)?`,
	`compare/.+`,
	`contents(/.*)?`,
	`git/(refs|ref|matching-refs|trees|blobs|commits|tags)(/.+)?`,
	`issues(/\d+(/(comments|labels|reactions))?)?`,
	`issues/comments(/\d+(/reactions)?)?`,
	`pulls(/\d+(/(files|commits|comments|reviews|requested_reviewers|merge))?)?`,
	`pulls/\d+/reviews/\d+(/comments)?`,
	`pulls/comments(/\d+(/reactions)?)?`,
	`(labels|milestones|releases|tags|comments|statuses|check-runs|check-suites|rulesets|rules/branches)(/.+)?`,
	`actions/(runs|jobs|workflows|artifacts|caches)(/.+)?`,
	`readme(/.+)?`,
	`license|languages|topics|contributors|assignees`,
	`(tarball|zipball)(/.+)?`,
)

// restWrites map writes to actions. Left out on purpose: keys, hooks,
// collaborators, secrets, forks, settings and codespaces, which outlive a
// revoked session or carry a login of their own. So are merging, updating a
// branch and submitting a review that was begun before: gh does those through
// GraphQL, where git-broker looks the pull request up.
var restWrites = []struct {
	action policy.Action
	paths  []*regexp.Regexp
}{
	{policy.Review, compile(`pulls/\d+/reviews(/\d+(/dismissals)?)?`)},
	{policy.Push, compile(`contents/.+`, `git/(refs|blobs|trees|commits|tags)(/.+)?`, `merges`)},
	{policy.Release, compile(`releases(/.+)?`)},
	{policy.CI, compile(`statuses/[^/]+`, `check-runs(/\d+)?`, `dispatches`, `actions/(runs|jobs|workflows)/.+`)},
	{policy.PR, compile(
		`pulls(/\d+(/(requested_reviewers|comments|comments/\d+/replies))?)?`,
		`pulls/comments/\d+(/reactions(/\d+)?)?`,
		`issues(/\d+(/(comments|labels|labels/[^/]+|assignees|lock|reactions|reactions/\d+))?)?`,
		`issues/comments/\d+(/reactions(/\d+)?)?`,
		`labels(/[^/]+)?`, `milestones(/\d+)?`,
		`commits/[^/]+/comments`, `comments/\d+(/reactions(/\d+)?)?`,
	)},
}

func compile(patterns ...string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(patterns))
	for i, p := range patterns {
		out[i] = regexp.MustCompile(`^(?:` + p + `)$`)
	}

	return out
}

func matches(patterns []*regexp.Regexp, s string) bool {
	return slices.ContainsFunc(patterns, func(p *regexp.Regexp) bool { return p.MatchString(s) })
}

// ReadREST reads a REST call. The repo is in its path.
func (c *Client) ReadREST(r *http.Request, mayRead MayRead) (*Call, error) {
	reads := r.Method == http.MethodGet || r.Method == http.MethodHead

	parts, err := pathParts(r.URL)
	if err != nil {
		return nil, err
	}

	if !plainAccept(r.Header.Values("Accept")) {
		return nil, refuse("that media type is not served; use application/vnd.github+json")
	}

	path := strings.Join(parts, "/")

	if reads && r.ContentLength != 0 {
		return nil, refuse("a read cannot have a body")
	}

	if reads && slices.Contains([]string{"", "meta", "rate_limit", "user"}, path) {
		return &Call{Needs: []policy.Need{{Action: policy.Read, Detail: "/" + path}}}, nil
	}

	upload := "/"+parts[0] == UploadsPrefix
	if upload {
		parts = parts[1:]
	}

	if len(parts) < 3 || parts[0] != "repos" {
		return nil, refuse("%s is not inside a repo", shown(r.Method, path))
	}

	repo, err := c.repo(parts[1], parts[2])
	if err != nil {
		return nil, err
	}

	tail := strings.Join(parts[3:], "/")
	call := &Call{Needs: []policy.Need{{Action: policy.Read, Repo: repo}}}

	if reads {
		// owner:branch names a fork, which is another repo.
		fork := strings.HasPrefix(tail, "compare/") && strings.Contains(tail, ":")
		if upload || fork || !matches(restReads, tail) {
			return nil, refuse("nobody may %s through git-broker", shown(r.Method, tail))
		}

		return call, nil
	}

	if throughGH.MatchString(tail) {
		return nil, refuse("git-broker does this only for gh pr merge, gh pr update-branch and gh pr review")
	}

	n := policy.Need{Action: writes(r.Method, tail, upload), Repo: repo, Detail: shown(r.Method, tail)}
	if n.Action == "" {
		return nil, refuse("nobody may %s through git-broker", shown(r.Method, tail))
	}

	if upload {
		return call, call.readUpload(r, n)
	}

	return call, c.readWrite(r, call, n, tail, mayRead)
}

// mediaType matches what gh and people ask for. Rendered HTML is left out,
// because it shows whether what a text links to exists.
var mediaType = regexp.MustCompile(`^(\*/\*|application/(json|octet-stream)|application/vnd\.github[a-z0-9.-]*(\+json)?)$`)

func plainAccept(values []string) bool {
	for v := range strings.SplitSeq(strings.Join(values, ","), ",") {
		kind, _, _ := strings.Cut(v, ";")
		kind = strings.ToLower(strings.TrimSpace(kind))

		if kind != "" && (!mediaType.MatchString(kind) || strings.Contains(kind, "html") || strings.Contains(kind, "full")) {
			return false
		}
	}

	return true
}

var (
	releaseUpload = regexp.MustCompile(`^releases/\d+/assets$`)
	branchRef     = regexp.MustCompile(`^git/refs/heads/(.+)$`)
	throughGH     = regexp.MustCompile(`^pulls/\d+/(merge|update-branch|reviews/\d+/events)$`)
	newReview     = regexp.MustCompile(`^pulls/\d+/reviews$`)
	onePull       = regexp.MustCompile(`^pulls/\d+$`)
	startWorkflow = regexp.MustCompile(`^actions/workflows/[^/]+/dispatches$`)
)

// readUpload reads the upload of a release file. The file is not kept, so
// approving one exact upload is not possible: it has no digest.
func (c *Call) readUpload(r *http.Request, n policy.Need) error {
	query := r.URL.Query()
	for name := range query {
		if name != "name" && name != "label" {
			return refuse("an upload takes only a name and a label")
		}
	}

	r.URL.RawQuery = query.Encode()
	n.Detail += " as " + shown("", query.Get("name"))
	c.need(n)
	c.Write = &Write{Method: r.Method, Path: r.URL.EscapedPath() + "?" + r.URL.RawQuery}

	return nil
}

// writes returns the action a write needs, or "" for one that nobody may make.
func writes(method, tail string, upload bool) policy.Action {
	if upload {
		if method == http.MethodPost && releaseUpload.MatchString(tail) {
			return policy.Release
		}

		return ""
	}

	for _, w := range restWrites {
		if matches(w.paths, tail) {
			return w.action
		}
	}

	return ""
}

// readWrite reads the body of an API write and what it needs.
func (c *Client) readWrite(r *http.Request, call *Call, n policy.Need, tail string, mayRead MayRead) error {
	// Whoever approves it is shown the body, and GitHub reads some fields from
	// either place.
	if r.URL.RawQuery != "" {
		return refuse("a write takes its fields in the body, not in the address")
	}

	body, err := call.readBody(r)
	if err != nil {
		return err
	}

	fields, _ := body.(map[string]any)

	if n.Action == policy.Push {
		n.Ref = policy.AnyBranch

		if m := branchRef.FindStringSubmatch(tail); m != nil && policy.ValidBranch(m[1]) {
			n.Ref = m[1]
		}
	}

	if err = checkWrite(fields, tail, n.Repo); err != nil {
		return err
	}

	if startWorkflow.MatchString(tail) {
		if call.facts, err = c.workflowCommit(r, n.Repo, fields, mayRead); err != nil {
			return err
		}

		if call.facts != "" {
			ref, _ := fields["ref"].(string)
			n.Detail += " on " + ref + " at " + call.facts[:7]
		}
	}

	call.need(n)
	call.Write = &Write{Method: r.Method, Path: r.URL.EscapedPath(), Body: string(call.Body)}

	talks := n.Action == policy.PR || n.Action == policy.Review
	if talks && (anyText(body, commandsBot) || fields["agent_assignment"] != nil) {
		call.need(policy.Need{Action: policy.Merge, Repo: n.Repo, Ref: policy.AnyBranch, Detail: n.Detail + ", which can command a bot"})
	}

	if base, _ := fields["base"].(string); base != "" && onePull.MatchString(tail) {
		call.need(policy.Need{Action: policy.Merge, Repo: n.Repo, Ref: base, Detail: n.Detail + " at " + base})
	}

	if n.Action == policy.Push || tail == "pulls" || onePull.MatchString(tail) {
		anyText(body, func(text string) bool {
			call.needToClose(c.closes(text, n.Repo))

			return false
		})
	}

	call.seal(r.Method, r.URL.EscapedPath(), string(call.Body), call.facts)

	return nil
}

// checkWrite refuses a write that names something its client can still change
// after it was approved.
func checkWrite(fields map[string]any, tail, repo string) error {
	commitIn := func(field string) bool {
		id, _ := fields[field].(string)

		return objectID.MatchString(id)
	}

	switch {
	case newReview.MatchString(tail) && !commitIn("commit_id"):
		return refuse("a review has to name the commit in commit_id, or use gh pr review")
	case tail == "merges" && !commitIn("head"):
		return refuse("a merge has to name the commit in head, not a branch")
	case strings.HasPrefix(tail, "releases") && (tail == "releases" || fields["target_commitish"] != nil) && !commitIn("target_commitish"):
		return refuse("a release has to name its commit: add --target <commit>")
	case tail == "pulls":
		return ownHead(fields, repo)
	}

	return nil
}

// workflowCommit says which commit a workflow would run on. GitHub takes only
// the name of a branch or a tag.
func (c *Client) workflowCommit(r *http.Request, repo string, fields map[string]any, mayRead MayRead) (string, error) {
	// A repo the client cannot read is not asked about. The policy refuses it,
	// or asks for it, and then this is read again.
	if ok, err := mayRead(r.Context(), repo); err != nil || !ok {
		return "", err
	}

	ref, _ := fields["ref"].(string)

	return c.commit(r.Context(), repo, ref)
}

// readBody reads a JSON body and encodes it again, so that GitHub cannot read
// it differently.
func (c *Call) readBody(r *http.Request) (any, error) {
	c.Body = []byte{}

	if r.Header.Get("Content-Encoding") != "" {
		return nil, refuse("the request could not be read")
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, refuse("the request broke off")
	}

	if len(raw) > maxBody {
		return nil, refuse("the request is too large")
	}

	r.Body = io.NopCloser(bytes.NewReader(raw)) // to read it again after a wait

	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil //nolint:nilnil // no body is not an error
	}

	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "" && kind != "application/json" {
		return nil, refuse("API writes have to be JSON")
	}

	body, err := decodeJSON(raw)
	if err != nil {
		return nil, refuse("the request is not valid JSON")
	}

	if c.Body, err = json.Marshal(body); err != nil {
		return nil, refuse("the request could not be read")
	}

	return body, nil
}

// ownHead refuses a pull request from a fork, whose commits another repo owns.
func ownHead(fields map[string]any, repo string) error {
	head, _ := fields["head"].(string)
	owner, _, fork := strings.Cut(head, ":")

	if fork && !strings.EqualFold(owner, strings.Split(repo, "/")[1]) || fields["head_repo"] != nil {
		return refuse("a pull request has to come from a branch in the same repo")
	}

	return nil
}

// pathParts splits a path and refuses anything GitHub might read differently.
func pathParts(u *url.URL) ([]string, error) {
	escaped := strings.TrimPrefix(u.EscapedPath(), "/")
	if escaped == "" {
		return []string{""}, nil
	}

	var parts []string

	for i, s := range strings.Split(escaped, "/") {
		decoded, err := url.PathUnescape(s)
		if err != nil || strings.ContainsAny(decoded, "%\\") || strings.ContainsFunc(decoded, unicode.IsControl) {
			return nil, refuse("the path could not be read")
		}

		// A branch name can hold an escaped slash. The repo and the kind of
		// call before it cannot, or GitHub might read another repo.
		names := strings.Split(decoded, "/")
		if i < 4 && len(names) > 1 {
			return nil, refuse("the path could not be read")
		}

		for _, name := range names {
			if name == "" || name == "." || name == ".." {
				return nil, refuse("the path could not be read")
			}
		}

		parts = append(parts, names...)
	}

	return parts, nil
}

// shown is a method and path cut to a length fit for a message.
func shown(method, path string) string {
	if len(path) > 200 {
		path = path[:200] + "…"
	}

	return method + " " + path
}

func decodeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one value")
	}

	return v, nil
}

// anyText reports whether test holds for any string in a JSON value.
func anyText(v any, test func(string) bool) bool {
	switch x := v.(type) {
	case string:
		return test(x)
	case []any:
		return slices.ContainsFunc(x, func(e any) bool { return anyText(e, test) })
	case map[string]any:
		for _, e := range x {
			if anyText(e, test) {
				return true
			}
		}
	}

	return false
}
