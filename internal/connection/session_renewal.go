package connection

import (
	"crypto/ed25519"
	"encoding/base64"
	"time"

	"github.com/vioira/viorka-agent/internal/state"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type managementRenewal struct {
	credential sessionCredential
	proofID    string
}

func (r *managementRenewal) challenge(e v1.Envelope, id state.Identity, origin string, send func(v1.Envelope) error) error {
	var challenge v1.SessionRenewalChallenge
	if r.proofID != "" || e.Revision != nil || e.CorrelationID != "" || len(id.PrivateKey) != ed25519.PrivateKeySize ||
		v1.Decode(e.Payload, &challenge) != nil || !challenge.Valid(time.Now()) || challenge.ExpiresAt.After(r.credential.ExpiresAt) {
		return connectionError("session", "invalid_session_renewal", nil)
	}
	proof := ed25519.Sign(ed25519.PrivateKey(id.PrivateKey), challenge.Message(id.NodeID, origin, r.credential.Token))
	response := v1.Message(v1.SessionRenewalProofType, id.NodeID, ID(), v1.SessionRenewalProof{Signature: base64.StdEncoding.EncodeToString(proof)})
	response.CorrelationID = e.MessageID
	// A failed write may still have reached Panel. If the receipt is lost, do
	// not offer a bearer that Panel may already have replaced on reconnect.
	r.proofID = response.MessageID
	return send(response)
}

func (r *managementRenewal) renewed(e v1.Envelope, sessions *sessionCoordinator, timer *time.Timer) error {
	var next v1.SessionRenewed
	if r.proofID == "" || e.Revision != nil || e.CorrelationID != r.proofID ||
		v1.Decode(e.Payload, &next) != nil || !next.Valid(time.Now(), r.credential.ExpiresAt) || next.Token == r.credential.Token {
		return connectionError("session", "invalid_session_renewal", nil)
	}
	if !timer.Stop() {
		return errSessionRotation
	}
	if !sessions.renew(r.credential, next.Token, next.ExpiresAt) {
		return errSessionChanged
	}
	r.credential.Token, r.credential.ExpiresAt = next.Token, next.ExpiresAt
	r.proofID = ""
	timer.Reset(time.Until(next.ExpiresAt.Add(-30 * time.Second)))
	return nil
}
