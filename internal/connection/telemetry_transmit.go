package connection

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

type telemetryUploadError struct {
	Code  string
	Cause error
}

func (e *telemetryUploadError) Error() string { return fmt.Sprintf("telemetry upload %s", e.Code) }
func (e *telemetryUploadError) Unwrap() error { return e.Cause }

type telemetryFeatures uint8

const (
	telemetrySlowUptime telemetryFeatures = 1 << iota
	telemetryTCPProbe
	telemetryICMPProbe
	telemetryResources
	telemetryServiceActivity
	telemetryUserTraffic
	telemetryHistoryReplay
)

func (c *Client) telemetryFeatures() (features telemetryFeatures) {
	if c.slowUptimeSupported.Load() {
		features |= telemetrySlowUptime
	}
	if c.tcpProbeSupported.Load() {
		features |= telemetryTCPProbe
	}
	if c.icmpProbeSupported.Load() {
		features |= telemetryICMPProbe
	}
	if c.resourcesSupported.Load() {
		features |= telemetryResources
	}
	if c.activitySupported.Load() {
		features |= telemetryServiceActivity
	}
	if c.userTrafficSupported.Load() {
		features |= telemetryUserTraffic
	}
	if c.historyReplaySupported.Load() {
		features |= telemetryHistoryReplay
	}
	return features
}

// WSS delivery uses the sole management writer and waits for the matching
// metrics receipt; write success alone is not acceptance. The owner fences
// generation/batch correlation before completing this callback.
type telemetryFrameDelivery func(context.Context, []byte, string, uint64, []*v1.TelemetryDailyTraffic) error

func (c *Client) telemetryTransport(node, run string, delivery func() telemetryFrameDelivery) telemetryTransmit {
	return func(ctx context.Context, request telemetryTransmission) error {
		flight := request.send.flight
		round := request.send.round
		var deliver telemetryFrameDelivery
		if round != nil && round.delivery != nil {
			// Never move an acknowledged round's tail onto a new WSS port.
			deliver = round.delivery
		} else if delivery != nil {
			deliver = delivery()
			if round != nil {
				round.delivery = deliver
			}
		}
		if deliver == nil {
			return &telemetryUploadError{Code: "network_error"}
		}
		// The scheduler filters before selecting a flight. A reconnect can
		// still change capabilities before the worker gets its delivery port.
		features := c.telemetryFeatures()
		for _, sample := range flight.samples {
			if sample.features&^features != 0 {
				return &telemetryUploadError{Code: "network_error"}
			}
		}
		if !flight.historical() && (round == nil || round.rawBatches == 1) && c.dailyTrafficSupported.Load() && c.dailyLedger != nil {
			pending := c.dailyLedger.PendingDaily
			if c.dailyReconcileSupported.Load() {
				pending = c.dailyLedger.PendingDailyReport
			}
			daily, err := pending()
			if err == nil {
				c.dailyReadFailed = false
				flight = &telemetryFlight{samples: flight.samples, daily: daily}
			} else if !c.dailyReadFailed {
				c.dailyReadFailed = true
				c.logger.Warn("日流量账本不可用，本批省略日流量", "error", err)
			}
		}
		for offset := 0; offset < len(flight.samples); {
			select {
			case <-request.credential.Changed:
				return &telemetryUploadError{Code: "stale_session"}
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			id := ID()
			frame, next, err := flight.frame(offset, node, run, id, time.Now())
			if err != nil {
				return &telemetryUploadError{Code: "invalid_batch", Cause: err}
			}
			if err = deliver(ctx, frame, id, uint64(next-offset), flight.daily); err != nil {
				var failure *telemetryUploadError
				if errors.As(err, &failure) {
					switch failure.Code {
					case "session_expired", "session_invalid", "identity_revoked", "node_disabled":
						if !c.sessions.Reject(request.credential.Generation, failure.Code == "session_expired") {
							return &telemetryUploadError{Code: "stale_session"}
						}
					}
				}
				return err
			}
			// One successful frame has already delivered these day records.
			flight.daily = nil
			request.send.flight.acknowledged = next
			offset = next
		}
		return nil
	}
}
