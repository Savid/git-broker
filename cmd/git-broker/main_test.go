package main

import (
	"os"
	"path/filepath"
	"testing"
)

// An older gh ignores its api_host setting and goes to GitHub itself.
func TestCheckGH(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	for version, ok := range map[string]bool{
		"2.100.0": true, "3.0.1": true, "2.106.1": true, "DEV": true, "2.99.0": false, "1.200.0": false,
	} {
		script := "#!/bin/sh\necho 'gh version " + version + " (2026-01-01)'\n"
		if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700); err != nil { //nolint:gosec // a script has to run
			t.Fatal(err)
		}

		if err := checkGH(t.Context()); (err == nil) != ok {
			t.Errorf("gh %s: %v", version, err)
		}
	}
}
