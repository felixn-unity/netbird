package trafficevents

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	flowclient "github.com/netbirdio/netbird/flow/client"
	flowproto "github.com/netbirdio/netbird/flow/proto"
	"github.com/netbirdio/netbird/management/internals/shared/db"
	resourceTypes "github.com/netbirdio/netbird/management/server/networks/resources/types"
	nbpeer "github.com/netbirdio/netbird/management/server/peer"
	"github.com/netbirdio/netbird/management/server/store"
	"github.com/netbirdio/netbird/management/server/types"
	"github.com/netbirdio/netbird/route"
)

const (
	testAccount  = "acc1"
	testSecret   = "0123456789abcdef0123456789abcdef"
	laptopID     = "peer-laptop"
	routerID     = "peer-router"
	resourceID   = "res-db"
	policyID     = "pol-1"
	policyPubID  = "pol-public-1"
	testInterval = time.Minute
)

var (
	laptopKey = make([]byte, 32)
	routerKey = append(make([]byte, 31), 1)
)

// fakeAccounts serves one account the way the management store would.
type fakeAccounts struct {
	mu      sync.Mutex
	account *types.Account
}

func (f *fakeAccounts) addPeer(p *nbpeer.Peer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.account.Peers[p.ID] = p
}

func (f *fakeAccounts) GetAccount(_ context.Context, accountID string) (*types.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if accountID != f.account.Id {
		return nil, errors.New("not found")
	}
	return f.account, nil
}

func (f *fakeAccounts) GetAccountIDByPeerID(_ context.Context, _ store.LockingStrength, peerID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.account.Peers[peerID]; !ok {
		return "", errors.New("not found")
	}
	return f.account.Id, nil
}

func testAccountData() *fakeAccounts {
	return &fakeAccounts{
		account: &types.Account{
			Id:       testAccount,
			Settings: &types.Settings{DNSDomain: "corp.internal"},
			Peers: map[string]*nbpeer.Peer{
				laptopID: {
					ID: laptopID, Key: base64.StdEncoding.EncodeToString(laptopKey), Name: "felix-laptop",
					DNSLabel: "felix-laptop", IP: netip.MustParseAddr("100.72.0.10"), UserID: "user-felix",
					Meta:     nbpeer.PeerSystemMeta{OS: "Darwin", OSVersion: "15.2"},
					Location: nbpeer.Location{CountryCode: "DK", CityName: "Copenhagen"},
				},
				routerID: {
					ID: routerID, Key: base64.StdEncoding.EncodeToString(routerKey), Name: "gcp-router",
					DNSLabel: "gcp-router", IP: netip.MustParseAddr("100.72.0.20"), UserID: "user-ops",
				},
			},
			Users: map[string]*types.User{
				"user-felix": {Id: "user-felix", Email: "felix@example.com", Name: "Felix"},
				"user-ops":   {Id: "user-ops", Email: "ops@example.com", Name: "Ops"},
			},
			Policies: []*types.Policy{{ID: policyID, PublicID: policyPubID, Name: "laptops to databases"}},
			NetworkResources: []*resourceTypes.NetworkResource{
				{ID: resourceID, Name: "orders-db", Type: resourceTypes.Host},
			},
			Routes: map[route.ID]*route.Route{"route-1": {ID: "route-1", NetID: "office", Description: "office lan"}},
			Groups: map[string]*types.Group{
				"grp-laptops": {ID: "grp-laptops", Peers: []string{laptopID}},
				"grp-routers": {ID: "grp-routers", Peers: []string{routerID}},
			},
		},
	}
}

