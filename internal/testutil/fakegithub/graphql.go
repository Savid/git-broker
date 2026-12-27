package fakegithub

import (
	"encoding/json"
	"maps"
	"strconv"
	"strings"

	"github.com/vektah/gqlparser/v2/ast"
)

// object is a GraphQL object by field name. A field can be a function of its
// arguments. The field "" answers for every field that is not there.
type object map[string]any

type field func(args map[string]any) any

type executor struct {
	s      *Server
	doc    *ast.QueryDocument
	vars   map[string]any
	owners []string
	host   string
	errors []any
}

// pick answers a selection. Fields the fake does not know are null.
func (x *executor) pick(from object, set ast.SelectionSet) map[string]any {
	out := map[string]any{}

	for _, s := range set {
		switch f := s.(type) {
		case *ast.InlineFragment:
			if x.is(from, f.TypeCondition) {
				maps.Copy(out, x.pick(from, f.SelectionSet))
			}
		case *ast.FragmentSpread:
			if def := x.doc.Fragments.ForName(f.Name); x.is(from, def.TypeCondition) {
				maps.Copy(out, x.pick(from, def.SelectionSet))
			}
		case *ast.Field:
			out[f.Alias] = x.shape(x.value(from, f), f.SelectionSet)
		}
	}

	return out
}

func (x *executor) value(from object, f *ast.Field) any {
	args := map[string]any{}
	for _, a := range f.Arguments {
		args[a.Name], _ = a.Value.Value(x.vars)
	}

	v, ok := from[f.Name]
	if rest, has := from[""].(func(string, map[string]any) any); !ok && has {
		v = rest(f.Name, args)
	}

	if fn, isField := v.(field); isField {
		return fn(args)
	}

	return v
}

func (x *executor) shape(v any, set ast.SelectionSet) any {
	switch t := v.(type) {
	case object:
		if t == nil {
			return nil
		}

		return x.pick(t, set)
	case []object:
		out := []any{}
		for _, e := range t {
			out = append(out, x.shape(e, set))
		}

		return out
	}

	return v
}

func (x *executor) is(o object, condition string) bool {
	return condition == "" || condition == o["__typename"] || condition == "Node" || condition == "Comment"
}

func (x *executor) root(name string, args map[string]any) any {
	switch name {
	case "viewer":
		return person("User", "savid")
	case "repository":
		owner, _ := args["owner"].(string)
		repoName, _ := args["name"].(string)

		if r := x.s.find(owner+"/"+repoName, x.owners); r != nil {
			return x.repo(r)
		}

		x.fail("Could not resolve to a Repository with the name '" + owner + "/" + repoName + "'.")

		return nil
	case "node":
		id, _ := args["id"].(string)

		return x.node(id)
	case "nodes":
		ids, _ := args["ids"].([]any)
		out := []object{}

		for _, v := range ids {
			id, _ := v.(string)
			out = append(out, x.node(id))
		}

		return out
	case "__type":
		// What gh asks about. The answers match github.com.
		return object{"fields": []object{
			{"name": "isInMergeQueue"},
			{"name": "isMergeQueueEnabled"},
			{"name": "stateReason"},
			{"name": "pullRequestTemplates"},
			{"name": "checkRunCount"},
			{"name": "checkRunCountsByState"},
			{"name": "event"},
			{"name": "assignedActors"},
		}}
	}

	if in, ok := args["input"].(map[string]any); ok {
		return x.mutate(name, in)
	}

	return nil
}

func (x *executor) fail(message string) {
	x.errors = append(x.errors, map[string]any{"message": message, "type": "NOT_FOUND"})
}

func person(kind, login string) object {
	prefix := map[string]string{"User": "U_", "Bot": "BOT_"}[kind]

	return object{"__typename": kind, "id": prefix + login, "login": login, "name": login}
}

func page(nodes ...object) object {
	return object{"nodes": nodes, "totalCount": len(nodes), "pageInfo": object{"hasNextPage": false, "endCursor": ""}}
}

// node answers for IDs such as PR_savid/a_1, I_savid/a_1, R_savid/a and
// U_savid.
func (x *executor) node(id string) object {
	kind, rest, _ := strings.Cut(id, "_")

	switch kind {
	case "U":
		return person("User", rest)
	case "BOT":
		return person("Bot", rest)
	case "P":
		return object{"__typename": "ProjectV2", "id": id}
	}

	full, number, _ := strings.Cut(rest, "_")

	r := x.s.find(full, x.owners)
	if r == nil {
		x.fail("Could not resolve to a node with the global id of '" + id + "'")

		return nil
	}

	switch kind {
	case "R":
		return x.repo(r)
	case "I":
		return x.issue(r, number)
	case "PRR": // a review of a pull request
		if p := r.pull(number); p != nil {
			return object{"__typename": "PullRequestReview", "id": id, "repository": x.link(full), "pullRequest": x.pull(r, p)}
		}
	case "PR":
		if p := r.pull(number); p != nil {
			return x.pull(r, p)
		}
	}

	return nil
}

