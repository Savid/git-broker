package policy

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	// A server, then a path of any depth: GitLab nests its groups.
	repoName = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+){2,}$`)
	// Git's own rules are looser. This keeps out patterns, spaces and control
	// characters.
	branchName = regexp.MustCompile(`^[\w#+=@%,-][\w#+=@%,./-]*$`)
)

// ValidRepo reports whether s names one repo on one server.
func ValidRepo(s string) bool {
	return repoName.MatchString(s) &&
		!slices.ContainsFunc(strings.Split(s, "/"), func(part string) bool { return part == "." || part == ".." })
}

// ValidBranch reports whether s can name one branch.
func ValidBranch(s string) bool {
	return branchName.MatchString(s) && !strings.HasSuffix(s, "/") && !strings.Contains(s, "..") && !strings.Contains(s, "//")
}

// Validate reports the first entry of s that would not do what it seems to.
func (s Scope) Validate() error {
	for _, r := range s.Repos {
		name := r
		if owner, ok := strings.CutSuffix(r, "/*"); ok {
			name = owner + "/any"
		}

		if !ValidRepo(name) {
			return fmt.Errorf("repo %q: want server/owner/name or server/owner/*, in lower case, such as github.com/savid/a", r)
		}
	}

	for _, a := range s.Can {
		if !slices.Contains(Actions, a) {
			return fmt.Errorf("action %q: want one of %s", a, strings.Join(names(Actions), ", "))
		}
	}

	for _, b := range s.Branches {
		if name := strings.TrimPrefix(b, "!"); name != "*" && !ValidBranch(strings.TrimSuffix(name, "/*")) {
			return fmt.Errorf("branch %q: want a name, a prefix such as agent/*, or *, with ! in front to exclude it", b)
		}
	}

	return nil
}

// Validate reports a grant that is malformed or could never apply.
func (g Grant) Validate() error {
	if err := g.Scope.Validate(); err != nil {
		return err
	}

	if len(g.Can) == 0 {
		return errors.New("a grant needs at least one action in can")
	}

	if len(g.Repos) == 0 && !slices.Equal(g.Can, []Action{Sign}) {
		return errors.New("a grant for anything but signing needs repos")
	}

	if slices.ContainsFunc(g.Can, Action.onBranch) != (len(g.Branches) > 0) {
		return errors.New("push and merge need branches, and no other action takes them")
	}

	return nil
}
