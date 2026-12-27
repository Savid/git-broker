// Package pins_test checks that a version that is written down in several places
// is the same in each.
package pins_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// goPins are the places that pin Go. A build with an older one still works, so
// nothing else fails when a bump misses one of them.
var goPins = map[string]*regexp.Regexp{
	"go.mod":          regexp.MustCompile(`(?m)^toolchain go(\S+)$`),
	".tool-versions":  regexp.MustCompile(`(?m)^golang (\S+)$`),
	"Dockerfile":      regexp.MustCompile(`(?m)^FROM .*\bgolang:([0-9.]+)`),
	"demo/Dockerfile": regexp.MustCompile(`(?m)^FROM .*\bgolang:([0-9.]+)`),
}

func TestGoPins(t *testing.T) {
	t.Parallel()

	want := pinned(t, "go.mod")

	for file := range goPins {
		if got := pinned(t, file); got != want {
			t.Errorf("%s pins Go %s, and go.mod's toolchain line %s: bump them together", file, got, want)
		}
	}
}

// pinned returns the version that a file pins. A file without exactly one fails
// the test: then its pattern looks in the wrong place.
func pinned(t *testing.T, file string) string {
	t.Helper()

	text, err := os.ReadFile(filepath.Join("..", "..", "..", filepath.FromSlash(file)))
	if err != nil {
		t.Fatal(err)
	}

	found := goPins[file].FindAllSubmatch(text, -1)
	if len(found) != 1 {
		t.Fatalf("%s pins Go %d times, want once", file, len(found))
	}

	return string(found[0][1])
}
