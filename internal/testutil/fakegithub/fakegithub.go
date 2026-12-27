// Package fakegithub is a small GitHub for tests and the demo. It serves real
// git repos over smart HTTP, and enough of the REST and GraphQL APIs for gh.
// Like the real one, its token reaches every repo of an owner: whatever keeps
// an agent out has to be git-broker.
package fakegithub

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi" //nolint:gosec // for tests, on a current Go
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// TempCloneToken is the credential GitHub puts into its description of a repo.
// It must never reach a client of git-broker.
const TempCloneToken = "TEMPCLONETOKEN"

// Request is one request the fake received.
type Request struct {
	Method, Path string
	Authorized   bool
	// Body is what an API write sent.
	Body   string
	Header http.Header
}

// Server is the fake. Its zero value is not usable: call New.
type Server struct {
	dir    string
	tokens map[string]string // by owner
	git    string

	mu       sync.Mutex
	repos    map[string]*repo
	requests []Request
	writes   []string
}

type repo struct {
	owner, name string
	private     bool
	pulls       []*pull
}

type pull struct {
	number                  int
	title, body, head, base string
	state                   string
	forkOf                  string // the head's repo, if it is another
}

// New returns a fake that keeps its repos in dir. tokens are the real tokens
// it accepts, by owner.
func New(dir string, tokens map[string]string) (*Server, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("git: %w", err)
	}

	return &Server{dir: dir, tokens: tokens, git: git, repos: map[string]*repo{}}, nil
}

// AddRepo creates a repo with one commit on main.
func (s *Server) AddRepo(full string, private bool) error {
	owner, name, _ := strings.Cut(full, "/")
	path := s.path(full)

	for _, args := range [][]string{
		{"init", "-q", "--bare", "-b", "main", path},
		{"-C", path, "config", "http.receivepack", "true"},
		{"-C", path, "config", "receive.advertisePushOptions", "true"}, // as GitHub does
		{"-C", path, "config", "uploadpack.allowAnySHA1InWant", "true"},
	} {
		if _, err := s.run(nil, args...); err != nil {
			return err
		}
	}

	blob, err := s.run(strings.NewReader("# "+name+"\n"), "-C", path, "hash-object", "-w", "--stdin")
	if err != nil {
		return err
	}

	tree, err := s.run(strings.NewReader("100644 blob "+blob+"\tREADME.md\n"), "-C", path, "mktree")
	if err != nil {
		return err
	}

	commit, err := s.run(nil, "-C", path, "commit-tree", "-m", "First commit", tree)
	if err != nil {
		return err
	}

	if _, err = s.run(nil, "-C", path, "update-ref", "refs/heads/main", commit); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.repos[strings.ToLower(full)] = &repo{owner: owner, name: name, private: private}

	return nil
}

// AddPull opens a pull request from head, which may be in forkOf.
func (s *Server) AddPull(full, title, head, forkOf string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	r := s.repos[strings.ToLower(full)]
	p := &pull{number: len(r.pulls) + 1, title: title, head: head, base: "main", state: "OPEN", forkOf: forkOf}
	r.pulls = append(r.pulls, p)

	return p.number
}

// Commit adds an empty commit to a branch, as someone else would, and returns
// it.
func (s *Server) Commit(full, branch, message string) (string, error) {
	path := s.path(full)

	parent := s.Head(full, branch)
	if parent == "" {
		parent = s.Head(full, "main")
	}

	commit, err := s.run(nil, "-C", path, "commit-tree", "-p", parent, "-m", message, parent+"^{tree}")
	if err != nil {
		return "", err
	}

	_, err = s.run(nil, "-C", path, "update-ref", "refs/heads/"+branch, commit)

	return commit, err
}

// Head returns a branch's newest commit, or "".
func (s *Server) Head(full, branch string) string {
	out, err := s.run(nil, "-C", s.path(full), "rev-parse", "-q", "--verify", "refs/heads/"+branch)
	if err != nil {
		return ""
	}

	return out
}

// Git runs git in a repo.
func (s *Server) Git(full string, args ...string) (string, error) {
	return s.run(nil, append([]string{"-C", s.path(full)}, args...)...)
}

// Retarget points a pull request at another branch, as its author can.
func (s *Server) Retarget(full string, number int, base string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.repos[strings.ToLower(full)].pulls[number-1].base = base
}

// MakePrivate changes a repo's visibility.
func (s *Server) MakePrivate(full string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.repos[strings.ToLower(full)].private = true
}

// Requests returns everything received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.requests)
}

// Writes returns the API writes that were carried out, such as
// "mergePullRequest" or "PUT /repos/savid/a/contents/f".
func (s *Server) Writes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.writes)
}

func (s *Server) path(full string) string {
	return filepath.Join(s.dir, strings.ToLower(full)+".git")
}

