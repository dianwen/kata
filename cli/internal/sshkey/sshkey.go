// Package sshkey manages the CLI's SSH keypair. The public key is sent to
// the server on create so it can be injected into the guest's
// authorized_keys; the private key never leaves this machine.
package sshkey

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
)

// DefaultPath is the private key the CLI uses when --ssh-key is not given:
// ~/.ssh/kata_ed25519. Only this key is auto-generated when missing.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ssh", "kata_ed25519"), nil
}

// PublicKey returns the authorized_keys line for the keypair at privPath,
// read from privPath+".pub". A missing file error passes through (use
// errors.Is(err, fs.ErrNotExist)).
func PublicKey(privPath string) (string, error) {
	data, err := os.ReadFile(privPath + ".pub")
	if err != nil {
		return "", err
	}
	pub := strings.TrimSpace(string(data))
	if pub == "" {
		return "", fmt.Errorf("%s.pub is empty", privPath)
	}
	return pub, nil
}

// Generate creates a new ed25519 keypair at privPath (and privPath+".pub")
// and returns the public key in authorized_keys format.
func Generate(privPath string) (string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", fmt.Errorf("generating SSH key: %w", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", err
	}
	privBlock, err := ssh.MarshalPrivateKey(priv, "kata")
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(filepath.Dir(privPath), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(privPath, pem.EncodeToMemory(privBlock), 0o600); err != nil {
		return "", fmt.Errorf("writing %s: %w", privPath, err)
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " kata"
	if err := os.WriteFile(privPath+".pub", []byte(pubLine+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("writing %s.pub: %w", privPath, err)
	}
	return pubLine, nil
}
