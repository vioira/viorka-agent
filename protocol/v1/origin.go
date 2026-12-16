package v1

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

const OriginMigrationCapability = "panel.origin.v1"
const OriginRefreshCloseCode = 4002

var panelDNSName = idna.New(idna.MapForLookup(), idna.BidiRule(), idna.VerifyDNSLength(true))

// PanelOrigin returns the installer- and browser-compatible HTTPS origin for
// activation. When verifying a challenge, only check validity. Never change the
// bytes of the origin bound to the signature or the local identity.
func PanelOrigin(value string) (string, bool) {
	return panelOrigin(value, "https", 443)
}

// LoopbackOrigin is for local Panel development only, never Agent transport.
func LoopbackOrigin(value string) (string, bool) {
	return panelOrigin(value, "http", 80)
}

func panelOrigin(value, scheme string, defaultPort uint64) (string, bool) {
	if len(value) > 2048 || strings.ContainsRune(value, '\uFEFF') {
		return "", false
	}
	u, err := url.Parse(value)
	if err != nil || value != scheme+"://"+u.Host || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	port := ""
	if raw := u.Port(); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
		if n != defaultPort {
			port = ":" + strconv.FormatUint(n, 10)
		}
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return "", false
		}
		host = ip.String()
		// Browsers serialize mapped IPv4 as hex. The shell installer also
		// accepts only hex and colons inside brackets.
		if ip.Is4In6() {
			b := ip.As16()
			host = fmt.Sprintf("::ffff:%x:%x", binary.BigEndian.Uint16(b[12:14]), binary.BigEndian.Uint16(b[14:16]))
		}
		host = "[" + host + "]"
	} else {
		// Remove exactly one root separator before IDNA length validation.
		input := strings.TrimSuffix(strings.NewReplacer("。", ".", "．", ".", "｡", ".").Replace(host), ".")
		host, err = panelDNSName.ToASCII(input)
		if err != nil || host == "" || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
			return "", false
		}
		// A numeric final label invokes the browser's legacy IPv4 parser.
		// Reject ambiguous forms such as 127.1, octal and hexadecimal hosts.
		last := host[strings.LastIndexByte(host, '.')+1:]
		if strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x") && strings.Trim(last[2:], "0123456789abcdef") == "" {
			if ip, err := netip.ParseAddr(input); err != nil || !ip.Is4() {
				return "", false
			}
		}
	}
	if scheme == "http" && host != "localhost" {
		ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
		if err != nil || !ip.IsLoopback() {
			return "", false
		}
	}
	return scheme + "://" + host + port, true
}
