// Package signing holds one SSH key per service account and signs git commits
// and tags with it. The keys never leave this process.
package signing

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Signer signs for accounts.
type Signer struct {
	// Dir holds the private keys, one file per account.
	Dir string
	// Emails are the committers whose commits are signed, by server. GitHub
	// shows a signature as verified only when it matches the account's. A
	// commit does not say where it goes, so any of them will do.
	Emails map[string]string
}

// ErrNotSigned is returned for anything but a commit or a tag by one of Emails.
var ErrNotSigned = errors.New("only commits and tags with the configured email are signed")

var (
	object = regexp.MustCompile(`^(tree|object) ([0-9a-f]{40}|[0-9a-f]{64})\n`)
	person = regexp.MustCompile(`(?m)^(committer|tagger) .* <([^<>\n]*)> \d+ [+-]\d{4}$`)
)

// Sign returns an armored SSH signature of a commit or a tag, as git expects
// from ssh-keygen -Y sign -n git.
func (s Signer) Sign(account string, payload []byte) ([]byte, error) {
	head, _, _ := bytes.Cut(payload, []byte("\n\n"))

	by := person.FindAllSubmatch(head, -1)
	if !object.Match(payload) || len(by) != 1 || !s.signsFor(string(by[0][2])) {
		return nil, ErrNotSigned
	}

	key, err := s.key(account)
	if err != nil {
		return nil, err
	}

	// https://github.com/openssh/openssh-portable/blob/master/PROTOCOL.sshsig
	hash := sha512.Sum512(payload)
	signed := ssh.Marshal(struct {
		Namespace, Reserved, HashAlgorithm string
		Hash                               []byte
	}{"git", "", "sha512", hash[:]})

	sig, err := key.Sign(rand.Reader, append([]byte("SSHSIG"), signed...))
	if err != nil {
		return nil, fmt.Errorf("signing: %w", err)
	}

	blob := ssh.Marshal(struct {
		Version                            uint32
		PublicKey                          []byte
		Namespace, Reserved, HashAlgorithm string
		Signature                          []byte
	}{1, key.PublicKey().Marshal(), "git", "", "sha512", ssh.Marshal(sig)})

	return pem.EncodeToMemory(&pem.Block{Type: "SSH SIGNATURE", Bytes: append([]byte("SSHSIG"), blob...)}), nil
}

func (s Signer) signsFor(email string) bool {
	for _, e := range s.Emails {
		if e != "" && e == email {
			return true
		}
	}

	return false
}

// Public returns the public half of an account's key, in the form GitHub takes.
func (s Signer) Public(account string) (string, error) {
	key, err := s.key(account)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key.PublicKey()))) + " git-broker-" + account, nil
}

// Create makes a key for a new account.
func (s Signer) Create(account string) error {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("signing key: %w", err)
	}

	block, err := ssh.MarshalPrivateKey(private, account)
	if err != nil {
		return fmt.Errorf("signing key: %w", err)
	}

	if err = os.MkdirAll(s.Dir, 0o700); err != nil {
		return fmt.Errorf("signing key: %w", err)
	}

	if err = os.WriteFile(s.path(account), pem.EncodeToMemory(block), 0o600); err != nil {
		return fmt.Errorf("signing key: %w", err)
	}

	return nil
}

// Delete removes the account's key.
func (s Signer) Delete(account string) error {
	if err := os.Remove(s.path(account)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("signing key: %w", err)
	}

	return nil
}

func (s Signer) path(account string) string { return filepath.Join(s.Dir, filepath.Base(account)) }

func (s Signer) key(account string) (ssh.Signer, error) { //nolint:ireturn // what x/crypto/ssh gives
	b, err := os.ReadFile(s.path(account))
	if err != nil {
		return nil, fmt.Errorf("signing key: %w", err)
	}

	key, err := ssh.ParsePrivateKey(b)
	if err != nil {
		return nil, fmt.Errorf("signing key: %w", err)
	}

	return key, nil
}
