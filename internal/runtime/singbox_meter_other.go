//go:build !linux

package runtime

import "context"

func probeSingboxMeter(context.Context) error { return errSingboxMeterUnavailable }

func ensureSingboxMeter(context.Context, []uint32) (singboxMeterReading, error) {
	return singboxMeterReading{}, errSingboxMeterUnavailable
}

func readSingboxMeter(context.Context) (singboxMeterReading, error) {
	return singboxMeterReading{}, errSingboxMeterUnavailable
}

func retireSingboxMarks(context.Context, []uint32) (singboxMeterReading, error) {
	return singboxMeterReading{}, errSingboxMeterUnavailable
}

func removeSingboxMarks(context.Context, []uint32) error { return errSingboxMeterUnavailable }

func dropSingboxMeter(context.Context) error { return errSingboxMeterUnavailable }

func removeSingboxMeter(context.Context, bool) error { return errSingboxMeterUnavailable }
