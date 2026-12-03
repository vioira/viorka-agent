package runtime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

const testXrayStatsPattern = "user>>>vu."

func testXrayStat(name string, value uint64) []byte {
	data := append(binary.AppendUvarint([]byte{0x0a}, uint64(len(name))), name...)
	if value != 0 {
		data = binary.AppendUvarint(append(data, 0x10), value)
	}
	return append(binary.AppendUvarint([]byte{0x0a}, uint64(len(data))), data...)
}

func testXrayStatsFrame(data []byte) []byte {
	frame := make([]byte, 5, 5+len(data))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(data)))
	return append(frame, data...)
}

func TestXrayStatsDecode(t *testing.T) {
	up := testXrayStat("user>>>vu.s.g.1>>>traffic>>>uplink", math.MaxInt64)
	down := testXrayStat("user>>>vu.s.g.1>>>traffic>>>downlink", 0)
	other := testXrayStat("user>>>somebody-else>>>traffic>>>downlink", 10)
	valid := append(append(bytes.Clone(up), down...), other...)
	got, err := decodeXrayStats(valid, testXrayStatsPattern)
	pair := got["vu.s.g.1"]
	if err != nil || len(got) != 1 || !pair.complete() || pair.up != math.MaxInt64 || pair.down != 0 {
		t.Fatalf("read counters %+v: %v", got, err)
	}
	for name, bad := range map[string][]byte{
		"negative":    testXrayStat("user>>>vu.s.g.1>>>traffic>>>uplink", math.MaxUint64),
		"truncated":   valid[:len(valid)-1],
		"duplicate":   append(bytes.Clone(up), up...),
		"bad wire":    {0x08, 1},
		"length bomb": binary.AppendUvarint([]byte{0x0a}, math.MaxUint64),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeXrayStats(bad, testXrayStatsPattern); !errors.Is(err, os.ErrInvalid) {
				t.Fatalf("invalid counter response accepted: %v", err)
			}
		})
	}
}

func TestXrayStatsResponseBounds(t *testing.T) {
	valid := testXrayStatsFrame(nil)
	tooLarge := bytes.Clone(valid)
	binary.BigEndian.PutUint32(tooLarge[1:], xrayStatsLimit+1)
	compressed := bytes.Clone(valid)
	compressed[0] = 1
	for _, test := range []struct {
		name, status string
		body         []byte
	}{
		{"oversized", "0", tooLarge},
		{"compressed", "0", compressed},
		{"trailing message", "0", append(bytes.Clone(valid), valid...)},
		{"missing status", "", valid},
		{"rejected status", "7", valid},
		{"success", "0", valid},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := &http.Response{
				ProtoMajor: 2, StatusCode: http.StatusOK,
				Header: http.Header{"Content-Type": []string{"application/grpc"}},
				Body:   io.NopCloser(bytes.NewReader(test.body)),
			}
			if test.status != "" {
				response.Trailer = http.Header{"Grpc-Status": []string{test.status}}
			}
			if _, err := readXrayStats(response); (err == nil) != (test.name == "success") {
				t.Fatalf("unexpected gRPC response result: %v", err)
			}
		})
	}
}

func TestXrayStatsOwnedUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "xray-stats-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "users-api.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Protocols: new(http.Protocols),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(io.LimitReader(r.Body, 512))
			want := testXrayStatsFrame(append([]byte{0x0a, byte(len(testXrayStatsPattern))}, testXrayStatsPattern...))
			if err != nil || r.Method != "POST" || r.ProtoMajor != 2 || r.URL.Path != xrayStatsMethod ||
				r.Header.Get("TE") != "trailers" || r.Header.Get("Content-Type") != "application/grpc" || !bytes.Equal(body, want) {
				t.Error("unexpected private stats request")
			}
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Trailer", "Grpc-Status")
			stats := append(testXrayStat("user>>>vu.s.g.1>>>traffic>>>uplink", 42), testXrayStat("user>>>vu.s.g.1>>>traffic>>>downlink", 0)...)
			if _, err := w.Write(testXrayStatsFrame(stats)); err != nil {
				t.Error(err)
			}
			w.Header().Set("Grpc-Status", "0")
		}),
	}
	server.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(func() { server.Close() })
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()
	got, err := xrayCounters(t.Context(), dir, testXrayStatsPattern)
	pair := got["vu.s.g.1"]
	if err != nil || !pair.complete() || pair.up != 42 || pair.down != 0 {
		t.Fatalf("read counters %+v: %v", got, err)
	}
	if err = os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	if _, err := xrayCounters(t.Context(), dir, testXrayStatsPattern); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("accepted socket writable by the group: %v", err)
	}
}