// harness runs a receiver on a real gRPC server backed by SQLite files.
type harness struct {
	addr     string
	store    *eventStore
	settings *SettingsManager
	signer   *tokenSigner
	accounts *fakeAccounts
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()

	mainConn, err := db.OpenSqliteFile(context.Background(), dir, "store.db")
	require.NoError(t, err)
	t.Cleanup(func() { _ = mainConn.Close() })

	cfg := &Config{URL: "http://unused", Secret: []byte(testSecret), Interval: testInterval}
	settings, err := NewSettingsManager(mainConn.DB(nil), cfg)
	require.NoError(t, err)
	_, err = settings.UpdateExtraSettings(context.Background(), testAccount, "", &types.ExtraSettings{FlowEnabled: true})
	require.NoError(t, err)

	evStore := openTestStore(t, dir)
	accounts := testAccountData()
	signer := newTokenSigner(cfg.Secret)
	rcv := newReceiver(signer, accounts, newEnricher(accounts, "netbird.selfhosted"), settings)

	ctx, cancel := context.WithCancel(context.Background())
	writerDone := make(chan struct{})
	go func() {
		runWriter(ctx, rcv.queue, evStore)
		close(writerDone)
	}()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	flowproto.RegisterFlowServiceServer(srv, rcv)
	go func() { _ = srv.Serve(lis) }()

	t.Cleanup(func() {
		srv.Stop()
		cancel()
		<-writerDone
	})
	return &harness{addr: lis.Addr().String(), store: evStore, settings: settings, signer: signer, accounts: accounts}
}

// testPostgresDSNEnv points the store tests at a disposable Postgres database.
// Its traffic tables are dropped before every test.
const testPostgresDSNEnv = "NB_TRAFFIC_EVENTS_TEST_POSTGRES_DSN"

