// Package machine names the machine at the other end of a request, in a way
// the machine cannot choose. Tokens and management logins are tied to it.
package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

// Local is git-broker's own host.
const Local = "local"

// Namer names machines.
type Namer struct {
	http *http.Client // nil: go by address
}

// ByAddress names a machine by its IP address. That suits containers on
// git-broker's own host, where each has an address of its own.
func ByAddress() Namer { return Namer{} }

// ByTailscale names a machine by its Tailscale device ID, which it asks the
// local tailscaled for. It is refused if it is not on the tailnet.
func ByTailscale(socket string) Namer {
	return Namer{http: &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		}},
	}}
}

// Name returns the name for a request's RemoteAddr. Forwarding headers are
// never read, since a client can write them.
func (n Namer) Name(ctx context.Context, remoteAddr string) (string, error) {
	addr, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return "", fmt.Errorf("client address: %w", err)
	}

	ip := addr.Addr().Unmap()
	if ip.IsLoopback() {
		return Local, nil
	}

	if n.http == nil {
		return ip.String(), nil
	}

	asked := netip.AddrPortFrom(ip, addr.Port()).String()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://local-tailscaled.sock/localapi/v0/whois?addr="+url.QueryEscape(asked), http.NoBody)
	if err != nil {
		return "", fmt.Errorf("tailscale: %w", err)
	}

	res, err := n.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("tailscale: %w", err)
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("tailscale does not know %s: %s", ip, res.Status)
	}

	var who struct {
		Node struct {
			StableID string `json:"StableID"` //nolint:tagliatelle // Tailscale's name
		} `json:"Node"` //nolint:tagliatelle // Tailscale's name
	}
	if err = json.NewDecoder(res.Body).Decode(&who); err != nil {
		return "", fmt.Errorf("tailscale: %w", err)
	}

	if who.Node.StableID == "" {
		return "", errors.New("tailscale named no device")
	}

	return who.Node.StableID, nil
}
