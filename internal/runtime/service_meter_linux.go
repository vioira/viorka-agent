package runtime

import (
	"context"
	"errors"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"golang.org/x/sys/unix"
)

func serviceMeterStatus(err error, listeners []serviceListener) string {
	switch {
	case errors.Is(err, unix.EPERM), errors.Is(err, unix.EACCES):
		return v1.ServiceMeterDenied
	case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EPROTONOSUPPORT), errors.Is(err, unix.EAFNOSUPPORT), errors.Is(err, unix.ENOSYS):
		return v1.ServiceMeterUnsupported
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return v1.ServiceMeterWaiting
	case err != nil:
		return v1.ServiceMeterTableError
	case len(listeners) == 0:
		return v1.ServiceMeterWaiting
	}
	for _, l := range listeners {
		if l.sample.Bytes == nil || l.sample.CounterEpoch == "" {
			return v1.ServiceMeterWaiting
		}
	}
	return v1.ServiceMeterReady
}

func (m *Managed) readServiceMeters(ctx context.Context, q v1.TelemetryServiceMeterRequest) (string, []*v1.TelemetryServiceMeterSample) {
	listeners, err := m.serviceListeners()
	if err != nil {
		return v1.ServiceMeterTableError, nil
	}
	byID := make(map[[2]string]serviceListener, len(listeners))
	for _, l := range listeners {
		byID[[2]string{l.sample.EngineID, l.sample.ServiceID}] = l
	}
	selected := make([]serviceListener, 0, len(q.Targets))
	for _, t := range q.Targets {
		l, ok := byID[[2]string{t.EngineID, t.ServiceID}]
		// Shared listeners account per credential. Their port total is never
		// a valid baseline for one member, even with a matching revision.
		if !ok || l.sample.Revision != t.Revision || l.name == "realm" || l.shared {
			return v1.ServiceMeterMismatch, nil
		}
		selected = append(selected, l)
	}
	if status := serviceMeterStatus(readServiceCounters(ctx, selected), selected); status != v1.ServiceMeterReady {
		return status, nil
	}
	samples := make([]*v1.TelemetryServiceMeterSample, 0, len(selected))
	for _, l := range selected {
		s := l.sample
		samples = append(samples, &v1.TelemetryServiceMeterSample{EngineID: s.EngineID, ServiceID: s.ServiceID, Revision: s.Revision, Bytes: *s.Bytes, CounterEpoch: s.CounterEpoch})
	}
	return v1.ServiceMeterReady, samples
}