func openTestStore(t *testing.T, dir string) *eventStore {
	t.Helper()
	var conn *db.Conn
	var err error
	if dsn := os.Getenv(testPostgresDSNEnv); dsn != "" {
		conn, err = db.OpenPostgresWithoutPool(context.Background(), dsn)
		require.NoError(t, err)
		require.NoError(t, conn.DB(nil).Migrator().DropTable(&eventRow{}, &exportCursor{}))
	} else {
		conn, err = db.OpenSqliteFile(context.Background(), dir, "traffic.db")
		require.NoError(t, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	s, err := newEventStore(conn.DB(nil))
	require.NoError(t, err)
	return s
}

// laptopToResource is the event a laptop reports for a TCP connection to the
// database resource behind the router.
func laptopToResource(id uuid.UUID) *flowproto.FlowEvent {
	now := time.Now().UTC().Truncate(time.Second)
	return &flowproto.FlowEvent{
		EventId:     id[:],
		Timestamp:   timestamppb.New(now),
		WindowStart: timestamppb.New(now.Add(-time.Minute)),
		WindowEnd:   timestamppb.New(now),
		PublicKey:   laptopKey,
		FlowFields: &flowproto.FlowFields{
			FlowId:         id[:],
			RuleId:         []byte(policyID),
			Direction:      flowproto.Direction_EGRESS,
			Protocol:       6,
			SourceIp:       netip.MustParseAddr("100.72.0.10").AsSlice(),
			DestIp:         netip.MustParseAddr("10.10.0.5").AsSlice(),
			ConnectionInfo: &flowproto.FlowFields_PortInfo{PortInfo: &flowproto.PortInfo{SourcePort: 52313, DestPort: 5432}},
			DestResourceId: []byte(resourceID + ":" + routerID),
			RxBytes:        6330, TxBytes: 8840,
			NumOfStarts: 1, NumOfEnds: 1,
		},
	}
}

// startClient connects the real agent flow client and collects its acks.
func startClient(t *testing.T, h *harness, peerID string) (*flowclient.GRPCClient, <-chan []byte) {
	t.Helper()
	payload, signature := h.signer.issue(peerID)
	client, err := flowclient.NewClient("http://"+h.addr, payload, signature, testInterval)
	require.NoError(t, err)

	acks := make(chan []byte, 100)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_ = client.Receive(ctx, testInterval, func(msg *flowproto.FlowEventAck) error {
			acks <- msg.EventId
			return nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		_ = client.Close()
	})
	return client, acks
}

func sendWhenReady(t *testing.T, client *flowclient.GRPCClient, ev *flowproto.FlowEvent) {
	t.Helper()
	require.Eventually(t, func() bool { return client.Send(ev) == nil }, 5*time.Second, 20*time.Millisecond,
		"the flow stream should come up")
}

func waitAck(t *testing.T, acks <-chan []byte) []byte {
	t.Helper()
	select {
	case id := <-acks:
		return id
	case <-time.After(5 * time.Second):
		t.Fatal("no ack within 5s")
		return nil
	}
}

func storedRows(t *testing.T, s *eventStore) []eventRow {
	t.Helper()
	rows, err := s.after(context.Background(), 0, 100)
	require.NoError(t, err)
	return rows
}

func TestReceiverStoresEnrichedEventAndAcksAfterCommit(t *testing.T) {
	h := newHarness(t)
	client, acks := startClient(t, h, laptopID)

	id := uuid.New()
	sendWhenReady(t, client, laptopToResource(id))
	assert.Equal(t, id[:], waitAck(t, acks), "the ack should carry the event ID")

	// The ack is only sent after the batch commits, so the row is there now.
	rows := storedRows(t, h.store)
	require.Len(t, rows, 1)
	r := rows[0]
	assert.Equal(t, id.String(), r.EventID)
	assert.Equal(t, testAccount, r.AccountID)
	assert.Equal(t, laptopID, r.ReporterID)
	assert.Equal(t, "EGRESS", r.Direction)
	assert.Equal(t, connectionRouted, r.ConnectionType)

	assert.Equal(t, endpointPeer, r.Source.Type)
	assert.Equal(t, laptopID, r.Source.ID)
	assert.Equal(t, "felix-laptop", r.Source.Name)
	assert.Equal(t, "felix-laptop.corp.internal", r.Source.DNSLabel, "the account DNS domain should win")
	assert.Equal(t, "Darwin 15.2", r.Source.OS)
	assert.Equal(t, "DK", r.Source.CountryCode)
	assert.Equal(t, 52313, r.Source.Port)

	assert.Equal(t, endpointHost, r.Destination.Type)
	assert.Equal(t, resourceID, r.Destination.ID, "the route ID prefix should resolve to the resource")
	assert.Equal(t, "orders-db", r.Destination.Name)
	assert.Equal(t, "10.10.0.5", r.Destination.IP)

	assert.Equal(t, "user-felix", r.UserID)
	assert.Equal(t, "felix@example.com", r.UserEmail)
	assert.Equal(t, "laptops to databases", r.PolicyName)
	assert.Equal(t, int64(6330), r.RxBytes)
	assert.Contains(t, r.SearchText, "orders-db")
}

func TestReceiverDropsRetriedDuplicates(t *testing.T) {
	h := newHarness(t)
	client, acks := startClient(t, h, laptopID)

	ev := laptopToResource(uuid.New())
	sendWhenReady(t, client, ev)
	waitAck(t, acks)
	require.NoError(t, client.Send(ev))
	waitAck(t, acks)

	assert.Len(t, storedRows(t, h.store), 1, "a resent event must be stored once and still acknowledged")
}

func TestReceiverAcksButDropsWhenDisabled(t *testing.T) {
	h := newHarness(t)
	_, err := h.settings.UpdateExtraSettings(context.Background(), testAccount, "", &types.ExtraSettings{FlowEnabled: false})
	require.NoError(t, err)
	client, acks := startClient(t, h, laptopID)

	sendWhenReady(t, client, laptopToResource(uuid.New()))
	waitAck(t, acks)
	assert.Empty(t, storedRows(t, h.store), "events from a disabled account must not be stored")
}

func TestReceiverDropsPeersOutsideSelectedGroups(t *testing.T) {
	h := newHarness(t)
	_, err := h.settings.UpdateExtraSettings(context.Background(), testAccount, "",
		&types.ExtraSettings{FlowEnabled: true, FlowGroups: []string{"grp-routers"}})
	require.NoError(t, err)
	client, acks := startClient(t, h, laptopID)

	sendWhenReady(t, client, laptopToResource(uuid.New()))
	waitAck(t, acks)
	assert.Empty(t, storedRows(t, h.store), "a laptop outside the selected groups must not be logged")
}

// openRawStream opens a stream with the given token and returns the error the
// receiver answers the initiator with, if any.
func openRawStream(t *testing.T, h *harness, token string, events ...*flowproto.FlowEvent) error {
	t.Helper()
	conn, err := grpc.NewClient(h.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	if token != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	stream, err := flowproto.NewFlowServiceClient(conn).Events(ctx)
	require.NoError(t, err)
	if err := stream.Send(&flowproto.FlowEvent{IsInitiator: true}); err != nil {
		return err
	}
	for _, ev := range events {
		if err := stream.Send(ev); err != nil {
			break
		}
	}
	for {
		if _, err := stream.Recv(); err != nil {
			return err
		}
	}
}

func TestReceiverRejectsBadTokens(t *testing.T) {
	h := newHarness(t)
	payload, signature := h.signer.issue(laptopID)
	otherPayload, _ := h.signer.issue(routerID)

	expired := newTokenSigner([]byte(testSecret))
	expired.now = func() time.Time { return time.Now().Add(-30 * 24 * time.Hour) }
	oldPayload, oldSig := expired.issue(laptopID)

	unknownPayload, unknownSig := h.signer.issue("peer-deleted")

	cases := map[string]struct {
		token string
		code  codes.Code
	}{
		"missing":         {"", codes.Unauthenticated},
		"wrong signature": {signature + "x." + payload, codes.Unauthenticated},
		"swapped payload": {signature + "." + otherPayload, codes.Unauthenticated},
		"expired":         {oldSig + "." + oldPayload, codes.Unauthenticated},
		"deleted peer":    {unknownSig + "." + unknownPayload, codes.PermissionDenied},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := openRawStream(t, h, tc.token)
			assert.Equal(t, tc.code, status.Code(err), "unexpected status for %s: %v", name, err)
		})
	}
}

func TestReceiverRefusesEventsForAnotherPeer(t *testing.T) {
	h := newHarness(t)
	payload, signature := h.signer.issue(laptopID)

	forged := laptopToResource(uuid.New())
	forged.PublicKey = routerKey
	err := openRawStream(t, h, signature+"."+payload, forged)

	assert.Equal(t, codes.PermissionDenied, status.Code(err), "a laptop token must not report router events: %v", err)
	assert.Empty(t, storedRows(t, h.store), "the forged event must not be stored")
}

func TestReceiverAcceptsPeerThatJoinedAfterSnapshot(t *testing.T) {
	h := newHarness(t)
	client, acks := startClient(t, h, laptopID)
	sendWhenReady(t, client, laptopToResource(uuid.New()))
	waitAck(t, acks)

	// A peer added after the account snapshot was cached must still be able to
	// report once the reload window has passed.
	newKey := append(make([]byte, 31), 7)
	h.accounts.addPeer(&nbpeer.Peer{
		ID: "peer-new", Key: base64.StdEncoding.EncodeToString(newKey), Name: "new-peer",
		IP: netip.MustParseAddr("100.72.0.30"),
	})
	time.Sleep(minReload)

	newClient, newAcks := startClient(t, h, "peer-new")
	ev := laptopToResource(uuid.New())
	ev.PublicKey = newKey
	ev.FlowFields.SourceIp = netip.MustParseAddr("100.72.0.30").AsSlice()
	sendWhenReady(t, newClient, ev)
	waitAck(t, newAcks)

	rows := storedRows(t, h.store)
	require.Len(t, rows, 2)
	assert.Equal(t, "new-peer", rows[1].Source.Name, "the new peer should be resolved after the reload")
}

func TestReceiverResolvesPolicyByPublicID(t *testing.T) {
	h := newHarness(t)
	client, acks := startClient(t, h, laptopID)

	// Clients carry the public policy ID from the network map, not the internal one.
	ev := laptopToResource(uuid.New())
	ev.FlowFields.RuleId = []byte(policyPubID)
	sendWhenReady(t, client, ev)
	waitAck(t, acks)

	rows := storedRows(t, h.store)
	require.Len(t, rows, 1)
	assert.Equal(t, policyID, rows[0].PolicyID, "the public ID should map to the internal policy ID")
	assert.Equal(t, "laptops to databases", rows[0].PolicyName, "the policy name should resolve")
}

func TestReceiverStoresInvalidClientBytesSafely(t *testing.T) {
	h := newHarness(t)
	client, acks := startClient(t, h, laptopID)

	ev := laptopToResource(uuid.New())
	ev.FlowFields.RuleId = []byte{0xff, 0xfe, 'p', 0x00, 'x'}
	ev.FlowFields.DestResourceId = bytes.Repeat([]byte{0xc3}, 500)
	sendWhenReady(t, client, ev)
	waitAck(t, acks)

	rows := storedRows(t, h.store)
	require.Len(t, rows, 1)
	assert.Equal(t, "px", rows[0].PolicyID, "invalid UTF-8 and NUL bytes should be stripped")
	assert.LessOrEqual(t, len(rows[0].Destination.ID), maxClientIDLen)
}
