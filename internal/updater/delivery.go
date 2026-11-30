package updater

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/vioira/viorka-agent/internal/network"
	v1 "github.com/vioira/viorka-agent/protocol/v1"
)

// Probe the running helper. A managed update can replace the child while its
// installer-provided supervisor remains an older executable.
func SupportsDelivery(ctx context.Context) bool {
	// This launcher mode was introduced after delivery v1 support.
	if DirectService() {
		return true
	}
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	output, err := exec.CommandContext(bounded, "/proc/"+strconv.Itoa(os.Getppid())+"/exe", "update-supervisor", "--delivery").Output()
	return err == nil && strings.TrimSpace(string(output)) == v1.UpdateDeliveryCapability
}

var errUpdateRedirect = errors.New("untrusted release redirect")
var errUpdateAddress = errors.New("update proxy must resolve to public addresses")
var errAssetTooLarge = errors.New("release asset too large")

type assetHTTPError int

func (s assetHTTPError) Error() string { return "release asset HTTP " + strconv.Itoa(int(s)) }

func downloadFailure(stage string, err error) *v1.UpdateDiagnostic {
	d := &v1.UpdateDiagnostic{Stage: stage, Reason: "network"}
	var httpErr assetHTTPError
	var dns *net.DNSError
	var networkErr net.Error
	var cert *tls.CertificateVerificationError
	var disk *os.PathError
	switch {
	case errors.As(err, &httpErr):
		d.Reason = "http"
		code := uint64(httpErr)
		d.HttpStatus = &code
	case errors.Is(err, errUpdateAddress):
		d.Reason = "address"
	case errors.Is(err, errUpdateRedirect):
		d.Reason = "redirect"
	case errors.Is(err, errAssetTooLarge):
		d.Reason = "too_large"
	case errors.As(err, &networkErr) && networkErr.Timeout():
		d.Reason = "timeout"
	case errors.As(err, &dns):
		d.Reason = "dns"
	case errors.As(err, &cert):
		d.Reason = "tls"
	case errors.As(err, &disk):
		d.Reason = "io"
	}
	return d
}

// Resolve once per dial and connect to a validated IP, including redirects.
// TLS still verifies the hostname from the original request.
func proxyTransport(transport *http.Transport, dns *network.DNS, prefix string) func(*http.Request, []*http.Request) error {
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, networkName, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := dns.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errUpdateAddress
		}
		for _, item := range ips {
			ip, ok := netip.AddrFromSlice(item.IP)
			if !ok || item.Zone != "" || !v1.PublicProbeIP(ip) {
				return nil, errUpdateAddress
			}
		}
		dialer := net.Dialer{Timeout: 10 * time.Second}
		for _, item := range ips {
			var conn net.Conn
			conn, err = dialer.DialContext(ctx, networkName, net.JoinHostPort(item.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, err
	}
	origin, _ := url.Parse(prefix)
	return func(req *http.Request, via []*http.Request) error {
		if len(via) <= 3 && req.URL.Scheme == "https" && req.URL.User == nil && req.URL.Host == origin.Host {
			return nil
		}
		return releaseRedirect(req, via)
	}
}

type preparationFailure struct{ detail *v1.UpdateDiagnostic }

func (e preparationFailure) Error() string { return e.detail.Stage + ": " + e.detail.Reason }
func failedAt(stage, reason string) error {
	return preparationFailure{&v1.UpdateDiagnostic{Stage: stage, Reason: reason}}
}
func (r receipt) fail(dir, phase, stage, reason string) error {
	r.Diagnostic = &v1.UpdateDiagnostic{Stage: stage, Reason: reason}
	return r.save(dir, phase)
}
