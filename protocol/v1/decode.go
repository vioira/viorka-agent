package v1

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"
)

const MaxMessageBytes = 64 << 10
const MaxCertificateDispatchBytes = 128 << 10
const MaxEngineRecoveryReplyBytes = 128 << 10

// Decode rejects unknown fields, excessive nesting, trailing JSON and oversized frames.
func Decode(data []byte, v any) error {
	return decodeLimit(data, v, MaxMessageBytes)
}

func decodeLimit(data []byte, v any, limit int) error {
	if len(data) > limit {
		return errors.New("message too large")
	}
	depth := 0
	quoted, escaped := false, false
	for _, b := range data {
		if quoted {
			if escaped {
				escaped = false
			} else if b == '\\' {
				escaped = true
			} else if b == '"' {
				quoted = false
			}
			continue
		}
		if b == '"' {
			quoted = true
		} else if b == '{' || b == '[' {
			depth++
			if depth > 16 {
				return errors.New("message too deep")
			}
		} else if b == '}' || b == ']' {
			depth--
		}
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	var rest any
	if err := d.Decode(&rest); err != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}
func Parse(data []byte, node string) (Envelope, error) {
	return parseLimit(data, node, MaxMessageBytes)
}

// ParseEngineRecoveryReply grants the larger observation budget only to the
// result correlated with a recovery task dispatched on this session.
func ParseEngineRecoveryReply(data []byte, node, task string) (Envelope, error) {
	if len(data) <= MaxMessageBytes || task == "" {
		return Parse(data, node)
	}
	e, err := parseLimit(data, node, MaxEngineRecoveryReplyBytes)
	if err == nil && (e.Type != "task.result" || e.CorrelationID != task) {
		return Envelope{}, errors.New("message too large")
	}
	return e, err
}

func DecodeEngineRecoveryReply(data []byte, reply *TaskReply) error {
	return decodeLimit(data, reply, MaxEngineRecoveryReplyBytes)
}

func parseLimit(data []byte, node string, limit int) (Envelope, error) {
	var e Envelope
	if err := decodeLimit(data, &e, limit); err != nil {
		return e, err
	}
	if e.Version != Version || e.NodeID != node || len(e.MessageID) == 0 || len(e.MessageID) > 128 || len(e.CorrelationID) > 128 || e.SentAt.IsZero() || len(e.Payload) == 0 || e.Payload[0] != '{' {
		return e, errors.New("invalid envelope")
	}
	return e, nil
}
func Message(kind, node, id string, payload any) Envelope {
	b, _ := json.Marshal(payload)
	return Envelope{Version: Version, MessageID: id, Type: kind, NodeID: node, SentAt: time.Now().UTC(), Payload: b}
}

// ParsePanelMessage grants the larger frame budget only to a negotiated
// certificate.sync dispatch carrying the matching certificate and task.
func ParsePanelMessage(data []byte, node string, certificates bool) (Envelope, error) {
	if !certificates || len(data) <= MaxMessageBytes {
		return Parse(data, node)
	}
	e, err := parseLimit(data, node, MaxCertificateDispatchBytes)
	if err != nil {
		return Envelope{}, err
	}
	var d TaskDispatch
	if e.Type != "task.dispatch" || e.Revision != nil || DecodeTaskDispatch(e.Payload, &d, true) != nil || d.Operation != CertificateSyncOperation || e.CorrelationID != d.TaskID ||
		d.ValidateCertificateDispatch(time.Now()) != nil {
		return Envelope{}, errors.New("invalid large certificate dispatch")
	}
	return e, nil
}

func DecodeTaskDispatch(data []byte, d *TaskDispatch, certificates bool) error {
	if !certificates || len(data) <= MaxMessageBytes {
		return Decode(data, d)
	}
	if err := decodeLimit(data, d, MaxCertificateDispatchBytes); err != nil {
		return err
	}
	if d.Operation != CertificateSyncOperation {
		return errors.New("message too large")
	}
	return nil
}
