package github

import (
	"slices"
	"strings"

	"github.com/vektah/gqlparser/v2/ast"
)

// A GraphQL query starts in one repo, but its fields can lead anywhere: from
// an issue to its author's other repos, or from a pull request to a private
// fork. So this file lists, for each type, the fields that lead to another
// object and stay in the same repo. Anything not listed is refused.

// area is what the walk may show at one point of a query.
type area int

const (
	inRepo area = iota // everything about the repo the query started in
	person             // who someone is, and nothing they own
	linked             // which repo, issue or pull request a link points to
)

// sameRepo lists the object fields that stay in the repo, by type. A type that
// is not here cannot be read at all. Plain values on these types are shown,
// apart from the ones in credentials.
var sameRepo = fields(map[string]string{
	"Repository": `defaultBranchRef ref refs object issue issues issueOrPullRequest pullRequest pullRequests
		label labels milestone milestones release releases latestRelease languages primaryLanguage licenseInfo
		codeOfConduct repositoryTopics issueTemplates pullRequestTemplates contactLinks fundingLinks
		issueType issueTypes branchProtectionRules commitComments`,
	"PullRequest": `autoMergeRequest baseRef comments commits files labels latestReviews latestOpinionatedReviews
		mergeCommit milestone potentialMergeCommit reactionGroups reviewRequests reviewThreads reviews
		statusCheckRollup viewerLatestReview`,
	"Issue":                    `comments labels milestone reactionGroups issueType subIssuesSummary`,
	"IssueComment":             `issue pullRequest reactionGroups`,
	"PullRequestReview":        `comments commit pullRequest reactionGroups`,
	"PullRequestReviewComment": `pullRequest pullRequestReview replyTo commit originalCommit reactionGroups`,
	"PullRequestReviewThread":  `comments pullRequest`,
	"PullRequestCommit":        `commit pullRequest`,
	"PullRequestChangedFile":   ``,
	"ReviewRequest":            `pullRequest`,
	"AutoMergeRequest":         `pullRequest`,
	"Commit":                   `checkSuites statusCheckRollup status tree file history parents comments`,
	"CommitComment":            `commit reactionGroups`,
	"Ref":                      `target branchProtectionRule compare`,
	"Comparison":               ``,
	"GitObject":                ``,
	"Tag":                      `target`,
	"Tree":                     `entries`,
	"TreeEntry":                `object language`,
	"Blob":                     ``,
	"BranchProtectionRule":     ``,
	"StatusCheckRollup":        `contexts commit`,
	"Status":                   `contexts commit`,
	"StatusContext":            `commit`,
	"CheckRun":                 `checkSuite annotations steps`,
	"CheckAnnotation":          ``,
	"CheckStep":                ``,
	"CheckSuite":               `workflowRun commit checkRuns`,
	"CheckRunStateCount":       ``,
	"StatusContextStateCount":  ``,
	"WorkflowRun":              `workflow checkSuite`,
	"Workflow":                 ``,
	"Release":                  `releaseAssets tag tagCommit reactionGroups`,
	"ReleaseAsset":             ``,
	"Label":                    ``,
	"Milestone":                ``,
	"IssueType":                ``,
	"SubIssuesSummary":         ``,
	"ReactionGroup":            ``,
	"Language":                 ``,
	"License":                  ``,
	"CodeOfConduct":            ``,
	"RepositoryTopic":          `topic`,
	"Topic":                    ``,
	"IssueTemplate":            `labels`,
	"PullRequestTemplate":      ``,
	"RepositoryContactLink":    ``,
	"FundingLink":              ``,
	"Node":                     ``,
	"Comment":                  ``,
	"Closable":                 ``,
	"Lockable":                 ``,
	"Labelable":                ``,
	"Assignable":               ``,
	"Minimizable":              ``,
})

// links lead to a repo, issue or pull request that may be elsewhere. That
// includes the way back up: a commit's repository can be a private fork.
var links = fields(map[string]string{
	"Repository": `parent templateRepository`,
	// Not closingIssuesReferences: a client could link any issue there by
	// naming it in the pull request, and read what comes back.
	"PullRequest": `headRepository baseRepository`,
	"Issue":       `parent subIssues blockedBy blocking closedByPullRequestsReferences`,
})

// people are types that say who someone is.
var people = words(`Actor App Assignee Bot EnterpriseUserAccount GitActor Mannequin Organization RepositoryOwner
	RequestedReviewer Team User`)

var (
	personValues = words(`avatarUrl combinedSlug databaseId date email id isViewer login name resourcePath slug url`)
	personLinks  = words(`organization user`)
	linkValues   = words(`databaseId id isFork isPrivate login name nameWithOwner number state url visibility
		description sshUrl hasIssuesEnabled hasWikiEnabled viewerPermission`)
	linkLinks = words(`defaultBranchRef repository`)
	// credentials are values that work without git-broker, and the addresses
	// that the account's owner keeps private.
	credentials = fields(map[string]string{
		"Repository": `tempCloneToken viewerDefaultCommitEmail viewerPossibleCommitEmails`,
		"Commit":     `tarballUrl zipballUrl`,
	})
)

