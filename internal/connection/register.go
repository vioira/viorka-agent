package connection

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	managed "github.com/vioira/viorka-agent/internal/runtime"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// ReadRegistrationToken is used before opening state by the one-shot CLI
// commands. Inherited stdin pipes do not necessarily support read deadlines.
func ReadRegistrationToken(parent context.Context, in io.Reader) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	type result struct {
		raw []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		raw, err := io.ReadAll(io.LimitReader(in, 512))
		done <- result{raw, err}
	}()
	select {
	case <-ctx.Done():
		return "", fmt.Errorf("read registration token: %w", ctx.Err())
	case res := <-done:
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("read registration token: %w", err)
		}
		if res.err != nil {
			return "", fmt.Errorf("read registration token: %w", res.err)
		}
		token := strings.TrimSpace(string(res.raw))
		if _, _, err := registrationInput(token); len(res.raw) >= 512 || err != nil {
			return "", fmt.Errorf("invalid enrollment token or Panel User-Agent")
		}
		return token, nil
	}
}

// Register accepts single-node and batch tokens. Panel selects the binding flow.
// Existing local identities require explicit replacement through Reenroll.
func (c *Client) Register(ctx context.Context, token, name string) error {
	token, ua, err := registrationInput(token)
	name = strings.TrimSpace(name)
	if err != nil || len(name) > 128 || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("invalid registration parameters")
	}
	id, err := c.store.Identity(c.cfg.PanelURL, true)
	if err != nil {
		return err
	}
	if id.NodeID != "" {
		return fmt.Errorf("already enrolled; existing identity preserved")
	}
	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read hostname: %w", err)
	}
	key := ed25519.PrivateKey(id.PrivateKey).Public().(ed25519.PublicKey)
	var engines []*v1.EngineRecovery
	if !c.cfg.ProbeOnly {
		engines, err = managed.NewManaged(c.log()).RecoverySnapshots(ctx)
		if err != nil {
			return err
		}
	}
	request := struct {
		Token           string               `json:"token"`
		PublicKey       string               `json:"public_key"`
		ProtocolVersion string               `json:"protocol_version"`
		Name            string               `json:"name,omitempty"`
		Hostname        string               `json:"hostname,omitempty"`
		Engines         []*v1.EngineRecovery `json:"engines,omitempty"`
	}{token, base64.StdEncoding.EncodeToString(key), v1.Version, name, hostname, engines}
	var result struct {
		NodeID          string `json:"node_id"`
		ProtocolVersion string `json:"protocol_version"`
	}
	if err = c.postPanel(ctx, c.origin(), "/api/v1/agents/register", request, &result, ua); err != nil {
		return err
	}
	if result.NodeID == "" || len(result.NodeID) > 128 || result.ProtocolVersion != v1.Version {
		return fmt.Errorf("invalid registration response")
	}
	id.NodeID = result.NodeID
	// Keep the provisional private key retryable until both writes succeed.
	// The Panel accepts an exact token/key retry after a lost response.
	if ua != "" {
		if err := c.savePanelHeader(id.NodeID, 0, ua); err != nil {
			return err
		}
	}
	return c.store.Write("identity.json", id)
}
