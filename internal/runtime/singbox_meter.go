package runtime

import "errors"

const singboxMarkMask uint32 = 0x00ffff00

var (
	errSingboxMeterMissing      = errors.New("sing-box meter table is missing")
	errSingboxMeterUnavailable  = errors.New("sing-box requires nftables, connection tracking, and socket mark support")
	errSingboxMeterConflict     = errors.New("sing-box metering mark range conflicts with policy routing")
	errSingboxMeterInconsistent = errors.New("sing-box meter table has unexpected state")
	errSingboxMeterCounters     = errors.New("sing-box meter table still contains unsettled counters")
)

type singboxMeterCounter struct {
	Generation string
	Uplink     uint64
	Downlink   uint64
	Active     bool
}

type singboxMeterReading struct {
	Generation string
	Counters   map[uint32]singboxMeterCounter
}
