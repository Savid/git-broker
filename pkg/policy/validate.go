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
	return repoName.MatchString(s) && !strings.HasSuffix(s, ".git") &&
		!slices.ContainsFunc(strings.Split(s, "/"), func(part string) bool { return part == "." || part == ".." })
}

// ValidBranch reports whether s can name one branch.
func ValidBranch(s string) bool {
	return len(s) <= 255 && branchName.MatchString(s) && !strings.HasSuffix(s, "/") && !strings.Contains(s, "..") && !strings.Contains(s, "//")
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
		name := strings.TrimPrefix(b, "!")
		if name != "*" && !ValidBranch(strings.TrimSuffix(name, "/*")) || strings.HasPrefix(name, "refs/") {
			return fmt.Errorf("branch %q: want a name, a prefix such as agent/*, or *, with ! in front to exclude it", b)
		}
	}

	if len(s.Branches) > 0 && !slices.ContainsFunc(s.Branches, func(b string) bool { return b[0] != '!' }) {
		return errors.New("branches only exclude, so nothing is left: add * in front")
	}

	return nil
}

// Overridden returns an action that a grant with ask would never ask for,
// because another grant gives it without asking.
func Overridden(grants []Grant) error {
	for i, ask := range grants {
		for j, g := range grants {
			if !ask.Ask || g.Ask || g.PublicOnly {
				continue
			}

			if k := slices.IndexFunc(ask.Can, func(a Action) bool { return g.includes(a, ask) }); k >= 0 {
				return fmt.Errorf("grant %d would never ask for %s, because grant %d allows it without asking. "+
					"Take it out of one of them: to keep a branch out of grant %d, add it there with ! in front", i+1, ask.Can[k], j+1, j+1)
			}
		}
	}

	return nil
}

// includes reports whether g covers an action everywhere that one of the
// other grant's repos and branches allows it.
func (g Grant) includes(a Action, other Grant) bool {
	return slices.Contains(g.Can, a) &&
		(a == Sign || slices.ContainsFunc(other.Repos, g.repo)) &&
		(!a.onBranch() || slices.ContainsFunc(other.Branches, func(b string) bool { return b[0] != '!' && g.includesBranch(b) }))
}

// includesBranch reports whether every branch that pattern matches is in the
// scope.
func (s Scope) includesBranch(pattern string) bool {
	in := false

	for _, b := range s.Branches {
		name, not := strings.CutPrefix(b, "!")
		if not && (matchesBranch(name, pattern) || matchesBranch(pattern, name)) {
			return false
		}

		in = in || !not && matchesBranch(name, pattern)
	}

	return in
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
