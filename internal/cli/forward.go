package cli

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

func localReceiver(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Scheme != "http" && u.Scheme != "https" || strings.ContainsAny(raw, "?#\\") || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && port > 0 && strings.EqualFold(u.Host, net.JoinHostPort(host, u.Port()))
}

// Never use a proxy or DNS for local webhook payloads. Keep localhost as the
// HTTP host and TLS verification name, but dial only numeric loopback addresses.
func forwardingClient() *http.Client {
	c := boundedHTTP()
	transport := c.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(true)
	transport.DisableKeepAlives = true
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		d := net.Dialer{}
		switch strings.ToLower(host) {
		case "localhost":
			conn, err := d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
			if err == nil {
				return conn, nil
			}
			return d.DialContext(ctx, network, net.JoinHostPort("::1", port))
		case "127.0.0.1", "::1":
			return d.DialContext(ctx, network, address)
		default:
			return nil, errors.New("non-local receiver refused")
		}
	}
	return c
}
