package github

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/savid/git-broker/pkg/policy"
)

// Push is the list of branches at the front of an upload.
type Push struct {
	Updates []RefUpdate
	// SideBand says that the client shows messages while it waits.
	SideBand bool
	// refused is why it cannot be passed on, whatever its branches are.
	refused error
}

// SkipToPack reads past the front of an upload to its commits. ReadGit has
// refused every upload that holds anything between the two.
func SkipToPack(r io.Reader) error {
	_, err := readUpdates(r)

	return err
}

// RefUpdate moves one ref from one commit to another. Zeros mean none.
type RefUpdate struct {
	Old, New, Ref string
}

// Deletes reports whether the update removes the ref.
func (u RefUpdate) Deletes() bool { return strings.Trim(u.New, "0") == "" }

// Creates reports whether the ref did not exist.
func (u RefUpdate) Creates() bool { return strings.Trim(u.Old, "0") == "" }

var (
	gitPath  = regexp.MustCompile(`^/([^/]+)/([^/]+)/(info/refs|git-upload-pack|git-receive-pack)$`)
	objectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	tagName  = regexp.MustCompile(`^refs/tags/[^\s\x00-\x20\x7f~^:?*\[\\]{1,255}$`)
)

const (
	gitAdvert = "info/refs"
	gitUpload = "git-receive-pack"
	gitFetch  = "git-upload-pack"
	maxRefs   = 100 // in one push
)

// ReadGit reads a git smart-HTTP request. For a push it reads the branch names
// at the front of the upload and puts the bytes back.
func (c *Client) ReadGit(r *http.Request) (*Call, error) {
	m := gitPath.FindStringSubmatch(r.URL.EscapedPath())
	if m == nil {
		return nil, refuse("only git clone, fetch and push are served for %s", c.Server)
	}

	repo, err := c.repo(m[1], m[2])
	if err != nil {
		return nil, err
	}

	service, method := m[3], http.MethodPost

	if m[3] == gitAdvert {
		service, method = r.URL.Query().Get("service"), http.MethodGet
		r.URL.RawQuery = url.Values{"service": {service}}.Encode()
	} else {
		r.URL.RawQuery = ""
	}

	if r.Method != method || service != gitFetch && service != gitUpload {
		return nil, refuse("only git clone, fetch and push are served for %s", c.Server)
	}

	call := &Call{Needs: []policy.Need{{Action: policy.Read, Repo: repo}}}

	if service == gitFetch {
		return call, nil
	}

	if m[3] == gitAdvert {
		call.need(policy.Need{Action: policy.Push, Repo: repo})

		return call, nil
	}

	return call, call.readPush(r, repo)
}

func (c *Call) readPush(r *http.Request, repo string) error {
	if encoded(r) {
		return refuse("a compressed push cannot be checked")
	}

	var seen bytes.Buffer

	front := io.TeeReader(r.Body, &seen)

	push, err := readUpdates(front)
	if err != nil {
		return err
	}

	push.checkPack(front)

	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(&seen, r.Body), r.Body}
	c.Push = push

	// Git sends an empty push to test its login before a large upload.
	if len(push.Updates) == 0 {
		c.need(policy.Need{Action: policy.Push, Repo: repo})
	}

	for _, u := range push.Updates {
		n := policy.Need{Action: policy.Push, Repo: repo}

		if branch, ok := strings.CutPrefix(u.Ref, "refs/heads/"); ok && policy.ValidBranch(branch) {
			n.Ref = branch
			n.Detail = u.describe(branch)
		} else if tagName.MatchString(u.Ref) {
			n.Action = policy.Release
			n.Detail = u.describe("tag " + strings.TrimPrefix(u.Ref, "refs/tags/"))
		} else {
			return refuse("only branches and tags can be pushed")
		}

		c.need(n)
	}

	// Only now, so that the refusal names every branch.
	if push.refused != nil {
		return push.refused
	}

	c.seal(fmt.Sprint(push.Updates))

	return nil
}

// encoded reports whether the request says that its body is in another form,
// in any of its headers.
func encoded(r *http.Request) bool { return len(r.Header.Values("Content-Encoding")) > 0 }

// checkPack refuses an upload that goes on with anything but commits. The
// server could read there what nobody has checked.
func (p *Push) checkPack(r io.Reader) {
	start := make([]byte, 4)

	_, err := io.ReadFull(r, start)
	if errors.Is(err, io.EOF) { // it only deletes, or tests a login
		return
	}

	if p.refused == nil && (err != nil || len(p.Updates) == 0 || string(start) != "PACK") {
		p.refused = errUnreadable
	}
}

func (u RefUpdate) describe(name string) string {
	if u.Deletes() {
		return "delete " + name
	}

	return u.New[:7] + " to " + name
}

var errUnreadable = refuse("the push could not be read")

// readLine reads one pkt-line, or nil for a flush.
func readLine(r io.Reader) ([]byte, error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, errUnreadable
	}

	size, err := strconv.ParseUint(string(head), 16, 16)
	if err != nil || size > 0 && size < 5 {
		return nil, errUnreadable
	}

	if size == 0 {
		return nil, nil
	}

	line := make([]byte, size-4)
	if _, err = io.ReadFull(r, line); err != nil {
		return nil, errUnreadable
	}

	return line, nil
}

// capability is what a client can announce with a push: what git and other
// clients send, and what adds nothing to the upload.
var capability = regexp.MustCompile(`^(report-status|report-status-v2|side-band-64k|quiet|atomic|delete-refs|ofs-delta|(object-format|agent|session-id)=[!-~]+)$`)

var errOptions = refuse("push options are not passed on, because some servers change a repo's settings by them. Push without -o, and look for push.pushOption in your git config")

// announce reads the capabilities behind a branch.
func (p *Push) announce(caps string) {
	for c := range strings.SplitSeq(strings.TrimSuffix(caps, "\n"), " ") {
		switch {
		case c == "" || capability.MatchString(c):
			p.SideBand = p.SideBand || c == "side-band-64k"
		case strings.Contains(strings.ToLower(c), "push-options"):
			p.refused = errOptions
		case p.refused == nil:
			p.refused = refuse("the push announces something that git-broker does not know")
		}
	}
}

// readUpdates reads pkt-lines up to the first flush, the way git's own
// receive-pack does.
func readUpdates(r io.Reader) (*Push, error) {
	push := &Push{}

	for {
		line, err := readLine(r)
		if err != nil || line == nil {
			return push, err
		}

		command, caps, more := strings.Cut(string(line), "\x00")
		if !more {
			command = strings.TrimSuffix(command, "\n")
		}

		if id, ok := strings.CutPrefix(command, "shallow "); ok && !more && objectID.MatchString(id) {
			continue
		}

		f := strings.Split(command, " ")
		if len(f) != 3 || !objectID.MatchString(f[0]) || !objectID.MatchString(f[1]) || len(f[0]) != len(f[1]) {
			return nil, errUnreadable
		}

		if len(push.Updates) == maxRefs {
			return nil, refuse("one push can change up to %d branches and tags", maxRefs)
		}

		push.announce(caps)
		push.Updates = append(push.Updates, RefUpdate{Old: f[0], New: f[1], Ref: f[2]})
	}
}
