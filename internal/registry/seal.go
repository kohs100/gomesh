package registry

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"

	"filippo.io/age"
	"filippo.io/age/agessh"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"golang.org/x/crypto/ssh"
)

// A sealed registry is the registry file encrypted with age to every node
// it lists: each node's ed25519 identity key, as an ssh-ed25519 recipient
// (age converts it to X25519). Nodes open it with their own identity key,
// so the published file reveals nothing (endpoints, tags, peers) to anyone
// else, and a node removed from the registry cannot read the next revision.
// Sealing does not authenticate the publisher: whoever can write the source
// can publish, as with a plaintext registry over HTTPS.

// sealedPrefix starts every binary age file.
var sealedPrefix = []byte("age-encryption.org/v1\n")

func isSealed(data []byte) bool { return bytes.HasPrefix(data, sealedPrefix) }

// Seal encrypts a registry file to every node in it. It fails if the file
// does not parse or a node's identity is not ed25519.
func Seal(data []byte) ([]byte, error) {
	r, err := Parse(data)
	if err != nil {
		return nil, err
	}
	var recipients []age.Recipient
	for _, alias := range r.Aliases() {
		node, _ := r.Node(alias)
		id, err := peer.Decode(node.PeerID)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", alias, err)
		}
		recipient, err := sealRecipient(id)
		if err != nil {
			return nil, fmt.Errorf("node %q: %w", alias, err)
		}
		recipients = append(recipients, recipient)
	}
	if len(recipients) == 0 {
		return nil, errors.New("registry lists no nodes to seal it to")
	}
	var out bytes.Buffer
	w, err := age.Encrypt(&out, recipients...)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func sealRecipient(id peer.ID) (age.Recipient, error) {
	public, err := id.ExtractPublicKey()
	if err != nil {
		return nil, err
	}
	if public.Type() != crypto.Ed25519 {
		return nil, fmt.Errorf("identity key is %v, sealing needs ed25519", public.Type())
	}
	raw, err := public.Raw()
	if err != nil {
		return nil, err
	}
	key, err := ssh.NewPublicKey(ed25519.PublicKey(raw))
	if err != nil {
		return nil, err
	}
	return agessh.NewEd25519Recipient(key)
}

// unseal opens a sealed registry with this node's identity key. Data that
// is not sealed passes through: a plaintext registry is still accepted.
func unseal(data []byte, key crypto.PrivKey) ([]byte, error) {
	if !isSealed(data) {
		return data, nil
	}
	if key == nil {
		return nil, errors.New("registry is sealed and no identity key was given to open it")
	}
	if key.Type() != crypto.Ed25519 {
		return nil, fmt.Errorf("identity key is %v, sealed registries need ed25519", key.Type())
	}
	raw, err := key.Raw()
	if err != nil {
		return nil, err
	}
	identity, err := agessh.NewEd25519Identity(ed25519.PrivateKey(raw))
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(bytes.NewReader(data), identity)
	if err != nil {
		return nil, fmt.Errorf("open sealed registry (is this node in it?): %w", err)
	}
	return readBounded(r)
}
