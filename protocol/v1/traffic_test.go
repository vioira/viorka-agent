package v1

import (
	"testing"
	"time"
)

func TestTrafficPeriodsAtZoneTransitions(t *testing.T) {
	for _, tc := range []struct {
		zone              string
		day, hour, minute uint64
		reset             string
	}{
		{"Atlantic/Azores", 31, 12, 0, "2024-03-31T12:00:00Z"},
		{"America/Asuncion", 1, 0, 0, "2023-10-01T04:00:00Z"},
		{"America/New_York", 10, 2, 30, "2024-03-10T07:00:00Z"},
		{"Europe/Berlin", 27, 2, 30, "2024-10-27T00:30:00Z"},
		{"Australia/Lord_Howe", 6, 2, 15, "2024-10-05T15:30:00Z"},
		{"Asia/Shanghai", 30, 0, 0, "2026-12-29T16:00:00Z"},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			s := DefaultTrafficSettings()
			s.Timezone, s.ResetDay, s.ResetHour, s.ResetMinute = tc.zone, tc.day, tc.hour, tc.minute
			if err := s.Validate(); err != nil {
				t.Fatal(err)
			}
			reset, err := time.Parse(time.RFC3339, tc.reset)
			if err != nil {
				t.Fatal(err)
			}
			for _, delta := range []time.Duration{-time.Hour, -1, 0, time.Minute, time.Hour, 2 * time.Hour} {
				at := reset.Add(delta)
				start, end := s.Period(at)
				if at.Before(start) || !at.Before(end) || delta < 0 && !end.Equal(reset) || delta >= 0 && !start.Equal(reset) {
					t.Fatalf("at %v: [%v,%v), expected boundary %v", at, start, end, reset)
				}
			}
		})
	}
}

func TestTrafficPeriodsAndValidation(t *testing.T) {
	s := DefaultTrafficSettings()
	s.ResetDay = 31
	s.ResetHour = 10
	s.Timezone = "Asia/Shanghai"
	at := time.Date(2028, 2, 29, 3, 0, 0, 0, time.UTC)
	start, end := s.Period(at)
	if !start.Equal(time.Date(2028, 2, 29, 2, 0, 0, 0, time.UTC)) || !end.Equal(time.Date(2028, 3, 31, 2, 0, 0, 0, time.UTC)) {
		t.Fatal(start, end)
	}
	start, _ = s.Period(at.Add(-2 * time.Hour))
	if start.Day() != 31 || start.Month() != 1 {
		t.Fatal(start)
	}
	for _, bad := range []string{"eth0,eth0", "eth0;rm", "eth0,*", ",eth0"} {
		v := s
		v.Interfaces = bad
		if v.Validate() == nil {
			t.Fatal(bad)
		}
	}
	for _, mode := range []string{"both", "outbound", "inbound"} {
		v := s
		v.BillingMode = mode
		if v.Validate() != nil {
			t.Fatal(mode)
		}
	}
	s.QuotaBytes = "9223372036854775808"
	if s.Validate() == nil {
		t.Fatal("overflow accepted")
	}
}
