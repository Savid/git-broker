package github

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// testdata/open.txt lists everything git-broker lets through: each write with
// the action it takes, and each plain GraphQL field that can be read. A change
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

	for _, name := range slices.Sorted(maps.Keys(sameRepo)) {
		for _, f := range schema.Types[name].Fields {
			closed := strings.HasSuffix(f.Name, "HTML") || f.Type.Name() == "HTML" || slices.Contains(credentials[name], f.Name)
			if schema.Types[f.Type.Name()].IsLeafType() && !closed {
				out = append(out, "field "+name+"."+f.Name)
			}
		}
	}

	slices.Sort(out)

	return out
}
