package importguard_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/savid/git-broker/internal/testutil/importguard"
)

// The repository's dependency boundaries. Each entry names a package and the
// only packages allowed to import it; anything else importing it fails here.
// Add a line when a new boundary matters, and change one deliberately.
var boundaries = []struct {
	pkg     string
	allowed []string
	why     string
}{
	{
		pkg:     importguard.Module + "/api/rest",
		allowed: []string{importguard.Module + "/internal/server"},
		why:     "generated API types stay at the HTTP edge; the rest of the daemon uses its own types",
	},
	{
		pkg:     importguard.Module + "/api",
		allowed: []string{importguard.Module + "/internal/server"},
		why:     "the spec is served by the server and read by nothing else in production",
	},
	{
		pkg:     importguard.Module + "/internal/github",
		allowed: []string{importguard.Module + "/cmd/git-brokerd", importguard.Module + "/internal/gateway"},
		why:     "only the gateway knows one server's calls; the rest works with actions, so that another server can be added",
	},
	{
		pkg:     importguard.Module + "/internal/gateway",
		allowed: []string{importguard.Module + "/cmd/git-brokerd"},
		why:     "the management API and what agents can reach stay apart",
	},
	{
		pkg:     importguard.Module + "/internal/server",
		allowed: []string{importguard.Module + "/cmd/git-brokerd"},
		why:     "the management API and what agents can reach stay apart",
	},
	{
		pkg:     importguard.Module + "/internal/testutil/fakegithub",
		allowed: []string{importguard.Module + "/cmd/fake-github"},
		why:     "the fake GitHub is for tests and the demo",
	},
}

func TestBoundaries(t *testing.T) {
	t.Parallel()

	packages := importguard.Packages(t, "./...")

	for _, b := range boundaries {
		for _, importer := range importguard.Importers(packages, b.pkg) {
			if !slices.Contains(b.allowed, importer) {
				t.Errorf("%s imports %s; %s", importer, b.pkg, b.why)
			}
		}
	}
}

// pkg/ holds decision packages that must stay free of the application, the
// generated API and transport. The test skips while pkg/ does not exist.
func TestDecisionPackagesStayPure(t *testing.T) {
	t.Parallel()

	if _, err := os.Stat(filepath.Join(importguard.RepoRoot(t), "pkg")); os.IsNotExist(err) {
		t.Skip("no pkg/ directory")
	}

	for _, p := range importguard.Packages(t, "./pkg/...") {
		for _, imp := range slices.Concat(p.Imports, p.TestImports, p.XTestImports) {
			if importguard.Within(imp, importguard.Module+"/internal") || importguard.Within(imp, importguard.Module+"/api") {
				t.Errorf("%s imports %s; pkg/ must not depend on the application", p.ImportPath, imp)
			}
		}
	}
}
