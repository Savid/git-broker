package github

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/vektah/gqlparser/v2/ast"
)

// testdata/open.txt lists everything git-broker lets through: each write with
// the action it takes, and each GraphQL field that can be read. A change
// to the lists, or a new schema, shows here what it opens. To accept it, run
// the test with UPDATE=1 and read the difference.
func TestWhatIsOpen(t *testing.T) {
	t.Parallel()

	out := whatIsOpen()
	got := strings.Join(out, "\n") + "\n"

	if os.Getenv("UPDATE") != "" {
		if err := os.WriteFile("testdata/open.txt", []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	want, err := os.ReadFile("testdata/open.txt")
	if err != nil {
		t.Fatal(err)
	}

	before := strings.Split(string(want), "\n")
	for _, line := range out {
		if !slices.Contains(before, line) {
			t.Errorf("newly open: %s", line)
		}
	}

	if !t.Failed() && got != string(want) {
		t.Error("testdata/open.txt lists something that is closed now: run with UPDATE=1")
	}
}

func whatIsOpen() []string {
	var out []string

	for action, names := range mutations {
		for _, name := range names {
			out = append(out, fmt.Sprintf("mutation %s: %s", name, action))
		}
	}

	for _, w := range restWrites {
		for _, path := range w.paths {
			out = append(out, fmt.Sprintf("write %s: %s", path, w.action))
		}
	}

	for _, path := range restReads {
		out = append(out, "read "+path.String())
	}

	out = slices.Concat(out,
		openFields(inRepo, slices.Collect(maps.Keys(sameRepo))), openFields(person, people),
		openFields(linked, []string{"Repository", "Issue", "PullRequest"}))
	slices.Sort(out)

	return out
}

// openFields lists the fields of some types that can be read in an area, and
// the area they lead to if it is another.
func openFields(in area, types []string) []string {
	where := map[area]string{inRepo: "", person: " (who it is)", linked: " (which it is)"}

	var out []string

	for _, name := range types {
		for _, f := range schema.Types[name].Fields {
			if next, ok := step(&ast.Field{Name: f.Name, Definition: f, ObjectDefinition: schema.Types[name]}, in); ok {
				out = append(out, "field"+where[in]+" "+name+"."+f.Name+where[next])
			}
		}
	}

	return out
}
