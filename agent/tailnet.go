package main

import (
	"context"
	"log"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
	"tailscale.com/types/key"
)

// tailnet wraps a userspace tsnet node and its local API client.
type tailnet struct {
	srv  *tsnet.Server
	lc   *local.Client
	addr []string // this node's tailnet addresses, captured once up
}

// newTailnet builds (but does not start) a tsnet node from config.
func newTailnet(cfg config) *tailnet {
	s := &tsnet.Server{
		Hostname:  cfg.Hostname,
		AuthKey:   cfg.AuthKey,
		Ephemeral: cfg.Ephemeral,
		// UserLogf carries operator-facing messages (login URL, state changes).
		UserLogf: log.Printf,
	}
	if cfg.ControlURL != "" {
		s.ControlURL = cfg.ControlURL
	}
	if cfg.StateDir != "" {
		s.Dir = cfg.StateDir
	}
	if cfg.Verbose {
		// Logf is the verbose backend logger; left nil it discards output.
		s.Logf = log.Printf
	}
	return &tailnet{srv: s}
}

// Start brings the node up on the tailnet and binds the local API client.
// It blocks until the node is registered and has an address, or ctx is done.
func (t *tailnet) Start(ctx context.Context) error {
	status, err := t.srv.Up(ctx)
	if err != nil {
		return err
	}
	lc, err := t.srv.LocalClient()
	if err != nil {
		return err
	}
	t.lc = lc
	for _, ip := range status.TailscaleIPs {
		t.addr = append(t.addr, ip.String())
	}
	return nil
}

// Addresses returns this node's tailnet IP addresses.
func (t *tailnet) Addresses() []string {
	return t.addr
}

// Dial opens a connection to address over the tailnet, so traffic is routed
// through the mesh rather than the host network. Used by the /ssh bridge.
func (t *tailnet) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	return t.srv.Dial(ctx, network, address)
}

// Close shuts the node down and deregisters it (if ephemeral).
func (t *tailnet) Close() error {
	if t.srv == nil {
		return nil
	}
	return t.srv.Close()
}

// peer is the public, JSON-facing view of a single tailnet node.
type peer struct {
	ID               string   `json:"id,omitempty"`
	Hostname         string   `json:"hostname"`
	DNSName          string   `json:"dnsName,omitempty"`
	OS               string   `json:"os,omitempty"`
	OSVersion        string   `json:"osVersion,omitempty"`
	TailscaleVersion string   `json:"tailscaleVersion,omitempty"`
	Online           bool     `json:"online"`
	LastSeen         string   `json:"lastSeen,omitempty"` // RFC3339; control reports it only when offline
	Addresses        []string `json:"addresses"`          // tailnet IPs
	Endpoints        []string `json:"endpoints"`          // direct ip:port endpoints
	Relay            string   `json:"relay,omitempty"`    // DERP region in use
}

// peersResponse is the body returned by GET /peers.
type peersResponse struct {
	CollectedAt string `json:"collectedAt"`
	Self        *peer  `json:"self,omitempty"`
	PeerCount   int    `json:"peerCount"`
	Peers       []peer `json:"peers"`
}

// Peers reads the current tailnet status and projects it into the API shape.
func (t *tailnet) Peers(ctx context.Context) (*peersResponse, error) {
	status, err := t.lc.Status(ctx)
	if err != nil {
		return nil, err
	}

	resp := &peersResponse{
		CollectedAt: time.Now().UTC().Format(time.RFC3339),
		Peers:       make([]peer, 0, len(status.Peer)),
	}

	if status.Self != nil {
		self := t.toPeer(ctx, status.Self)
		// Our own version is always known from the local status.
		if self.TailscaleVersion == "" {
			self.TailscaleVersion = status.Version
		}
		resp.Self = &self
	}

	for _, ps := range status.Peer {
		resp.Peers = append(resp.Peers, t.toPeer(ctx, ps))
	}
	sort.Slice(resp.Peers, func(i, j int) bool {
		if resp.Peers[i].Hostname != resp.Peers[j].Hostname {
			return resp.Peers[i].Hostname < resp.Peers[j].Hostname
		}
		return resp.Peers[i].ID < resp.Peers[j].ID
	})
	resp.PeerCount = len(resp.Peers)
	return resp, nil
}

// toPeer converts a single tsnet PeerStatus into our public peer shape.
func (t *tailnet) toPeer(ctx context.Context, ps *ipnstate.PeerStatus) peer {
	tsVersion, osVersion := t.peerHostinfo(ctx, ps.PublicKey)
	p := peer{
		ID:               string(ps.ID),
		Hostname:         ps.HostName,
		DNSName:          strings.TrimSuffix(ps.DNSName, "."),
		OS:               ps.OS,
		OSVersion:        osVersion,
		Online:           ps.Online,
		Relay:            ps.Relay,
		Addresses:        addrsToStrings(ps.TailscaleIPs),
		Endpoints:        append([]string(nil), ps.Addrs...),
		TailscaleVersion: tsVersion,
	}
	if !ps.LastSeen.IsZero() {
		p.LastSeen = ps.LastSeen.UTC().Format(time.RFC3339)
	}
	return p
}

