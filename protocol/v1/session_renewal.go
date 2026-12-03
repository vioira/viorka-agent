package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
)

const SessionRenewalCapability = "system.session.renewal.v1"

const (
	SessionRenewalChallengeType = "system.session.challenge"
	SessionRenewalProofType     = "system.session.proof"
	SessionRenewedType          = "system.session.renewed"
)

type SessionRenewalChallenge struct {
	Nonce     string    `json:"nonce"`
	ExpiresAt time.Time `json:"expires_at"`
}

type SessionRenewalProof struct {
	Signature string `json:"signature"`
}

type SessionRenewed struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (c SessionRenewalChallenge) Valid(now time.Time) bool {
	return sessionRenewalHex(c.Nonce) && c.ExpiresAt.After(now) && !c.ExpiresAt.After(now.Add(time.Minute))
}

func (r SessionRenewed) Valid(now time.Time, previousExpiry time.Time) bool {
	return sessionRenewalHex(r.Token) && r.ExpiresAt.After(previousExpiry) && r.ExpiresAt.After(now.Add(30*time.Second)) && !r.ExpiresAt.After(now.Add(16*time.Minute))
}

func sessionRenewalHex(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	for _, ch := range value {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}

// Message binds a proof to the exact WSS challenge and its previous credential.
func (c SessionRenewalChallenge) Message(node, origin, previousToken string) []byte {
	hash := sha256.Sum256([]byte(previousToken))
	return fmt.Appendf(nil, "viorka-agent-session-renewal-v1\n%s\n%s\n%s\n%s\n%s", origin, node, hex.EncodeToString(hash[:]), c.Nonce, c.ExpiresAt.UTC().Format(time.RFC3339Nano))
}
