package trafficevents

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"fmt"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	flowproto "github.com/netbirdio/netbird/flow/proto"
	"github.com/netbirdio/netbird/management/server/integrations/extra_settings"
	"github.com/netbirdio/netbird/management/server/store"
)

const (
	batchMaxEvents = 1000
	batchMaxDelay  = 250 * time.Millisecond
	queueSize      = 10000
	// streamAckBuffer bounds the acks queued for one stream; the stream's own
	// sender drains it, so a slow peer only delays itself.
	streamAckBuffer = 2048
)

// pending is an event waiting for the batch writer. done is its stream's ack
// channel and streamDone closes when that stream ends.
type pending struct {
	row        *eventRow
	id         []byte
	done       chan<- writeResult
	streamDone <-chan struct{}
}

type writeResult struct {
	id  []byte
	err error
}

// notify hands the commit result to the stream without ever blocking the
// writer. A dropped ack only means the client sends the event again, and the
// store ignores the duplicate.
func (p pending) notify(err error) {
	select {
	case <-p.streamDone:
	case p.done <- writeResult{id: p.id, err: err}:
	default:
	}
}

// receiver implements FlowService. Every stream belongs to one peer, named in
// its token, and may only report events signed with that peer's key.
type receiver struct {
	flowproto.UnimplementedFlowServiceServer

	tokens   *tokenSigner
	accounts accountLookup
	enricher *enricher
	settings extra_settings.Manager
	groups   peerGroupSource
	queue    chan pending
	now      func() time.Time
}

// peerGroupSource returns the IDs of the groups a peer belongs to.
type peerGroupSource interface {
	GetPeerGroupIDs(ctx context.Context, accountID, peerID string) ([]string, error)
}

// accountLookup finds the account a peer belongs to.
type accountLookup interface {
	GetAccountIDByPeerID(ctx context.Context, lockStrength store.LockingStrength, peerID string) (string, error)
}

// streamPeer is the authenticated identity of one stream.
type streamPeer struct {
	accountID string
	peerID    string
	key       string
}

func newReceiver(tokens *tokenSigner, accounts accountLookup, enricher *enricher, settings extra_settings.Manager, groups peerGroupSource) *receiver {
	return &receiver{
		tokens:   tokens,
		accounts: accounts,
		enricher: enricher,
		settings: settings,
		groups:   groups,
		queue:    make(chan pending, queueSize),
		now:      time.Now,
	}
}

// Events handles one peer's stream.
func (r *receiver) Events(stream flowproto.FlowService_EventsServer) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	peer, err := r.authenticate(ctx)
	if err != nil {
		return err
	}

	// The client refuses a stream whose response carries no header.
	if err := stream.SendHeader(metadata.Pairs("x-netbird-flow-receiver", "1")); err != nil {
		return err
	}
	if err := stream.Send(&flowproto.FlowEventAck{IsInitiator: true}); err != nil {
		return err
	}

	acks := make(chan writeResult, streamAckBuffer)
	senderDone := make(chan error, 1)
	go func() { senderDone <- sendAcks(ctx, stream, acks) }()

	err = r.readEvents(ctx, stream, peer, acks)
	if errors.Is(err, io.EOF) || stream.Context().Err() != nil {
		// The peer closed the stream or went away; that is not a failure.
		err = nil
	}
	// Events still in the writer's queue are acknowledged by nobody; the client
	// resends them on its next stream and the store drops the duplicates.
	cancel()
	if sendErr := <-senderDone; err == nil {
		err = sendErr
	}
	return err
}

// authenticate checks the token and resolves the peer it names. The peer must
// still exist; its account comes from the store, not from the token.
func (r *receiver) authenticate(ctx context.Context) (*streamPeer, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	values := md.Get("authorization")
	if len(values) != 1 {
		return nil, status.Error(codes.Unauthenticated, "missing flow token")
	}
	token, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "missing flow token")
	}
	claims, err := r.tokens.verify(token)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}

	accountID, err := r.accounts.GetAccountIDByPeerID(ctx, store.LockingStrengthNone, claims.PeerID)
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, "unknown peer")
	}
	snap, err := r.enricher.account(ctx, accountID)
	if err != nil {
		log.WithContext(ctx).Errorf("traffic events: %v", err)
		return nil, status.Error(codes.Unavailable, "account unavailable")
	}
	p, ok := snap.peers[claims.PeerID]
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "unknown peer")
	}
	return &streamPeer{accountID: accountID, peerID: p.ID, key: p.Key}, nil
}

