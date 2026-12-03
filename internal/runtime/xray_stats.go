package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	xrayStatsMethod = "/xray.app.stats.command.StatsService/QueryStats"
	xrayStatsLimit  = 2 << 20
)

var errXrayStatsUnavailable = errors.New("private engine stats unavailable")

type counterPair struct {
	up, down       uint64
	hasUp, hasDown bool
}

func (p counterPair) complete() bool { return p.hasUp && p.hasDown }

func xrayAPISocket(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Type() != os.ModeSocket || info.Mode().Perm()&0077 != 0 || !recoveryOwned(info) {
		return nil, os.ErrPermission
	}
	return info, nil
}

// QueryStats is the read-only unary RPC of the pinned Xray engine. Its
// protobuf request has a filter at field 1 and a reset flag at field 2.
// The reset flag is always omitted. No caller selects the method or socket.
func xrayCounters(ctx context.Context, dir, pattern string) (map[string]counterPair, error) {
	if !strings.HasPrefix(pattern, "user>>>vu.") || len(pattern) > 256 {
		return nil, os.ErrInvalid
	}
	path := filepath.Join(dir, "users-api.sock")
	socket, err := xrayAPISocket(path)
	if err != nil {
		return nil, err
	}
	bounded, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	transport := &http.Transport{
		Protocols:              new(http.Protocols),
		DisableCompression:     true,
		MaxResponseHeaderBytes: 8 << 10,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
			if err != nil {
				return nil, err
			}
			current, err := xrayAPISocket(path)
			if err != nil || !os.SameFile(socket, current) {
				conn.Close()
				return nil, os.ErrPermission
			}
			deadline, _ := bounded.Deadline()
			if err := conn.SetDeadline(deadline); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		},
	}
	transport.Protocols.SetUnencryptedHTTP2(true)
	conn, err := transport.NewClientConn(bounded, "http", "xray:80")
	if err != nil {
		return nil, errors.Join(errXrayStatsUnavailable, bounded.Err())
	}
	defer conn.Close()

	message := append(make([]byte, 5, 5+len(pattern)+3), 0x0a)
	message = binary.AppendUvarint(message, uint64(len(pattern)))
	message = append(message, pattern...)
	binary.BigEndian.PutUint32(message[1:5], uint32(len(message)-5))
	request, err := http.NewRequestWithContext(bounded, http.MethodPost, "http://xray"+xrayStatsMethod, bytes.NewReader(message))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/grpc")
	request.Header.Set("TE", "trailers")
	request.Header.Set("Grpc-Timeout", "3S")
	response, err := conn.RoundTrip(request)
	if err != nil {
		return nil, errors.Join(errXrayStatsUnavailable, bounded.Err())
	}
	defer response.Body.Close()
	body, err := readXrayStats(response)
	if err != nil {
		return nil, errors.Join(err, bounded.Err())
	}
	current, err := xrayAPISocket(path)
	if err != nil || !os.SameFile(socket, current) {
		return nil, os.ErrPermission
	}
	return decodeXrayStats(body, pattern)
}

func readXrayStats(response *http.Response) ([]byte, error) {
	contentType := response.Header.Get("Content-Type")
	encoding := response.Header.Get("Grpc-Encoding")
	if response.ProtoMajor != 2 || response.StatusCode != http.StatusOK ||
		(contentType != "application/grpc" && contentType != "application/grpc+proto") ||
		(encoding != "" && encoding != "identity") || response.Header.Get("Grpc-Status") != "" {
		return nil, errXrayStatsUnavailable
	}
	var header [5]byte
	if _, err := io.ReadFull(response.Body, header[:]); err != nil || header[0] != 0 {
		return nil, errXrayStatsUnavailable
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > xrayStatsLimit {
		return nil, errXrayStatsUnavailable
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(response.Body, body); err != nil {
		return nil, errXrayStatsUnavailable
	}
	// A successful unary result has one message and a terminal grpc-status.
	// Consume END_STREAM before checking the HTTP/2 trailers.
	if _, err := io.ReadFull(response.Body, header[:1]); err != io.EOF {
		return nil, errXrayStatsUnavailable
	}
	if status := response.Trailer.Values("Grpc-Status"); len(status) != 1 || status[0] != "0" {
		return nil, errXrayStatsUnavailable
	}
	return body, nil
}

func decodeXrayStats(body []byte, pattern string) (map[string]counterPair, error) {
	result := make(map[string]counterPair)
	for len(body) != 0 {
		if body[0] != 0x0a { // QueryStatsResponse.stat, field 1 (bytes)
			return nil, os.ErrInvalid
		}
		stat, rest, ok := xrayProtoBytes(body[1:])
		if !ok {
			return nil, os.ErrInvalid
		}
		body = rest
		name, value, err := decodeXrayStat(stat)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(name, pattern) {
			continue
		}
		user, _ := strings.CutPrefix(name, "user>>>")
		label, direction, ok := strings.Cut(user, ">>>traffic>>>")
		if !ok || label == "" {
			continue
		}
		pair := result[label]
		switch direction {
		case "uplink":
			if pair.hasUp {
				return nil, os.ErrInvalid
			}
			pair.up, pair.hasUp = value, true
		case "downlink":
			if pair.hasDown {
				return nil, os.ErrInvalid
			}
			pair.down, pair.hasDown = value, true
		default:
			continue
		}
		result[label] = pair
	}
	return result, nil
}

func decodeXrayStat(stat []byte) (string, uint64, error) {
	var name string
	var value uint64
	var valuePresent bool
	for len(stat) != 0 {
		tag := stat[0]
		stat = stat[1:]
		switch {
		case tag == 0x0a && name == "": // Stat.name, field 1 (bytes)
			raw, rest, ok := xrayProtoBytes(stat)
			if !ok || len(raw) == 0 || len(raw) > 256 {
				return "", 0, os.ErrInvalid
			}
			name, stat = string(raw), rest
		case tag == 0x10 && !valuePresent: // Stat.value, field 2 (int64)
			raw, size := binary.Uvarint(stat)
			if size <= 0 || raw > math.MaxInt64 {
				return "", 0, os.ErrInvalid
			}
			value, valuePresent, stat = raw, true, stat[size:]
		default:
			return "", 0, os.ErrInvalid
		}
	}
	if name == "" {
		return "", 0, os.ErrInvalid
	}
	// The protobuf default for the omitted integer is a present zero.
	return name, value, nil
}

func xrayProtoBytes(wire []byte) (value, rest []byte, ok bool) {
	size, n := binary.Uvarint(wire)
	if n <= 0 || size > uint64(len(wire)-n) {
		return nil, nil, false
	}
	end := n + int(size)
	return wire[n:end], wire[end:], true
}
