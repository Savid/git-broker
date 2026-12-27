package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	t.Parallel()

	need := []string{"-url", "https://broker.example", "-tls-cert", "c", "-tls-key", "k"}

	for name, tc := range map[string]struct {
		args    []string
		wantErr string
	}{
		"required only":              {need, ""},
		"no certificate":             {need[:2], "-tls-cert and -tls-key"},
		"no URL":                     {need[2:], "-url"},
		"plain HTTP":                 {append([]string{"-tls-cert", "c", "-tls-key", "k"}, "-url", "http://broker.example"), "-url"},
		"a port, which gh refuses":   {append(need[2:], "-url", "https://broker.example:8443"), "without a port"},
		"management everywhere":      {append(need, "-manage-listen", ":8081"), "which no agent can reach"},
		"management on 0.0.0.0":      {append(need, "-manage-listen", "0.0.0.0:8081"), "which no agent can reach"},
		"management on [::]":         {append(need, "-manage-listen", "[::]:8081"), "which no agent can reach"},
		"management on one address":  {append(need, "-manage-listen", "100.64.0.1:8081"), ""},
		"a log kept for ever":        {append(need, "-keep-log", "0", "-max-log", "0", "-max-copies", "0"), ""},
		"a log kept for an hour":     {append(need, "-keep-log", "1h"), "-keep-log"},
		"a tiny log":                 {append(need, "-max-log", "1"), "-max-log"},
		"a negative size":            {append(need, "-max-copies", "-1"), "-max-copies"},
		"bad format":                 {append(need, "-log-format", "yaml"), "text or json"},
		"a word that is not a flag":  {append(need, "serve"), "unknown argument"},
		"unknown flag":               {[]string{"-nope"}, "flags: "},
		"help":                       {[]string{"-h"}, errHelp.Error()},
		"version needs nothing else": {[]string{"-version"}, ""},
	} {
		_, err := parse(tc.args, &bytes.Buffer{})
		if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: parse(%q) = %v, want %q", name, tc.args, err, tc.wantErr)
		}
	}
}

func TestLogin(t *testing.T) {
	t.Parallel()

	data := t.TempDir()

	do := func(args ...string) (string, error) {
		var out bytes.Buffer

		err := run(t.Context(), append(append([]string{"login"}, args...), "-data", data), &out, &bytes.Buffer{})

		return out.String(), err
	}

	secret, err := do("add", "-name", "tool", "-can", "events,approve", "-from", "100.64.0.9")
	if err != nil || !strings.HasPrefix(secret, "gbm_") {
		t.Fatalf("add = %q, %v", secret, err)
	}

	if _, err = do("add", "-name", "tool", "-can", "events"); err == nil {
		t.Error("added the same name twice")
	}

	if _, err = do("add", "-name", "x", "-can", "everything"); err == nil {
		t.Error("added an unknown right")
	}

	if out, listErr := do("list"); listErr != nil || out != "tool can [events approve] from 100.64.0.9\n" {
		t.Errorf("list = %q, %v", out, listErr)
	}

	if _, err = do("remove", "-name", "tool"); err != nil {
		t.Error(err)
	}

	if out, listErr := do("list"); listErr != nil || out != "" {
		t.Errorf("list = %q, %v", out, listErr)
	}

	if _, err = do("help"); err == nil || errors.Is(err, errHelp) {
		t.Errorf("an unknown command = %v", err)
	}
}

func TestGitHubAddresses(t *testing.T) {
	t.Parallel()

	for fake, want := range map[string][3]string{
		"":                {"https://github.com", "https://api.github.com", "https://uploads.github.com"},
		"http://fake:300": {"http://fake:300", "http://fake:300", "http://fake:300/_uploads"},
	} {
		c, err := gitHub(options{fakeGitHub: fake})
		if err != nil {
			t.Fatal(err)
		}

		if got := [3]string{c.Web.String(), c.API.String(), c.Uploads.String()}; got != want {
			t.Errorf("-fake-github %q goes to %v, want %v", fake, got, want)
		}
	}

	if _, err := gitHub(options{fakeGitHub: "localhost"}); err == nil {
		t.Error("accepted an address without a scheme")
	}
}

// Without its tools an approval would show nothing, so it must not come up. A
// missing certificate, which is what comes next, shows that it got past them.
func TestToolsAreNeeded(t *testing.T) {
	installed, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	works := "exec " + installed + ` "$@"`

	for name, tc := range map[string]struct {
		git, sh, wantErr string
	}{
		"nothing":        {"", "", "runs git "},
		"no git":         {"", `exec /bin/sh "$@"`, "runs git "},
		"no sh":          {works, "", "runs sh "},
		"git fails":      {"exit 1", `exec /bin/sh "$@"`, "it does not work"},
		"git is old":     {"echo git version 2.31.9", `exec /bin/sh "$@"`, "it is version 2.31, and has to be 2.32 or newer"},
		"git is odd":     {"echo hello", `exec /bin/sh "$@"`, "does not say its version"},
		"no https":       {"exec " + installed + ` --exec-path=/nonexistent "$@"`, `exec /bin/sh "$@"`, "git-remote-https, is missing"},
		"sh fails":       {works, "exit 1", "it does not work"},
		"all that it is": {works, `exec /bin/sh "$@"`, "missing.pem"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()

			for tool, script := range map[string]string{"git": tc.git, "sh": tc.sh} {
				if script == "" {
					continue
				}

				if err = os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil { //nolint:gosec // a tool has to be executable
					t.Fatal(err)
				}
			}

			t.Setenv("PATH", dir)

			data := filepath.Join(t.TempDir(), "data")

			err = run(t.Context(), []string{"-url", "https://broker.example", "-tls-cert", "missing.pem", "-tls-key", "missing.key", "-data", data}, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("starting = %v, want %q", err, tc.wantErr)
			}

			if _, err = os.Stat(data); !os.IsNotExist(err) {
				t.Errorf("it made its data directory: %v", err)
			}
		})
	}
}
