module github.com/vioira/viorka-agent

go 1.26.0

require (
	github.com/apernet/hysteria/extras/v2 v2.14.1
	github.com/coder/websocket v1.8.14
	github.com/ebitengine/purego v0.11.3
	github.com/google/nftables v0.3.0
	github.com/mdlayher/netlink v1.7.3-0.20250113171957-fbb4dce95f42
	github.com/mdlayher/socket v0.5.0
	golang.org/x/net v0.62.0
	golang.org/x/sys v0.49.0
)

require (
	github.com/google/go-cmp v0.6.0 // indirect
	golang.org/x/crypto v0.58.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/text v0.43.0 // indirect
)

// extras/obfs does not import core. Ignore the upstream workspace placeholder.
exclude github.com/apernet/hysteria/core/v2 v2.0.0-00010101000000-000000000000
