// Package sleep implements the Go side of the sleep and wake route options: it detects routes without players
// (sleep, which sends route.idle) and writes the wake configuration for HAProxy's sleep.lua, which holds players
// while a server is down and sends route.wake. Like all webhooks, both events are sent by HAProxy.
package sleep

import (
	"context"
	"encoding/binary"
	"net"
	"time"
)

// proxyLocal is a PROXY protocol v2 header with the LOCAL command: the probe's own connection.
var proxyLocal = []byte("\r\n\r\n\x00\r\nQUIT\n\x20\x00\x00\x00")

// Ping reports whether the Minecraft server at backend ("host:port") answers a server list ping within
// timeout. host is sent in the handshake. With proxy, a PROXY protocol header is sent first, as HAProxy does
// for player connections with --use-proxy-protocol.
func Ping(ctx context.Context, backend, host string, proxy bool, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", backend)
	if err != nil {
		return false
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	_, portStr, _ := net.SplitHostPort(backend)
	port, _ := net.LookupPort("tcp", portStr)

	var msg []byte
	if proxy {
		msg = append(msg, proxyLocal...)
	}
	var hs []byte
	hs = appendVarint(hs, 0)   // packet id: handshake
	hs = appendVarint(hs, 767) // protocol; any version gets a status response
	hs = appendVarint(hs, len(host))
	hs = append(hs, host...)
	hs = binary.BigEndian.AppendUint16(hs, uint16(port))
	hs = appendVarint(hs, 1) // next state: status
	msg = appendVarint(msg, len(hs))
	msg = append(msg, hs...)
	msg = append(msg, 1, 0) // status request
	if _, err := c.Write(msg); err != nil {
		return false
	}
	var b [1]byte
	n, _ := c.Read(b[:])
	return n == 1
}

func appendVarint(b []byte, v int) []byte {
	u := uint32(v)
	for u&^0x7F != 0 {
		b = append(b, byte(u&0x7F|0x80))
		u >>= 7
	}
	return append(b, byte(u))
}