// readEvents queues each event for the writer. The ack goes out from sendAcks
// once the batch holding the event has committed.
func (r *receiver) readEvents(ctx context.Context, stream flowproto.FlowService_EventsServer, peer *streamPeer, acks chan<- writeResult) error {
	for {
		ev, err := stream.Recv()
		if err != nil {
			return err
		}
		if ev.GetIsInitiator() {
			continue
		}
		if !keyMatches(ev.GetPublicKey(), peer.key) {
			log.WithContext(ctx).Warnf("traffic events: peer %s sent an event for another key, closing stream", peer.peerID)
			return status.Error(codes.PermissionDenied, "event key does not match the token")
		}
		if err := r.accept(ctx, peer, ev, acks); err != nil {
			return err
		}
	}
}

// keyMatches compares the raw key the client sends with the base64 key
// management stores.
func keyMatches(raw []byte, stored string) bool {
	return stored != "" && base64.StdEncoding.EncodeToString(raw) == stored
}

// accept queues an event, or acknowledges and drops it when collection is off
// for the peer. The client keeps unacknowledged events in memory, so dropping
// without an ack would leak.
func (r *receiver) accept(ctx context.Context, peer *streamPeer, ev *flowproto.FlowEvent, acks chan<- writeResult) error {
	id := ev.GetEventId()
	if !r.collecting(ctx, peer) {
		return deliver(ctx, acks, writeResult{id: id})
	}
	snap, err := r.enricher.account(ctx, peer.accountID)
	if err != nil {
		log.WithContext(ctx).Errorf("traffic events: %v", err)
		return status.Error(codes.Unavailable, "account unavailable")
	}
	reporter, ok := snap.peers[peer.peerID]
	if !ok {
		return status.Error(codes.PermissionDenied, "unknown peer")
	}

	p := pending{
		row:        snap.toRow(peer.accountID, reporter, ev, r.now().UTC()),
		id:         id,
		done:       acks,
		streamDone: ctx.Done(),
	}
	select {
	case r.queue <- p:
		return nil
	case <-ctx.Done():
		return nil
	}
}

// collecting reports whether the account still wants events from this peer.
// A lookup error keeps collecting: the peer was enabled when it got its token.
func (r *receiver) collecting(ctx context.Context, peer *streamPeer) bool {
	extra, err := r.settings.GetExtraSettings(ctx, peer.accountID)
	if err != nil {
		log.WithContext(ctx).Debugf("traffic events: read settings: %v", err)
		return true
	}
	if !extra.FlowEnabled {
		return false
	}
	if len(extra.FlowGroups) == 0 {
		return true
	}
	groups, err := r.groups.GetPeerGroupIDs(ctx, peer.accountID, peer.peerID)
	if err != nil {
		log.WithContext(ctx).Debugf("traffic events: read peer groups: %v", err)
		return true
	}
	return peerSelected(extra, groups)
}

func deliver(ctx context.Context, acks chan<- writeResult, res writeResult) error {
	select {
	case acks <- res:
		return nil
	case <-ctx.Done():
		return nil
	}
}

// sendAcks acknowledges committed events until the stream ends. A failed
// write sends no ack, so the client retries the event.
func sendAcks(ctx context.Context, stream flowproto.FlowService_EventsServer, acks <-chan writeResult) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case res := <-acks:
			if res.err != nil {
				continue
			}
			if err := stream.Send(&flowproto.FlowEventAck{EventId: res.id}); err != nil {
				return fmt.Errorf("send ack: %w", err)
			}
		}
	}
}
