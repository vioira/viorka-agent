//go:build !linux

package runtime

import (
	"context"
	"errors"
	"net/netip"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

func SupportsSingboxAdmission() bool                                { return false }
func setSingboxQuota(context.Context, singboxQuotaPlan, bool) error { return errors.ErrUnsupported }
func collectAdmissionMeters(context.Context, string, singboxUserConfig, *v1.EngineSingboxAdmission, *v1.EngineSingboxAdmission) ([]*v1.EngineSingboxAdmissionMeter, error) {
	return nil, errors.ErrUnsupported
}
func checkQuotaMarks(context.Context, []uint32) error { return errors.ErrUnsupported }
func managedListenerSockets(context.Context, string, string, string, string, string) (map[netip.AddrPort]bool, error) {
	return nil, errors.ErrUnsupported
}
func (*Managed) cleanupQuotaFlows(context.Context, string, singboxUserConfig, *quotaControl, string, singboxQuotaPlan) error {
	return errors.ErrUnsupported
}

func quotaProtectionMissing(context.Context, singboxQuotaPlan) bool { return false }
