package trafficevents

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	flowproto "github.com/netbirdio/netbird/flow/proto"
	resourceTypes "github.com/netbirdio/netbird/management/server/networks/resources/types"
	nbpeer "github.com/netbirdio/netbird/management/server/peer"
	"github.com/netbirdio/netbird/management/server/types"
	"github.com/netbirdio/netbird/route"
)

const (
	snapshotTTL = 30 * time.Second
	// minReload stops a burst of unknown peer IDs from reloading the account
	// on every stream.
	minReload = 2 * time.Second
	// maxClientIDLen caps the IDs the client reports, which are stored as text.
	maxClientIDLen = 128

	typeUnknown = "TYPE_UNKNOWN"
	typeStart   = "TYPE_START"
	typeEnd     = "TYPE_END"
	typeDrop    = "TYPE_DROP"

	endpointUnknown  = "UNKNOWN"
	endpointPeer     = "PEER"
	endpointHost     = "HOST_RESOURCE"
	endpointSubnet   = "SUBNET_RESOURCE"
	endpointDomain   = "DOMAIN_RESOURCE"
	endpointRoute    = "ROUTE"
	connectionP2P    = "P2P"
	connectionRouted = "ROUTED"
)

// AccountSource loads an account with its peers, users, policies, resources and routes.
type AccountSource interface {
	GetAccount(ctx context.Context, accountID string) (*types.Account, error)
}

// snapshot is the part of an account enrichment needs, indexed for lookups.
type snapshot struct {
	loaded    time.Time
	dnsDomain string
	peers     map[string]*nbpeer.Peer
	peersByIP map[netip.Addr]*nbpeer.Peer
	groups    map[string][]string
	users     map[string]*types.User
	policies  map[string]policyRef
	resources map[string]*resourceTypes.NetworkResource
	routes    map[string]*route.Route
}

// policyRef names a policy by its internal ID, so the dashboard can link it.
type policyRef struct {
	id   string
	name string
}

// enricher resolves the IDs and addresses in a flow event to names, using a
// per-account snapshot that is reloaded at most every snapshotTTL.
type enricher struct {
	source           AccountSource
	defaultDNSDomain string
	now              func() time.Time

	mu        sync.Mutex
	snapshots map[string]*snapshot
	loads     singleflight.Group
}

func newEnricher(source AccountSource, defaultDNSDomain string) *enricher {
	return &enricher{
		source:           source,
		defaultDNSDomain: defaultDNSDomain,
		now:              time.Now,
		snapshots:        make(map[string]*snapshot),
	}
}

// account returns a fresh enough snapshot of the account.
func (e *enricher) account(ctx context.Context, accountID string) (*snapshot, error) {
	e.mu.Lock()
	s, ok := e.snapshots[accountID]
	e.mu.Unlock()
	if ok && e.now().Sub(s.loaded) < snapshotTTL {
		return s, nil
	}

	return e.reload(ctx, accountID)
}

// peer returns the account snapshot and the peer in it. A peer missing from a
// cached snapshot may have joined since, so the account is reloaded once.
func (e *enricher) peer(ctx context.Context, accountID, peerID string) (*snapshot, *nbpeer.Peer, error) {
	s, err := e.account(ctx, accountID)
	if err != nil {
		return nil, nil, err
	}
	if p, ok := s.peers[peerID]; ok {
		return s, p, nil
	}
	if e.now().Sub(s.loaded) < minReload {
		return s, nil, nil
	}
	if s, err = e.reload(ctx, accountID); err != nil {
		return nil, nil, err
	}
	return s, s.peers[peerID], nil
}

