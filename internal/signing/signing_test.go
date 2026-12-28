package signing_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savid/git-broker/internal/signing"
)

const (
	tree   = "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n"
	author = "author a <a@example.com> 1700000000 +0000\n"
	me     = "committer s <savid@example.com> 1700000000 +0000\n"
)

func newSigner(t *testing.T) signing.Signer {
	t.Helper()

	s := signing.Signer{Dir: filepath.Join(t.TempDir(), "keys"), Emails: map[string]string{
		"github.com": "savid@example.com", "git.example.com": "savid@git.example.com", "unset.example.com": "",
	}}
	if err := s.Create("agent"); err != nil {
		t.Fatal(err)
	}

	return s
}

// ssh-keygen accepts the signature, as git and GitHub would.
func TestSignature(t *testing.T) {
	t.Parallel()

	s := newSigner(t)
	payload := tree + author + me + "\nFix parser\n"

	signature, err := s.Sign("agent", []byte(payload))
	if err != nil {
		t.Fatal(err)
	}

	key, err := s.Public("agent")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	for name, content := range map[string]string{"sig": string(signature), "allowed": "savid@example.com " + key} {
		if err = os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	check := func(signed string) error {
		cmd := exec.CommandContext(t.Context(), "ssh-keygen", "-Y", "verify", "-n", "git", "-I", "savid@example.com", //nolint:gosec // its own files
			"-f", filepath.Join(dir, "allowed"), "-s", filepath.Join(dir, "sig"))
		cmd.Stdin = strings.NewReader(signed)

		return cmd.Run()
	}

	if err = check(payload); err != nil {
		t.Error(err)
	}

	if check(payload+"x") == nil {
		t.Error("the signature covers another commit")
	}
}

func TestSignsOnlyOwnCommitsAndTags(t *testing.T) {
	t.Parallel()

	s := newSigner(t)

	for name, tc := range map[string]struct {
		payload string
		ok      bool
	}{
		"commit":                  {tree + author + me + "\nx", true},
		"tag":                     {"object 4b825dc642cb6eb9a060e54bf8d69288fbee4904\ntype commit\ntag v1\ntagger s <savid@example.com> 1700000000 +0000\n\nx", true},
		"another server's email":  {tree + author + "committer s <savid@git.example.com> 1700000000 +0000\n\nx", true},
		"no email":                {tree + author + "committer s <> 1700000000 +0000\n\nx", false},
		"another committer":       {tree + author + "committer b <b@example.com> 1700000000 +0000\n\nx", false},
		"two committers":          {tree + author + "committer b <b@example.com> 1700000000 +0000\n" + me + "\nx", false},
		"committer in a message":  {tree + author + "\n" + me, false},
		"an address in the name":  {tree + author + "committer <savid@example.com> <b@example.com> 1700000000 +0000\n\nx", false},
		"text":                    {"ssh login challenge", false},
		"text that ends in a tag": {"x\n" + tree + author + me + "\nx", false},
		"nothing":                 {"", false},
	} {
		if _, err := s.Sign("agent", []byte(tc.payload)); (err == nil) != tc.ok || err != nil && !errors.Is(err, signing.ErrNotSigned) {
			t.Errorf("%s: %v", name, err)
		}
	}

	if _, err := s.Sign("nobody", []byte(tree+author+me+"\nx")); err == nil {
		t.Error("signed for an account without a key")
	}
}