func words(s string) []string { return strings.Fields(s) }

func fields(in map[string]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[k] = strings.Fields(v)
	}

	return out
}

func isPage(typeName string) bool {
	return strings.HasSuffix(typeName, "Connection") || strings.HasSuffix(typeName, "Edge") || typeName == "PageInfo"
}

// listed returns the type a page of results is made of, or the type itself.
func listed(name string) string {
	for range 3 {
		def := schema.Types[name]
		if def == nil || !isPage(name) {
			break
		}

		f := def.Fields.ForName("nodes")
		if f == nil {
			f = def.Fields.ForName("node")
		}

		if f == nil {
			break
		}

		name = f.Type.Name()
	}

	return name
}

type walker struct {
	vars map[string]any
	seen map[visit]bool
	ids  *idList // every ID in the arguments of a field
}

// visit is a fragment that has been checked in an area.
type visit struct {
	fragment string
	in       area
}

// check walks a selection and returns it without the titles of linked issues,
// which gh asks for but git-broker does not show.
func (w walker) check(set ast.SelectionSet, in area, fragment bool) (ast.SelectionSet, error) {
	out := make(ast.SelectionSet, 0, len(set))

	for _, s := range set {
		var err error

		switch x := s.(type) {
		case *ast.FragmentSpread:
			err = w.spread(x, in)
		case *ast.InlineFragment:
			x.SelectionSet, err = w.check(x.SelectionSet, in, fragment)
		case *ast.Field:
			if in == linked && x.Name == "title" && !fragment {
				continue
			}

			err = w.field(x, in, fragment)
		}

		if err != nil {
			return nil, err
		}

		out = append(out, s)
	}

	return out, nil
}

// spread checks a named fragment once for each area it is used in.
func (w walker) spread(f *ast.FragmentSpread, in area) error {
	key := visit{f.Name, in}
	if w.seen[key] {
		return nil
	}

	w.seen[key] = true
	_, err := w.check(f.Definition.SelectionSet, in, true)

	return err
}

func (w walker) field(f *ast.Field, in area, fragment bool) error {
	next, ok := step(f, in)
	if !ok {
		// gh carries on without a field when it sees these words.
		return refuse("Field '%s' doesn't exist on type '%s' through git-broker, because it can lead out of the repo", f.Name, f.ObjectDefinition.Name)
	}

	if f.Name == "compare" {
		// owner:branch names a fork.
		if with, _ := f.ArgumentMap(w.vars)["headRef"].(string); with == "" || strings.Contains(with, ":") {
			return refuse("a branch can only be compared with one in the same repo")
		}
	}

	args := f.ArgumentMap(w.vars)
	for _, a := range f.Definition.Arguments {
		w.ids.collect(a.Type, args[a.Name])
	}

	var err error

	f.SelectionSet, err = w.check(f.SelectionSet, next, fragment)

	return err
}

// rendered reports whether a field is text as GitHub shows it. That tells
// whether what it links to exists.
func rendered(f *ast.FieldDefinition) bool {
	return f.Type.Name() == "HTML" || strings.HasSuffix(f.Name, "HTML") || f.Name == "bodyText"
}

// step says whether a field may be read here, and what its own fields may show.
func step(f *ast.Field, in area) (area, bool) {
	from, to := f.ObjectDefinition.Name, listed(f.Definition.Type.Name())
	value := schema.Types[f.Definition.Type.Name()].IsLeafType()

	switch {
	case value && rendered(f.Definition):
		return in, false
	case f.Name == "__typename":
		return in, true
	case isPage(from) && (value || slices.Contains([]string{"nodes", "node", "edges", "pageInfo"}, f.Name)):
		return in, true
	case isPage(from) && in == inRepo && slices.Contains([]string{"checkRunCountsByState", "statusContextCountsByState"}, f.Name):
		return in, true
	case in == person:
		return in, value && slices.Contains(personValues, f.Name) || slices.Contains(personLinks, f.Name) && slices.Contains(people, to)
	case in == linked && value:
		return in, slices.Contains(linkValues, f.Name)
	case in == linked:
		if slices.Contains(people, to) {
			return person, f.Name == "owner"
		}

		return in, slices.Contains(linkLinks, f.Name)
	}

	payload := strings.HasSuffix(from, "Payload")
	allowed, known := sameRepo[from]

	switch {
	case !known && !payload:
		return in, false
	case value:
		return in, !slices.Contains(credentials[from], f.Name)
	case slices.Contains(people, to):
		return person, true
	case f.Name == "repository" && to == "Repository", slices.Contains(links[from], f.Name):
		return linked, true
	case payload:
		_, known = sameRepo[to]

		return in, known && to != "Repository"
	}

	return in, slices.Contains(allowed, f.Name)
}
