package tools

import (
	"context"
	"errors"
	"net"
	"syscall"
)

// DialChecked applies the outbound address policy to the resolved socket address.
// The transport still verifies the TLS identity against the original service DNS.
func DialChecked(ctx context.Context, network, address string) (net.Conn, error) {
	d := net.Dialer{Control: func(_, addr string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(addr)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || isBlockedIP(ip) {
			return errors.New("blocked outbound address")
		}
		return nil
	}}
	return d.DialContext(ctx, network, address)
}