func (e *enricher) reload(ctx context.Context, accountID string) (*snapshot, error) {
	v, err, _ := e.loads.Do(accountID, func() (any, error) {
		acc, err := e.source.GetAccount(ctx, accountID)
		if err != nil {
			return nil, fmt.Errorf("load account %s: %w", accountID, err)
		}
		s := e.index(acc)
		e.mu.Lock()
		e.snapshots[accountID] = s
		e.mu.Unlock()
		return s, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*snapshot), nil
}

func (e *enricher) index(acc *types.Account) *snapshot {
	s := &snapshot{
		loaded:    e.now(),
		dnsDomain: e.defaultDNSDomain,
		peers:     make(map[string]*nbpeer.Peer, len(acc.Peers)),
		peersByIP: make(map[netip.Addr]*nbpeer.Peer, len(acc.Peers)),
		groups:    make(map[string][]string, len(acc.Peers)),
		users:     acc.Users,
		policies:  make(map[string]policyRef, 2*len(acc.Policies)),
		resources: make(map[string]*resourceTypes.NetworkResource, len(acc.NetworkResources)),
		routes:    make(map[string]*route.Route, len(acc.Routes)),
	}
	if acc.Settings != nil && acc.Settings.DNSDomain != "" {
		s.dnsDomain = acc.Settings.DNSDomain
	}
	for id, p := range acc.Peers {
		s.peers[id] = p
		if p.IP.IsValid() {
			s.peersByIP[p.IP.Unmap()] = p
		}
		if p.IPv6.IsValid() {
			s.peersByIP[p.IPv6] = p
		}
	}
	for id, g := range acc.Groups {
		for _, peerID := range g.Peers {
			s.groups[peerID] = append(s.groups[peerID], id)
		}
	}
	// Clients report the public IDs they were sent, so index by both.
	for _, p := range acc.Policies {
		ref := policyRef{id: p.ID, name: p.Name}
		s.policies[p.ID] = ref
		addPublicID(s.policies, p.PublicID, ref)
	}
	for _, r := range acc.NetworkResources {
		s.resources[r.ID] = r
		addPublicID(s.resources, r.PublicID, r)
	}
	for id, r := range acc.Routes {
		s.routes[string(id)] = r
		addPublicID(s.routes, r.PublicID, r)
	}
	return s
}

// toRow converts a reported event to a stored row. reporter is the peer the
// stream's token belongs to.
func (s *snapshot) toRow(accountID string, reporter *nbpeer.Peer, ev *flowproto.FlowEvent, receivedAt time.Time) *eventRow {
	f := ev.GetFlowFields()
	row := &eventRow{
		EventID:     eventID(ev.GetEventId()),
		AccountID:   accountID,
		WindowStart: ev.GetWindowStart().AsTime().UTC(),
		WindowEnd:   ev.GetWindowEnd().AsTime().UTC(),
		Timestamp:   ev.GetTimestamp().AsTime().UTC(),
		ReceivedAt:  receivedAt,
		FlowID:      eventID(f.GetFlowId()),
		ReporterID:  reporter.ID,
		Direction:   f.GetDirection().String(),
		Protocol:    int(f.GetProtocol()),
		Type:        f.GetType().String(),
		RxBytes:     clampInt64(f.GetRxBytes()),
		TxBytes:     clampInt64(f.GetTxBytes()),
		RxPackets:   clampInt64(f.GetRxPackets()),
		TxPackets:   clampInt64(f.GetTxPackets()),
		NumOfStarts: clampInt64(f.GetNumOfStarts()),
		NumOfEnds:   clampInt64(f.GetNumOfEnds()),
		NumOfDrops:  clampInt64(f.GetNumOfDrops()),
	}
	if ev.GetWindowStart() == nil {
		row.WindowStart = row.Timestamp
	}
	if ev.GetWindowEnd() == nil {
		row.WindowEnd = row.Timestamp
	}

	var srcPort, dstPort int
	if p := f.GetPortInfo(); p != nil {
		srcPort, dstPort = int(p.GetSourcePort()), int(p.GetDestPort())
	}
	if icmp := f.GetIcmpInfo(); icmp != nil {
		row.ICMPType, row.ICMPCode = int(icmp.GetIcmpType()), int(icmp.GetIcmpCode())
	}

	srcPeer := s.endpoint(&row.Source, f.GetSourceIp(), srcPort, f.GetSourceResourceId())
	dstPeer := s.endpoint(&row.Destination, f.GetDestIp(), dstPort, f.GetDestResourceId())

	row.ConnectionType = connectionP2P
	if row.Source.Type != endpointPeer || row.Destination.Type != endpointPeer {
		row.ConnectionType = connectionRouted
	}
	s.setUser(row, srcPeer, dstPeer, reporter)
	if ruleID := clientID(f.GetRuleId()); ruleID != "" {
		row.PolicyID = ruleID
		if ref, ok := s.policies[ruleID]; ok {
			row.PolicyID, row.PolicyName = ref.id, ref.name
		}
	}
	row.SearchText = searchText(row)
	return row
}

// endpoint fills one side of the flow and returns the peer it belongs to, if any.
func (s *snapshot) endpoint(ep *endpointColumns, rawIP []byte, port int, resourceID []byte) *nbpeer.Peer {
	ep.Type = endpointUnknown
	ep.Port = port
	addr, ok := netip.AddrFromSlice(rawIP)
	if ok {
		addr = addr.Unmap()
		ep.IP = addr.String()
		ep.Name = ep.IP
	}

	if p := s.peersByIP[addr]; ok && p != nil {
		ep.ID, ep.Type, ep.Name = p.ID, endpointPeer, p.Name
		ep.DNSLabel = p.FQDN(s.dnsDomain)
		ep.OS = peerOS(p)
		ep.CountryCode, ep.CityName = p.Location.CountryCode, p.Location.CityName
		return p
	}

	s.resource(ep, route.ResID(clientID(resourceID)))
	return nil
}

// resource names a non-peer endpoint from the route ID prefix the client
// attached: a network resource ID, or a classic route ID.
func (s *snapshot) resource(ep *endpointColumns, resID route.ResID) {
	if resID == "" {
		return
	}
	id := strings.SplitN(string(resID), ":", 2)[0]
	if r, ok := s.resources[id]; ok {
		ep.ID, ep.Name, ep.Type = r.ID, r.Name, resourceEndpointType(r.Type)
		if r.Type == resourceTypes.Domain {
			ep.DNSLabel = r.Domain
		}
		return
	}
	if r, ok := s.routes[id]; ok {
		ep.ID, ep.Type = string(r.ID), endpointRoute
		ep.Name = string(r.NetID)
		if r.Description != "" {
			ep.Name = string(r.NetID) + " - " + r.Description
		}
		return
	}
	ep.ID = id
}

func resourceEndpointType(t resourceTypes.NetworkResourceType) string {
	switch t {
	case resourceTypes.Host:
		return endpointHost
	case resourceTypes.Subnet:
		return endpointSubnet
	case resourceTypes.Domain:
		return endpointDomain
	default:
		return endpointUnknown
	}
}

// setUser attributes the flow to the owner of the source peer, falling back to
// the destination peer and then the reporter.
func (s *snapshot) setUser(row *eventRow, candidates ...*nbpeer.Peer) {
	for _, p := range candidates {
		if p == nil || p.UserID == "" {
			continue
		}
		row.UserID = p.UserID
		if u, ok := s.users[p.UserID]; ok && u != nil {
			row.UserEmail, row.UserName = u.Email, u.Name
		}
		return
	}
}

func peerOS(p *nbpeer.Peer) string {
	version := p.Meta.OSVersion
	if version == "" {
		version = p.Meta.Core
	}
	return strings.TrimSpace(p.Meta.OS + " " + version)
}

func searchText(r *eventRow) string {
	parts := []string{
		r.Source.Name, r.Source.IP, r.Source.DNSLabel,
		r.Destination.Name, r.Destination.IP, r.Destination.DNSLabel,
		r.UserEmail, r.UserName, r.PolicyName,
	}
	if r.Source.Port > 0 {
		parts = append(parts, fmt.Sprintf("%s:%d", r.Source.IP, r.Source.Port))
	}
	if r.Destination.Port > 0 {
		parts = append(parts, fmt.Sprintf("%s:%d", r.Destination.IP, r.Destination.Port))
	}
	return strings.ToLower(strings.Join(parts, " "))
}

// eventID renders a client UUID in its usual form, or hex for anything else.
func eventID(b []byte) string {
	if id, err := uuid.FromBytes(b); err == nil {
		return id.String()
	}
	return hex.EncodeToString(b)
}

// clientID turns an ID the client reported into text that any database
// accepts: valid UTF-8, no NUL bytes, bounded length.
func clientID(b []byte) string {
	if len(b) > maxClientIDLen {
		b = b[:maxClientIDLen]
	}
	s := strings.ToValidUTF8(string(b), "")
	return strings.ReplaceAll(s, "\x00", "")
}

func clampInt64(v uint64) int64 {
	if v > 1<<63-1 {
		return 1<<63 - 1
	}
	return int64(v)
}

// addPublicID indexes v under its public ID too, without shadowing an internal ID.
func addPublicID[V any](m map[string]V, publicID string, v V) {
	if publicID == "" {
		return
	}
	if _, taken := m[publicID]; !taken {
		m[publicID] = v
	}
}