func (s *Server) run(in io.Reader, args ...string) (string, error) {
	cmd := exec.Command(s.git, args...) //nolint:gosec,noctx // a test tool, on its own repos
	cmd.Stdin = in
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=GitHub", "GIT_AUTHOR_EMAIL=noreply@github.com",
		"GIT_COMMITTER_NAME=GitHub", "GIT_COMMITTER_EMAIL=noreply@github.com")

	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}

	return strings.TrimSpace(string(out)), nil
}

var gitPath = regexp.MustCompile(`^/([^/]+)/([^/]+?)(\.git)?(/info/refs|/git-upload-pack|/git-receive-pack)$`)

// ServeHTTP answers as github.com, api.github.com and uploads.github.com.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.URL.Path = strings.TrimPrefix(r.URL.Path, "/_uploads")

	if m := gitPath.FindStringSubmatch(r.URL.Path); m != nil {
		s.serveGit(w, r, m[1], m[1]+"/"+m[2], m[4])

		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	owners := s.owners(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	s.record(r, len(owners) > 0, string(body))

	if len(owners) == 0 {
		reply(w, http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})

		return
	}

	w.Header().Set("X-Oauth-Scopes", "repo")

	if r.URL.Path == "/graphql" {
		s.serveGraphQL(w, r, body, owners)

		return
	}

	s.serveREST(w, r, body, owners)
}

func (s *Server) owners(token string) []string {
	var out []string

	for owner, t := range s.tokens {
		if t == token {
			out = append(out, owner)
		}
	}

	return out
}

func (s *Server) record(r *http.Request, ok bool, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.requests = append(s.requests, Request{Method: r.Method, Path: r.URL.RequestURI(), Authorized: ok, Body: body, Header: r.Header.Clone()})
}

func (s *Server) serveGit(w http.ResponseWriter, r *http.Request, owner, full, tail string) {
	user, token, _ := r.BasicAuth()
	ok := user == "x-access-token" && slices.Contains(s.owners(token), owner)
	s.record(r, ok, "")

	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
		http.Error(w, "Bad credentials", http.StatusUnauthorized)

		return
	}

	// An upload that breaks off changes nothing.
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}

	r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
	r.URL.Path = "/" + strings.ToLower(full) + ".git" + tail

	(&cgi.Handler{
		Path: s.git, Args: []string{"-c", "safe.directory=*", "http-backend"}, Dir: s.dir,
		Env: []string{
			"GIT_PROJECT_ROOT=" + s.dir, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=" + owner,
			"GIT_PROTOCOL=" + r.Header.Get("Git-Protocol"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		},
	}).ServeHTTP(w, r)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) //nolint:errchkjson // maps of plain values
}

func (s *Server) find(full string, owners []string) *repo {
	r := s.repos[strings.ToLower(full)]
	if r == nil || !slices.Contains(owners, r.owner) && r.private {
		return nil
	}

	return r
}

func (s *Server) serveREST(w http.ResponseWriter, r *http.Request, body []byte, owners []string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch r.URL.Path {
	case "/", "/meta", "/rate_limit":
		reply(w, http.StatusOK, map[string]any{})

		return
	case "/user":
		reply(w, http.StatusOK, map[string]any{"login": "savid"})

		return
	}

	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/repos/"), "/", 3)

	var found *repo
	if len(parts) > 1 {
		found = s.find(parts[0]+"/"+parts[1], owners)
	}

	if found == nil {
		reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	tail := strings.Join(parts[2:], "/")
	api := "http://" + r.Host

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.writes = append(s.writes, r.Method+" "+r.URL.Path)
		s.restWrite(w, r, found, tail, body)

		return
	}

	switch {
	case tail == "":
		visibility := "public"
		if found.private {
			visibility = "private"
		}

		reply(w, http.StatusOK, map[string]any{
			"id": 1, "full_name": found.owner + "/" + found.name, "visibility": visibility, "private": found.private,
			"default_branch": "main", "temp_clone_token": TempCloneToken, "url": api + r.URL.Path,
		})
	case tail == "issues" && r.URL.Query().Get("page") != "2":
		// GitHub names the repo by number in the address of the next page.
		w.Header().Set("Link", "<"+api+`/repositories/1/issues?page=2>; rel="next"`)
		reply(w, http.StatusOK, []any{map[string]any{"number": 1, "title": "first page"}})
	case tail == "issues":
		reply(w, http.StatusOK, []any{map[string]any{"number": 2, "title": "second page"}})
	case strings.HasPrefix(tail, "releases/"):
		reply(w, http.StatusOK, map[string]any{
			"id": 9, "tag_name": "v9", "url": api + r.URL.Path, "assets": []any{},
			"upload_url": api + "/_uploads" + r.URL.Path + "/assets{?name,label}",
		})
	case strings.HasPrefix(tail, "commits/heads/"), strings.HasPrefix(tail, "commits/tags/"):
		s.commit(w, found, strings.TrimPrefix(tail, "commits/"))
	case strings.HasPrefix(tail, "compare/"):
		s.compare(w, found, strings.TrimPrefix(tail, "compare/"))
	case strings.HasPrefix(tail, "pulls/"):
		p := found.pull(strings.TrimPrefix(tail, "pulls/"))
		if p == nil {
			reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

			return
		}

		full := found.owner + "/" + found.name
		reply(w, http.StatusOK, map[string]any{
			"number": p.number, "title": p.title,
			"base": map[string]any{"ref": p.base, "sha": s.Head(full, p.base)},
			"head": map[string]any{"ref": p.head, "sha": s.Head(full, p.head), "repo": map[string]any{"temp_clone_token": TempCloneToken}},
		})
	default:
		reply(w, http.StatusOK, map[string]any{"path": r.URL.Path})
	}
}

