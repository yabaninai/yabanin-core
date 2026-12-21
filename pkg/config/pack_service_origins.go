package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
)

const (
	packServiceAllowedOriginsEnv = "YABANIN_PACK_SERVICE_ALLOWED_ORIGINS"
	maxAllowedOrigins            = 256
)

// PackServiceAllowedOrigins is the startup snapshot of
// YABANIN_PACK_SERVICE_ALLOWED_ORIGINS: the exact https origins a binding may pin
// although the generic SSRF guard refuses their address, such as a loopback
// fixture or an internal service. An entry admits one host and one port only,
// and only an IP-literal entry ever waives the reserved-range verdict.
type PackServiceAllowedOrigins struct {
	dials map[string]struct{}
}

// PackServiceAllowedOrigins reads the setting once for a startup snapshot. An
// unset setting admits no origin.
func (Gateway) PackServiceAllowedOrigins() (PackServiceAllowedOrigins, error) {
	return ParsePackServiceAllowedOrigins(os.Getenv(packServiceAllowedOriginsEnv))
}

// ParsePackServiceAllowedOrigins validates every comma-separated entry as an exact
// https origin. A blank setting admits none; a blank entry is refused.
func ParsePackServiceAllowedOrigins(raw string) (PackServiceAllowedOrigins, error) {
	if raw == "" {
		return PackServiceAllowedOrigins{}, nil
	}
	if strings.Count(raw, ",") >= maxAllowedOrigins {
		return PackServiceAllowedOrigins{}, fmt.Errorf("%s exceeds the limit of %d origins", packServiceAllowedOriginsEnv, maxAllowedOrigins)
	}
	out := PackServiceAllowedOrigins{dials: make(map[string]struct{})}
	for entry := range strings.SplitSeq(raw, ",") {
		u, err := parseListedOrigin(strings.TrimSpace(entry))
		if err != nil {
			return PackServiceAllowedOrigins{}, fmt.Errorf("%s: %q: %w", packServiceAllowedOriginsEnv, entry, err)
		}
		out.dials[serviceOriginDial(u)] = struct{}{}
	}
	return out, nil
}

func parseListedOrigin(entry string) (*url.URL, error) {
	switch {
	case entry == "":
		return nil, errors.New("expected an origin")
	case strings.Contains(entry, "*"):
		return nil, errors.New("wildcard origin forbidden")
	}
	return parseServiceOrigin(entry)
}

// AdmitsDial reports whether the host:port a transport is about to dial is a
// listed origin. The snapshot is fixed when it is parsed; nothing is re-read.
func (o PackServiceAllowedOrigins) AdmitsDial(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return o.has(net.JoinHostPort(serviceHostKey(host), port))
}

// AdmitsLiteralDial reports whether addr is a listed origin whose host is an IP
// literal: the one dial a transport may hand to a dialer that waives the
// reserved-range verdict. A listed DNS name never qualifies, because its answer
// can rebind; it keeps the guarded dialer like any other name.
func (o PackServiceAllowedOrigins) AdmitsLiteralDial(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && net.ParseIP(host) != nil && o.AdmitsDial(addr)
}

func (o PackServiceAllowedOrigins) has(dial string) bool {
	_, ok := o.dials[dial]
	return ok
}

// literalOriginDial is the dial address of an origin whose host is an IP literal;
// every such origin is refused unless it is listed.
func literalOriginDial(origin string) (string, bool) {
	u, err := url.Parse(origin)
	if err != nil {
		return "", false
	}
	if _, err := netip.ParseAddr(u.Hostname()); err != nil {
		return "", false
	}
	return serviceOriginDial(u), true
}

// serviceOriginDial is the address a transport dials for a validated origin.
func serviceOriginDial(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(serviceHostKey(u.Hostname()), port)
}

// serviceHostKey spells a hostname and the same host inside a dialed address
// alike: lower-cased, with an IP literal in netip's canonical form.
func serviceHostKey(host string) string {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.String()
	}
	return strings.ToLower(host)
}
