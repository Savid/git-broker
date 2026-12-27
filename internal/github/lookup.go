package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/vektah/gqlparser/v2/ast"

	"github.com/savid/git-broker/pkg/policy"
)

// object is what a node ID refers to.
type object struct {
	Kind string
	Repo string // the name grants use, or empty
	// The rest is for pull requests, and for reviews of one.
	HeadRepo, Number, Title, Base, HeadRef, Head string
}

func (o object) String() string {
	return fmt.Sprintf("#%s %q into %s at %.7s", o.Number, o.Title, o.Base, o.Head)
}

// lookupQuery asks for the repo of every kind of object that has one and that
// a query may read. Another kind comes back with no repo and is refused.
var lookupQuery = sync.OnceValue(func() string {
	const pull = `{ number title baseRefName headRefName headRefOid headRepository { nameWithOwner } }`

	var q strings.Builder

	q.WriteString(`query($ids: [ID!]!) { nodes(ids: $ids) { __typename ... on Repository { nameWithOwner }` +
		` ... on PullRequest ` + pull + ` ... on PullRequestReview { pullRequest ` + pull + ` }`)

	i := 0

	for _, name := range slices.Sorted(maps.Keys(sameRepo)) {
		def := schema.Types[name]
		f := def.Fields.ForName("repository")

		if def.Kind == ast.Object && slices.Contains(def.Interfaces, "Node") && f != nil && f.Type.Name() == "Repository" {
			i++
			fmt.Fprintf(&q, " ... on %s { r%d: repository { nameWithOwner } }", name, i)
		}
	}

	q.WriteString(" } }")

	return q.String()
})

// lookup asks GitHub which repos nodes belong to, all at once. One that GitHub
// does not know is left out. The answer is not kept: an issue can move to
// another repo.
func (c *Client) lookup(ctx context.Context, ids []string) (map[string]object, error) {
	tokens, err := c.tokens()
	if err != nil {
		return nil, err
	}

	found := map[string]object{}

	var failed error

	// Another owner's token may know what the first does not.
	for _, token := range tokens {
		left := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return found[id].Kind != "" })
		if len(left) == 0 {
			return found, nil
		}

		if err = c.lookupWith(ctx, token, left, found); err != nil {
			failed = err
		}
	}

	if len(found) < len(ids) && failed != nil {
		return nil, failed
	}

	return found, nil
}

func (c *Client) lookupWith(ctx context.Context, token string, ids []string, found map[string]object) error {
	body, err := json.Marshal(request{Query: lookupQuery(), Variables: map[string]any{"ids": ids}})
	if err != nil {
		return err
	}

	var out struct {
		Data struct {
			Nodes []map[string]json.RawMessage `json:"nodes"`
		} `json:"data"`
	}

	if err = c.call(ctx, http.MethodPost, "/graphql", token, body, &out); err != nil {
		return err
	}

	if len(out.Data.Nodes) != len(ids) {
		return errors.New("GitHub did not answer about every ID")
	}

	for i, node := range out.Data.Nodes {
		if node == nil {
			continue
		}

		if found[ids[i]], err = c.readObject(node); err != nil {
			return err
		}
	}

	return nil
}

func (c *Client) readObject(node map[string]json.RawMessage) (object, error) {
	var (
		obj  object
		full string
		num  int
		bad  error
	)

	read := func(key string, into any) {
		if raw, ok := node[key]; ok && bad == nil {
			bad = json.Unmarshal(raw, into)
		}
	}

	name := func(full string) string {
		owner, repo, _ := strings.Cut(full, "/")

		out, err := c.repo(owner, repo)
		if err != nil && bad == nil {
			bad = err
		}

		return out
	}

	read("__typename", &obj.Kind)

	var pull map[string]json.RawMessage

	read("pullRequest", &pull) // the one a review is for
	maps.Copy(node, pull)

	read("title", &obj.Title)
	read("baseRefName", &obj.Base)
	read("headRefName", &obj.HeadRef)
	read("headRefOid", &obj.Head)
	read("nameWithOwner", &full)

	if read("number", &num); num != 0 {
		obj.Number = strconv.Itoa(num)
	}

	for key := range node {
		if _, err := strconv.Atoi(strings.TrimPrefix(key, "r")); err != nil && key != "headRepository" {
			continue
		}

		var repo struct {
			NameWithOwner string `json:"nameWithOwner"`
		}

		if read(key, &repo); repo.NameWithOwner == "" {
			continue
		}

		if key == "headRepository" {
			obj.HeadRepo = name(repo.NameWithOwner)
		} else {
			full = repo.NameWithOwner
		}
	}

	if full != "" {
		obj.Repo = name(full)
	}

	if bad != nil {
		return object{}, fmt.Errorf("reading GitHub's answer: %w", bad)
	}

	return obj, nil
}