// peerHostinfo best-effort resolves a peer's tailscale client version and OS
// version (e.g. "17.4.1" for iOS, "14.4" for macOS) - neither is carried by the
// status map directly. Both come off the same Hostinfo, so one WhoIs lookup
// serves both fields; either return is "" when unavailable.
func (t *tailnet) peerHostinfo(ctx context.Context, nodeKey key.NodePublic) (tsVersion, osVersion string) {
	if nodeKey.IsZero() {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	who, err := t.lc.WhoIsNodeKey(ctx, nodeKey)
	if err != nil || who == nil || who.Node == nil {
		return "", ""
	}
	hi := who.Node.Hostinfo
	if !hi.Valid() {
		return "", ""
	}
	return hi.IPNVersion(), hi.OSVersion()
}

// dnsRecord is one static MagicDNS record (dns.extra_records in Headscale).
type dnsRecord struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// dnsResponse is the body returned by GET /dns: the DNS configuration the
// control plane pushes to this node, which is the tailnet's effective
// `dns:` block. Headscale 0.26 - 0.29 has no REST endpoint for it, but every
// node receives it in its network map.
type dnsResponse struct {
	CollectedAt string   `json:"collectedAt"`
	MagicDNS    bool     `json:"magicDNS"`
	BaseDomain  string   `json:"baseDomain"`
	Nameservers []string `json:"nameservers"`
	// OverrideLocalDNS is true when the global nameservers replace a node's
	// own resolvers (sent as Resolvers) rather than backing them up (sent as
	// FallbackResolvers), i.e. Headscale's dns.override_local_dns.
	OverrideLocalDNS bool                `json:"overrideLocalDNS"`
	SplitDNS         map[string][]string `json:"splitDNS"`
	SearchDomains    []string            `json:"searchDomains"`
	ExtraRecords     []dnsRecord         `json:"extraRecords"`
	CertDomains      []string            `json:"certDomains"`
}

// DNS reads the control-pushed DNS config plus the tailnet's MagicDNS state.
func (t *tailnet) DNS(ctx context.Context) (*dnsResponse, error) {
	cfg, err := t.lc.DNSConfig(ctx)
	if err != nil {
		return nil, err
	}
	status, err := t.lc.Status(ctx)
	if err != nil {
		return nil, err
	}

	resp := &dnsResponse{
		CollectedAt:   time.Now().UTC().Format(time.RFC3339),
		MagicDNS:      cfg.Proxied,
		Nameservers:   []string{},
		SplitDNS:      map[string][]string{},
		SearchDomains: append([]string{}, cfg.Domains...),
		ExtraRecords:  []dnsRecord{},
		CertDomains:   append([]string{}, cfg.CertDomains...),
	}
	if status.CurrentTailnet != nil {
		resp.BaseDomain = status.CurrentTailnet.MagicDNSSuffix
		resp.MagicDNS = resp.MagicDNS || status.CurrentTailnet.MagicDNSEnabled
	}
	for _, r := range cfg.Resolvers {
		if r != nil && r.Addr != "" {
			resp.Nameservers = append(resp.Nameservers, r.Addr)
		}
	}
	resp.OverrideLocalDNS = len(resp.Nameservers) > 0
	for _, r := range cfg.FallbackResolvers {
		if r != nil && r.Addr != "" {
			resp.Nameservers = append(resp.Nameservers, r.Addr)
		}
	}
	for suffix, resolvers := range cfg.Routes {
		suffix = strings.TrimSuffix(suffix, ".")
		// Headscale adds a route for the base domain (and its reverse zones)
		// with no resolvers so MagicDNS answers them; those aren't split DNS.
		if len(resolvers) == 0 {
			continue
		}
		addrs := make([]string, 0, len(resolvers))
		for _, r := range resolvers {
			if r != nil && r.Addr != "" {
				addrs = append(addrs, r.Addr)
			}
		}
		resp.SplitDNS[suffix] = addrs
	}
	for _, rec := range cfg.ExtraRecords {
		typ := rec.Type
		if typ == "" {
			typ = "A"
			if ip, err := netip.ParseAddr(rec.Value); err == nil && ip.Is6() {
				typ = "AAAA"
			}
		}
		resp.ExtraRecords = append(resp.ExtraRecords, dnsRecord{
			Name:  strings.TrimSuffix(rec.Name, "."),
			Type:  typ,
			Value: rec.Value,
		})
	}
	sort.Strings(resp.SearchDomains)
	sort.Slice(resp.ExtraRecords, func(i, j int) bool {
		return resp.ExtraRecords[i].Name < resp.ExtraRecords[j].Name
	})
	return resp, nil
}

func addrsToStrings(addrs []netip.Addr) []string {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.String())
	}
	return out
}
