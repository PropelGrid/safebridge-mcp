package mcp2026

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/propelgrid/safebridge-mcp/internal/model"
)

var errPrivateAddress = errors.New("the address is not on the public internet")

// Ranges that Go does not already count as private but that never belong to a public API.
var notPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"168.63.129.16/32",                                     // Azure's internal service address
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", // some of these carry an IPv4 address inside
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

var globalIPv6 = netip.MustParsePrefix("2000::/3") // everything else in IPv6 is reserved, local or a translation

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	return (ip.Is4() || globalIPv6.Contains(ip)) && ip.IsGlobalUnicast() && !ip.IsPrivate() && !slices.ContainsFunc(notPublic, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// onlyUpstreamVariables stops a configuration someone else wrote from sending our own environment, such as
// SAFEBRIDGE_AUTH_TOKEN, to an address they chose.
func onlyUpstreamVariables(upstreams map[string]model.Upstream) error {
	for name, u := range upstreams {
		values := []string{u.BaseURL}
		for _, m := range []map[string]string{u.Headers, u.Servers, u.Query} {
			values = slices.AppendSeq(values, maps.Values(m))
		}
		for _, v := range values {
			for _, ref := range envRef.FindAllStringSubmatch(v, -1) {
				if !strings.HasPrefix(ref[1], "UPSTREAM_") {
					return fmt.Errorf("upstreams.%s uses ${%s}; with --public-upstreams-only, variable names must start with UPSTREAM_", name, ref[1])
				}
			}
		}
	}
	return nil
}

// PublicOnly keeps calls away from private networks, for hosting catalogs that other people configure. It checks the
// address a connection really goes to, so a DNS name that points inside, or changes its mind, does not help.
func (e *Executor) PublicOnly() {
	d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !isPublic(ap.Addr()) {
			return errPrivateAddress
		}
		return nil
	}}
	for _, c := range []*http.Client{e.client, e.writes} {
		t := c.Transport.(*http.Transport)
		t.DialContext, t.Proxy = d.DialContext, nil // a proxy would do the lookup itself
	}
}