// Public reports whether anyone can read a repo.
func (c *Client) Public(ctx context.Context, repo, token string) (bool, error) {
	var out struct {
		Visibility string `json:"visibility"`
	}

	err := c.call(ctx, http.MethodGet, c.path(repo), token, nil, &out)
	if errors.Is(err, errNotFound) {
		return false, nil // the same answer as for a private one
	}

	return out.Visibility == "public", err
}

// ChangedFile is one file of a merge.
type ChangedFile struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Patch     string `json:"patch"`
}

// MergeFiles returns what merging exactly m.Head would change, and what GitHub
// left out of its answer.
func (c *Client) MergeFiles(ctx context.Context, m Merge, token string) (files []ChangedFile, missing string, err error) {
	path := c.path(m.Repo)

	var pull struct {
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
	}

	if err = c.call(ctx, http.MethodGet, path+"/pulls/"+m.Number, token, nil, &pull); err != nil {
		return nil, "", err
	}

	var out struct {
		Files []ChangedFile `json:"files"`
	}

	if err = c.call(ctx, http.MethodGet, path+"/compare/"+pull.Base.SHA+"..."+m.Head, token, nil, &out); err != nil {
		return nil, "", err
	}

	hidden := 0

	for _, f := range out.Files {
		if f.Patch == "" {
			hidden++
		}
	}

	if hidden > 0 {
		missing = fmt.Sprintf("the diff leaves out %d changed files that are large or not text", hidden)
	}

	if len(out.Files) >= maxCompared {
		missing = strings.TrimPrefix(missing+", and ", ", and ") + fmt.Sprintf("GitHub lists only the first %d changed files", maxCompared)
	}

	return out.Files, missing, nil
}

// maxCompared is how many files GitHub lists when it compares two commits.
const maxCompared = 300

// commit returns the commit that a branch, or else a tag, points to now.
func (c *Client) commit(ctx context.Context, repo, ref string) (string, error) {
	token, err := c.Token([]policy.Need{{Repo: repo}})
	if err != nil {
		return "", err
	}

	kinds := []string{"heads/", "tags/"}

	for _, kind := range []string{"heads/", "tags/"} {
		if name, ok := strings.CutPrefix(ref, "refs/"+kind); ok {
			ref, kinds = name, []string{kind}
		}
	}

	if !policy.ValidBranch(ref) {
		return "", refuse("that is not the name of a branch or a tag")
	}

	for _, kind := range kinds {
		var out struct {
			SHA string `json:"sha"`
		}

		err = c.call(ctx, http.MethodGet, c.path(repo)+"/commits/"+kind+(&url.URL{Path: ref}).EscapedPath(), token, nil, &out)
		if err == nil && objectID.MatchString(out.SHA) {
			return out.SHA, nil
		}

		if err != nil && !errors.Is(err, errNotFound) {
			return "", err
		}
	}

	return "", errNotFound
}

func (c *Client) path(repo string) string { return "/repos/" + strings.TrimPrefix(repo, c.Server+"/") }

var errNotFound = errors.New("asking GitHub: not found")

func (c *Client) call(ctx context.Context, method, path, token string, body []byte, into any) error {
	if c.API == nil {
		return errors.New(c.Server + " has no API to ask")
	}

	req, err := http.NewRequestWithContext(ctx, method, c.API.String()+path, bytes.NewReader(body))
	if err != nil {
		return err
	}

	req.Header.Set("Authorization", "Bearer "+token)

	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("asking GitHub: %w", err)
	}
	defer func() { _ = res.Body.Close() }()

	// GitHub answers 422 for a branch that does not exist.
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusUnprocessableEntity {
		return errNotFound
	}

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("asking GitHub: %s", res.Status)
	}

	if err = json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(into); err != nil {
		return fmt.Errorf("reading GitHub's answer: %w", err)
	}

	return nil
}