func (x *executor) repo(r *repo) object {
	full := r.owner + "/" + r.name

	return object{
		"__typename": "Repository", "id": "R_" + full, "name": r.name, "nameWithOwner": full, "owner": person("User", r.owner),
		"url": "https://github.com/" + full, "sshUrl": "git@github.com:" + full + ".git", "description": "", "isPrivate": r.private,
		"hasIssuesEnabled": true, "hasWikiEnabled": false, "viewerPermission": "ADMIN", "defaultBranchRef": object{"name": "main"},
		"mergeCommitAllowed": true, "rebaseMergeAllowed": true, "squashMergeAllowed": true, "deleteBranchOnMerge": false,
		"tempCloneToken": TempCloneToken, "pullRequestTemplates": []object{}, "issueTemplates": []object{}, "labels": page(), "milestones": page(),
		"pullRequest": field(func(args map[string]any) any {
			if p := r.pull(jsonNumber(args["number"])); p != nil {
				return x.pull(r, p)
			}

			return nil
		}),
		"pullRequests": field(func(args map[string]any) any {
			nodes := []object{}

			for _, p := range r.pulls {
				if head, ok := args["headRefName"].(string); p.state == "OPEN" && (!ok || head == p.head) {
					nodes = append(nodes, x.pull(r, p))
				}
			}

			return page(nodes...)
		}),
		"issues":             page(x.issue(r, "1")),
		"issue":              field(func(args map[string]any) any { return x.issue(r, jsonNumber(args["number"])) }),
		"issueOrPullRequest": field(func(args map[string]any) any { return x.issue(r, jsonNumber(args["number"])) }),
	}
}

func jsonNumber(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}

	return string(b)
}

func (x *executor) issue(r *repo, number string) object {
	full := r.owner + "/" + r.name
	n, _ := strconv.Atoi(number)
	secret := object{
		"id": "I_" + r.owner + "/b_1", "number": 1, "title": "SECRETTITLE", "url": "https://github.com/" + r.owner + "/b/issues/1", "state": "OPEN",
		"repository": object{"nameWithOwner": r.owner + "/b"},
	}

	return object{
		"__typename": "Issue", "id": "I_" + full + "_" + number, "number": n, "title": "An issue", "body": "Text", "state": "OPEN",
		"url": "https://github.com/" + full + "/issues/" + number, "author": person("User", "savid"), "createdAt": "2026-01-01T00:00:00Z",
		"updatedAt": "2026-01-01T00:00:00Z",
		"comments":  page(), "labels": page(), "assignees": page(), "assignedActors": page(), "reactionGroups": []object{}, "repository": x.link(full),
		"parent": secret, "subIssues": page(), "blockedBy": page(), "blocking": page(),
	}
}

func (x *executor) link(full string) object {
	owner, name, _ := strings.Cut(full, "/")

	return object{"__typename": "Repository", "nameWithOwner": full, "name": name, "id": "R_" + full, "owner": person("User", owner)}
}

func (x *executor) pull(r *repo, p *pull) object {
	full := r.owner + "/" + r.name

	from := full
	if p.forkOf != "" {
		from = p.forkOf
	}

	number := strconv.Itoa(p.number)
	headOwner, _, _ := strings.Cut(from, "/")

	return object{
		"__typename": "PullRequest", "id": "PR_" + full + "_" + number, "number": p.number, "title": p.title, "body": p.body, "state": p.state,
		"url": "https://github.com/" + full + "/pull/" + number, "author": person("User", "savid"), "createdAt": "2026-01-01T00:00:00Z",
		"baseRefName": p.base, "headRefName": p.head, "headRefOid": x.s.Head(from, p.head), "baseRefOid": x.s.Head(full, p.base),
		"headRepository": x.link(from), "headRepositoryOwner": person("User", headOwner), "isCrossRepository": from != full,
		"isDraft": false, "mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "isInMergeQueue": false, "isMergeQueueEnabled": false,
		"maintainerCanModify": false, "additions": 1, "deletions": 0, "repository": x.link(full),
		"baseRef":  object{"name": p.base, "branchProtectionRule": object(nil)},
		"comments": page(), "labels": page(), "assignees": page(), "assignedActors": page(), "reactionGroups": []object{}, "reviews": page(), "latestReviews": page(),
		"reviewRequests": page(), "files": page(), "closingIssuesReferences": page(),
		"commits": object{"totalCount": 1, "nodes": []object{{"commit": object{"oid": x.s.Head(from, p.head), "authors": page(), "statusCheckRollup": object(nil)}}}},
	}
}

func (x *executor) mutate(name string, in map[string]any) any {
	x.s.writes = append(x.s.writes, name)

	text := func(key string) string {
		v, _ := in[key].(string)

		return v
	}

	switch name {
	case "updatePullRequest":
		full, number, _ := strings.Cut(strings.TrimPrefix(text("pullRequestId"), "PR_"), "_")

		if r := x.s.find(full, x.owners); r != nil && text("baseRefName") != "" {
			r.pull(number).base = text("baseRefName")
		}
	case "createPullRequest":
		r := x.s.find(strings.TrimPrefix(text("repositoryId"), "R_"), x.owners)
		if r == nil {
			return nil
		}

		p := &pull{number: len(r.pulls) + 1, title: text("title"), body: text("body"), head: text("headRefName"), base: text("baseRefName"), state: "OPEN"}
		r.pulls = append(r.pulls, p)

		return object{"pullRequest": x.pull(r, p)}
	case "mergePullRequest":
		full, number, _ := strings.Cut(strings.TrimPrefix(text("pullRequestId"), "PR_"), "_")

		r := x.s.find(full, x.owners)
		if r == nil {
			return nil
		}

		if err := x.s.merge(r, r.pull(number), text("expectedHeadOid")); err != nil {
			x.fail(err.Error())

			return nil
		}

		return object{"clientMutationId": nil}
	case "addComment":
		subject := x.node(text("subjectId"))
		if subject == nil {
			return nil
		}

		url, _ := subject["url"].(string)

		return object{"commentEdge": object{"node": object{"url": url + "#issuecomment-1"}}}
	}

	return object{"clientMutationId": nil}
}
