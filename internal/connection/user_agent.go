package connection

import (
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

const userAgentFile = "panel-user-agent.json"

type panelHeader struct {
	Panel    string `json:"panel_url"`
	Node     string `json:"node_id"`
	Revision int64  `json:"revision"`
	Value    string `json:"value"`
}

// Keep bootstrap material on stdin. Only the token goes in the JSON request.
// Hex encoding keeps both installers' command text independent of header syntax.
func registrationInput(raw string) (token, value string, err error) {
	token, encoded, withUA := strings.Cut(raw, ".")
	if len(token) != 64 || strings.Trim(token, "0123456789abcdef") != "" {
		return "", "", errors.New("invalid registration token")
	}
	if !withUA {
		return token, "", nil
	}
	if len(encoded) > 2*v1.MaxPanelUserAgentBytes || strings.Trim(encoded, "0123456789abcdef") != "" {
		return "", "", errors.New("invalid registration header")
	}
	b, e := hex.DecodeString(encoded)
	if e != nil || !v1.ValidPanelUserAgent(string(b)) {
		return "", "", errors.New("invalid registration header")
	}
	return token, string(b), nil
}

func (c *Client) loadPanelHeader() error {
	if c.store == nil {
		return nil
	}
	var saved panelHeader
	err := c.store.Read(userAgentFile, &saved)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || saved.Panel != c.cfg.PanelURL || saved.Node == "" || saved.Revision < 0 || saved.Value != "" && !v1.ValidPanelUserAgent(saved.Value) {
		return errors.New("invalid private Panel User-Agent state")
	}
	id, err := c.store.Identity(c.cfg.PanelURL, false)
	// A first registration may have saved the header just before the
	// identity commit was interrupted. Only use it after the node is bound.
	if err == nil && id.NodeID == "" && saved.Revision == 0 {
		return nil
	}
	if err != nil || id.NodeID != saved.Node {
		return errors.New("Panel User-Agent identity mismatch")
	}
	c.panelHeader.Store(&saved)
	return nil
}

func (c *Client) userAgent() string {
	if h := c.panelHeader.Load(); h != nil {
		return h.Value
	}
	return c.cfg.PanelUserAgent
}

func (c *Client) setPanelHeader(h http.Header, override string) {
	if override == "" {
		override = c.userAgent()
	}
	if override != "" {
		h.Set("User-Agent", override)
	}
}

func (c *Client) savePanelHeader(node string, revision int64, value string) error {
	h := panelHeader{Panel: c.cfg.PanelURL, Node: node, Revision: revision, Value: value}
	if old := c.panelHeader.Load(); old != nil && *old == h {
		return nil
	}
	if c.store == nil || c.store.Write(userAgentFile, h) != nil {
		return errors.New("cannot persist private Panel User-Agent state")
	}
	c.panelHeader.Store(&h)
	return nil
}

// This runs on the authenticated management reader's dispatch loop. Bind each
// acknowledgement to its command and persist before switching the transport.
func (c *Client) applyPanelHeader(e v1.Envelope, node string, send func(v1.Envelope) error) error {
	var change v1.PanelUserAgent
	if e.NodeID != node || e.CorrelationID != "" || e.Revision != nil || e.MessageID == "" || v1.Decode(e.Payload, &change) != nil ||
		change.Revision < 1 || change.Value == nil || *change.Value != "" && !v1.ValidPanelUserAgent(*change.Value) {
		return connectionError("session", "invalid_response", nil)
	}
	old := c.userAgent()
	result := v1.PanelUserAgentResult{Revision: change.Revision, State: "applied"}
	if prev := c.panelHeader.Load(); prev != nil && (prev.Revision > change.Revision || prev.Revision == change.Revision && prev.Value != *change.Value) {
		result.State = "stale"
	} else if c.savePanelHeader(node, change.Revision, *change.Value) != nil {
		result.State = "failed"
	}
	reply := v1.Message(v1.PanelUserAgentResultType, node, ID(), result)
	reply.CorrelationID = e.MessageID
	if err := send(reply); err != nil {
		return err
	}
	if result.State == "applied" && old != *change.Value {
		return errSessionChanged
	}
	return nil
}
