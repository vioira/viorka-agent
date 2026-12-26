package connection

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type reenrollment struct {
	TokenHash string         `json:"token_hash"`
	Target    string         `json:"target"`
	Origin    string         `json:"origin,omitempty"`
	Identity  state.Identity `json:"identity"`
}

// Reenroll is an explicit local operation, never a reconnect fallback. The state
// lock excludes a running Agent. Keep the old identity until the new one is bound.
func (c *Client) Reenroll(ctx context.Context, token, node, origin string) error {
	if origin != "" && !validMigrationOrigin(origin) {
		return fmt.Errorf("invalid replacement Panel origin")
	}
	token, ua, err := registrationInput(token)
	if node == "" || len(node) > 128 || err != nil {
		return fmt.Errorf("invalid reenrollment parameters")
	}
	old, err := c.store.Identity(c.cfg.PanelURL, false)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	if missing {
		if err := c.store.CheckUnbound(true); err != nil {
			return err
		}
	} else if err = c.restoreOrigin(old); err != nil {
		return err
	}
	if old.NodeID != "" && old.NodeID != node {
		return fmt.Errorf("existing identity belongs to another node; preserved")
	}
	if origin == "" {
		origin = c.origin()
	}
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])
	var pending reenrollment
	err = c.store.Read("reenrollment.json", &pending)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Older pending records used the last confirmed Panel origin.
	if pending.Origin == "" {
		pending.Origin = c.origin()
	}
	matches := pending.TokenHash == hash && pending.Target == node && pending.Origin == origin
	if missing && err == nil && !matches {
		return errors.New("unfinished reenrollment requires the original node, Panel origin and token")
	}
	if errors.Is(err, os.ErrNotExist) || !matches {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		pending = reenrollment{TokenHash: hash, Target: node, Origin: origin, Identity: state.Identity{PanelURL: c.cfg.PanelURL, PrivateKey: key}}
		if err = c.store.Write("reenrollment.json", pending); err != nil {
			return err
		}
	}
	if pending.Identity.PanelURL != c.cfg.PanelURL || pending.Identity.NodeID != "" || pending.Identity.ActiveOrigin != "" ||
		len(pending.Identity.PrivateKey) != ed25519.PrivateKeySize ||
		!bytes.Equal(pending.Identity.PrivateKey, ed25519.NewKeyFromSeed(pending.Identity.PrivateKey[:ed25519.SeedSize])) {
		return fmt.Errorf("invalid pending identity")
	}
	key := ed25519.PrivateKey(pending.Identity.PrivateKey).Public().(ed25519.PublicKey)
	var result struct {
		NodeID          string `json:"node_id"`
		ProtocolVersion string `json:"protocol_version"`
	}
	if err = c.postPanel(ctx, origin, "/api/v1/agents/enroll", map[string]string{"token": token, "public_key": base64.StdEncoding.EncodeToString(key), "protocol_version": v1.Version}, &result, ua); err != nil {
		return err
	}
	if result.NodeID != node || result.ProtocolVersion != v1.Version {
		return fmt.Errorf("reenrollment response does not match target node; existing identity preserved")
	}
	if origin != c.cfg.PanelURL {
		pending.Identity.ActiveOrigin = origin
	}
	pending.Identity.NodeID = node
	// The pending key remains for an exact retry after a lost response or write failure.
	if err := c.store.Write("identity.json", pending.Identity); err != nil {
		return err
	}
	if ua != "" {
		return c.savePanelHeader(node, 0, ua)
	}
	return nil
}
