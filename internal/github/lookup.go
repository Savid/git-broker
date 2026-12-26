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
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/vektah/gqlparser/v2/ast"
)

// object is what a node ID refers to.
type object struct {
	Kind string
	Repo string // the name grants use, or empty
	// The rest is for pull requests.
	HeadRepo, Number, Title, Base, Head string
}

func (o object) String() string {
	return fmt.Sprintf("#%s %q into %s at %.7s", o.Number, o.Title, o.Base, o.Head)
}

// lookupQuery asks for the repo of every kind of object that has one and that
// a query may read. Another kind comes back with no repo and is refused.
var lookupQuery = sync.OnceValue(func() string {
	var q strings.Builder

	q.WriteString(`query($id: ID!) { node(id: $id) { __typename ... on Repository { nameWithOwner }` +
		` ... on PullRequest { number title baseRefName headRefOid headRepository { nameWithOwner } }`)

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

// lookup asks GitHub which repo a node belongs to. The answer is not kept: an
// issue can move to another repo.
func (c *Client) lookup(ctx context.Context, id string) (object, error) {
	tokens, err := c.tokens()
	if err != nil {
		return object{}, err
	}

	body, err := json.Marshal(request{Query: lookupQuery(), Variables: map[string]any{"id": id}})
	if err != nil {
		return object{}, err
	}

	for _, token := range tokens {
		var out struct {
			Data struct {
				Node map[string]json.RawMessage `json:"node"`
			} `json:"data"`
		}

		// Another owner's token may still know it.
		if callErr := c.call(ctx, http.MethodPost, "/graphql", token, body, &out); callErr != nil {
			err = callErr
		} else if out.Data.Node != nil {
			return c.readObject(out.Data.Node)
		}
	}

	if err != nil {
		return object{}, err
	}

	return object{}, refuse("GitHub does not know that ID")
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
	read("title", &obj.Title)
	read("baseRefName", &obj.Base)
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

	err := c.call(ctx, http.MethodGet, "/repos/"+strings.TrimPrefix(repo, c.Server+"/"), token, nil, &out)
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

// MergeFiles returns what merging exactly m.Head would change.
func (c *Client) MergeFiles(ctx context.Context, m Merge, token string) ([]ChangedFile, error) {
	path := "/repos/" + strings.TrimPrefix(m.Repo, c.Server+"/")

	var pull struct {
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
	}

	if err := c.call(ctx, http.MethodGet, path+"/pulls/"+m.Number, token, nil, &pull); err != nil {
		return nil, err
	}

	var out struct {
		Files []ChangedFile `json:"files"`
	}

	err := c.call(ctx, http.MethodGet, path+"/compare/"+pull.Base.SHA+"..."+m.Head, token, nil, &out)

	return out.Files, err
}

var errNotFound = errors.New("asking GitHub: not found")

func (c *Client) call(ctx context.Context, method, path, token string, body []byte, into any) error {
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

	if res.StatusCode == http.StatusNotFound {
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