func (s *Server) commit(w http.ResponseWriter, r *repo, ref string) {
	sha, err := s.Git(r.owner+"/"+r.name, "rev-parse", "-q", "--verify", "refs/"+ref+"^{commit}")
	if err != nil {
		reply(w, http.StatusUnprocessableEntity, map[string]any{"message": "No commit found for SHA"})

		return
	}

	reply(w, http.StatusOK, map[string]any{"sha": sha})
}

func (r *repo) pull(number string) *pull {
	n, err := strconv.Atoi(number)
	if err != nil || n < 1 || n > len(r.pulls) {
		return nil
	}

	return r.pulls[n-1]
}

func (s *Server) compare(w http.ResponseWriter, r *repo, commits string) {
	base, head, _ := strings.Cut(commits, "...")

	out, err := s.Git(r.owner+"/"+r.name, "diff", "--numstat", base, head)
	if err != nil {
		reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})

		return
	}

	files := []any{}

	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		added, _ := strconv.Atoi(f[0])
		deleted, _ := strconv.Atoi(f[1])
		patch, _ := s.Git(r.owner+"/"+r.name, "diff", base, head, "--", f[2])
		files = append(files, map[string]any{"filename": f[2], "status": "modified", "additions": added, "deletions": deleted, "patch": patch})
	}

	reply(w, http.StatusOK, map[string]any{"files": files})
}

func (s *Server) restWrite(w http.ResponseWriter, r *http.Request, found *repo, tail string, body []byte) {
	var in struct {
		SHA string `json:"sha"`
	}

	_ = json.Unmarshal(body, &in)

	full := found.owner + "/" + found.name

	switch number, merge := strings.CutSuffix(strings.TrimPrefix(tail, "pulls/"), "/merge"); {
	case merge:
		if err := s.merge(found, found.pull(number), in.SHA); err != nil {
			reply(w, http.StatusConflict, map[string]any{"message": err.Error()})

			return
		}
	case r.Method == http.MethodDelete && strings.HasPrefix(tail, "git/refs/heads/"):
		if _, err := s.Git(full, "update-ref", "-d", strings.TrimPrefix(tail, "git/")); err != nil {
			reply(w, http.StatusUnprocessableEntity, map[string]any{"message": err.Error()})

			return
		}

		w.WriteHeader(http.StatusNoContent)

		return
	}

	reply(w, http.StatusOK, map[string]any{"path": r.URL.Path, "id": 1})
}

// merge merges a pull request, if its head is still the one named.
func (s *Server) merge(r *repo, p *pull, expected string) error {
	full := r.owner + "/" + r.name

	if p == nil {
		return errors.New("no such pull request")
	}

	head, base := s.Head(full, p.head), s.Head(full, p.base)
	if expected != "" && expected != head {
		return errors.New("Head branch was modified. Review and try the merge again.") //nolint:staticcheck // GitHub's words
	}

	tree, err := s.Git(full, "merge-tree", "--write-tree", base, head)
	if err != nil {
		return err
	}

	commit, err := s.Git(full, "commit-tree", "-p", base, "-p", head, "-m", fmt.Sprintf("Merge pull request #%d", p.number), tree)
	if err != nil {
		return err
	}

	if _, err = s.Git(full, "update-ref", "refs/heads/"+p.base, commit, base); err != nil {
		return err
	}

	p.state = "MERGED"

	return nil
}

func (s *Server) serveGraphQL(w http.ResponseWriter, r *http.Request, body []byte, owners []string) {
	var in struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&in); err != nil {
		reply(w, http.StatusBadRequest, map[string]any{"message": err.Error()})

		return
	}

	doc, err := parser.ParseQuery(&ast.Source{Input: in.Query})
	if err != nil {
		reply(w, http.StatusOK, map[string]any{"errors": []any{map[string]any{"message": err.Error()}}})

		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	x := &executor{s: s, doc: doc, vars: in.Variables, owners: owners, host: r.Host}
	out := map[string]any{"data": x.pick(object{"__typename": "Query", "": x.root}, doc.Operations[0].SelectionSet)}

	if len(x.errors) > 0 {
		out["errors"] = x.errors
	}

	reply(w, http.StatusOK, out)
}
