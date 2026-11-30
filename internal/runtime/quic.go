package runtime

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	v1 "github.com/vioira/viorka-agent/protocol/v1"
	"golang.org/x/net/quic"
)

// The administrator provisions this directory locally. Only a validated alias
// crosses the wire. The engine reads the same files as the preflight check.
func certificateDirectory() string {
	if dir := os.Getenv("VIORKA_ENGINE_TLS_DIR"); filepath.IsAbs(dir) {
		return dir
	}
	return "/etc/viorka-agent/certificates"
}

func SupportsQUIC() bool {
	info, err := os.Lstat(certificateDirectory())
	if err != nil || !info.IsDir() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 {
		return false
	}
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0"} {
		conn, err := net.ListenPacket("udp", addr)
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

func certificatePaths(id string) (string, string) {
	dir := filepath.Join(certificateDirectory(), id)
	return filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
}

func readCertificateFile(path string, private bool) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 || private && info.Mode().Perm()&0077 != 0 {
		return nil, os.ErrPermission
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const limit = 128 << 10
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(b) > limit {
		return nil, os.ErrInvalid
	}
	return b, err
}

func validateCertificate(s *v1.EngineService) error {
	cert, key := certificatePaths(s.CertificateID)
	for _, dir := range []string{certificateDirectory(), filepath.Dir(cert)} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || !recoveryOwned(info) || info.Mode().Perm()&0022 != 0 {
			return os.ErrPermission
		}
	}
	chain, err := readCertificateFile(cert, false)
	if err != nil {
		return err
	}
	secret, err := readCertificateFile(key, true)
	if err != nil {
		return err
	}
	pair, err := tls.X509KeyPair(chain, secret)
	if err != nil {
		return err
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	for _, raw := range pair.Certificate[1:] {
		interm, err := x509.ParseCertificate(raw)
		if err != nil {
			return err
		}
		pool.AddCert(interm)
	}
	_, err = leaf.Verify(x509.VerifyOptions{DNSName: s.ServerName, Intermediates: pool})
	return err
}

func quicInbound(engine string, s *v1.EngineService) map[string]any {
	cert, key := certificatePaths(s.CertificateID)
	if engine == "xray" {
		return map[string]any{"tag": s.ID, "listen": s.ListenHost, "port": s.ListenPort, "protocol": "hysteria",
			"settings":       map[string]any{"version": 2, "users": []any{map[string]any{"auth": s.Password}}},
			"streamSettings": map[string]any{"network": "hysteria", "hysteriaSettings": map[string]any{"version": 2}, "security": "tls", "tlsSettings": map[string]any{"alpn": []string{"h3"}, "certificates": []any{map[string]any{"certificateFile": cert, "keyFile": key}}}}}
	}
	user := map[string]any{"password": s.Password}
	if s.Protocol == "tuic" {
		user["uuid"] = s.Uuid
	}
	return map[string]any{"tag": s.ID, "type": s.Protocol, "listen": s.ListenHost, "listen_port": s.ListenPort, "users": []any{user}, "tls": map[string]any{"enabled": true, "server_name": s.ServerName, "alpn": []string{"h3"}, "certificate_path": cert, "key_path": key}}
}

func checkQUIC(ctx context.Context, host string, s *v1.EngineService) error {
	return dialQUIC(ctx, host, s.ListenPort, &tls.Config{MinVersion: tls.VersionTLS13, ServerName: s.ServerName, NextProtos: []string{"h3"}})
}

func dialQUIC(ctx context.Context, host string, port uint64, config *tls.Config) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ip := net.ParseIP(host)
	if ip == nil {
		return errors.New("invalid listen address")
	}
	network, local := "udp4", "127.0.0.1:0"
	if ip.To4() == nil {
		network, local = "udp6", "[::]:0"
	} else if !ip.IsLoopback() {
		local = "0.0.0.0:0"
	}
	endpoint, err := quic.Listen(network, local, nil)
	if err != nil {
		return err
	}
	defer func() { cancel(); endpoint.Close(ctx) }()
	conn, err := endpoint.Dial(ctx, network, net.JoinHostPort(host, strconv.FormatUint(port, 10)), &quic.Config{TLSConfig: config})
	if err == nil {
		conn.Abort(nil)
	}
	return err
}
