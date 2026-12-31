package remote

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/smartcontractkit/libocr/commontypes"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"

	"github.com/smartcontractkit/capabilities/libs/capability/ocr/remote/internal/pb"
)

func TestNewNetworkClient(t *testing.T) {
	t.Parallel()
	factory, factory2 := NewClient(logger.Test(t), serve(t, newFakeHost(), nil), "12D3KooWPeer")
	assert.Equal(t, "12D3KooWPeer", factory.PeerID())
	assert.Equal(t, "12D3KooWPeer", factory2.PeerID())
}

func TestEndpoint(t *testing.T) {
	t.Parallel()
	host := newFakeHost()
	factory, _ := connect(t, serve(t, host, nil))

	digest := ocrtypes.ConfigDigest{2}
	limits := ocrtypes.BinaryNetworkEndpointLimits{MaxMessageLength: 10, MessagesRatePerOracle: 1.5}
	endpoint, err := factory.NewEndpoint(digest, []string{"a", "b"}, nil, 1, limits)
	require.NoError(t, err)
	require.NoError(t, endpoint.Start())

	hosted := host.endpoint(t, digest)
	assert.Equal(t, []string{"a", "b"}, hosted.peerIDs)
	assert.Equal(t, limits, hosted.limits)

	endpoint.SendTo([]byte("to-1"), 1)
	endpoint.Broadcast([]byte("all"))
	assert.Equal(t, sent{payload: "to-1", to: 1}, receiveWithin(t, hosted.sent))
	assert.Equal(t, sent{payload: "all", broadcast: true}, receiveWithin(t, hosted.sent))

	hosted.received <- commontypes.BinaryMessageWithSender{Msg: []byte("from-2"), Sender: 2}
	assert.Equal(t, commontypes.BinaryMessageWithSender{Msg: []byte("from-2"), Sender: 2}, receiveWithin(t, endpoint.Receive()))

	require.NoError(t, endpoint.Close())
	require.NoError(t, endpoint.Close())
	receiveWithin(t, hosted.closed)
}

// TestEndpoint_LargeMessages checks messages past gRPC's 4 MiB default cross both ways, as a leader's proposal can.
func TestEndpoint_LargeMessages(t *testing.T) {
	t.Parallel()
	host := newFakeHost()
	factory, _ := connect(t, serve(t, host, nil))

	digest := ocrtypes.ConfigDigest{6}
	endpoint, err := factory.NewEndpoint(digest, nil, nil, 1, ocrtypes.BinaryNetworkEndpointLimits{})
	require.NoError(t, err)
	require.NoError(t, endpoint.Start())
	t.Cleanup(func() { _ = endpoint.Close() })
	hosted := host.endpoint(t, digest)

	large := strings.Repeat("x", 5*1024*1024)
	endpoint.SendTo([]byte(large), 1)
	assert.Equal(t, sent{payload: large, to: 1}, receiveWithin(t, hosted.sent))

	hosted.received <- commontypes.BinaryMessageWithSender{Msg: []byte(large), Sender: 2}
	assert.Equal(t, commontypes.BinaryMessageWithSender{Msg: []byte(large), Sender: 2}, receiveWithin(t, endpoint.Receive()))
}

func TestEndpoint_HostErrorsAreReturnedByNewEndpoint(t *testing.T) {
	t.Parallel()
	host := newFakeHost()
	host.newEndpointErr = errors.New("already open")
	factory, _ := connect(t, serve(t, host, nil))

	_, err := factory.NewEndpoint(ocrtypes.ConfigDigest{3}, nil, nil, 1, ocrtypes.BinaryNetworkEndpointLimits{})
	require.ErrorContains(t, err, "already open")
}

func TestEndpoint_HostClosesEndpointWhenStreamBreaks(t *testing.T) {
	t.Parallel()
	host := newFakeHost()
	conn := serve(t, host, nil)
	factory, _ := connect(t, conn)

	digest := ocrtypes.ConfigDigest{4}
	_, err := factory.NewEndpoint(digest, nil, nil, 1, ocrtypes.BinaryNetworkEndpointLimits{})
	require.NoError(t, err)
	hosted := host.endpoint(t, digest)

	require.NoError(t, conn.Close())
	receiveWithin(t, hosted.closed)
}

func TestEndpoint_SendDropsOldestWhenFull(t *testing.T) {
	t.Parallel()
	e := &endpoint{stream: &stream{lggr: logger.Test(t), outbound: make(chan *pb.EndpointRequest, 2)}}

	e.Broadcast([]byte("1"))
	e.Broadcast([]byte("2"))
	e.Broadcast([]byte("3"))

	assert.Equal(t, []byte("2"), (<-e.outbound).GetBroadcast().GetPayload())
	assert.Equal(t, []byte("3"), (<-e.outbound).GetBroadcast().GetPayload())
}

func connect(t *testing.T, conn *grpc.ClientConn) (ocrtypes.BinaryNetworkEndpointFactory, ocrtypes.BinaryNetworkEndpoint2Factory) {
	t.Helper()
	return NewClient(logger.Test(t), conn, "12D3KooWPeer")
}

func serve(t *testing.T, host ocrtypes.BinaryNetworkEndpointFactory, host2 ocrtypes.BinaryNetworkEndpoint2Factory) *grpc.ClientConn {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	s := grpc.NewServer(grpc.MaxRecvMsgSize(MaxMessageSize))
	require.NoError(t, RegisterServer(s, logger.Test(t), func(context.Context) (
		ocrtypes.BinaryNetworkEndpointFactory, ocrtypes.BinaryNetworkEndpoint2Factory, error) {
		return host, host2, nil
	}))
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func receiveWithin[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting to receive")
		var zero T
		return zero
	}
}

// fakeHost is a host whose endpoints record what they are given.
type fakeHost struct {
	peerID         string
	newEndpointErr error

	mu         sync.Mutex
	endpoints  map[ocrtypes.ConfigDigest]*fakeEndpoint
	endpoints2 map[ocrtypes.ConfigDigest]*fakeEndpoint2
	opened     chan ocrtypes.ConfigDigest
	opened2    chan ocrtypes.ConfigDigest
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		peerID:     "12D3KooWPeer",
		endpoints:  map[ocrtypes.ConfigDigest]*fakeEndpoint{},
		endpoints2: map[ocrtypes.ConfigDigest]*fakeEndpoint2{},
		opened:     make(chan ocrtypes.ConfigDigest, 10),
		opened2:    make(chan ocrtypes.ConfigDigest, 10),
	}
}

func (h *fakeHost) endpoint(t *testing.T, digest ocrtypes.ConfigDigest) *fakeEndpoint {
	t.Helper()
	require.Equal(t, digest, receiveWithin(t, h.opened))
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.endpoints[digest]
}

func (h *fakeHost) PeerID() string { return h.peerID }

func (h *fakeHost) NewEndpoint(digest ocrtypes.ConfigDigest, peerIDs []string, _ []commontypes.BootstrapperLocator,
	_ int, limits ocrtypes.BinaryNetworkEndpointLimits) (commontypes.BinaryNetworkEndpoint, error) {
	if h.newEndpointErr != nil {
		return nil, h.newEndpointErr
	}

	e := &fakeEndpoint{
		peerIDs:  peerIDs,
		limits:   limits,
		sent:     make(chan sent, 10),
		received: make(chan commontypes.BinaryMessageWithSender, 10),
		closed:   make(chan struct{}, 1),
	}
	h.mu.Lock()
	h.endpoints[digest] = e
	h.mu.Unlock()
	h.opened <- digest
	return e, nil
}

type sent struct {
	payload   string
	to        commontypes.OracleID
	broadcast bool
}

type fakeEndpoint struct {
	peerIDs  []string
	limits   ocrtypes.BinaryNetworkEndpointLimits
	sent     chan sent
	received chan commontypes.BinaryMessageWithSender
	closed   chan struct{}
}

func (e *fakeEndpoint) SendTo(payload []byte, to commontypes.OracleID) {
	e.sent <- sent{payload: string(payload), to: to}
}

func (e *fakeEndpoint) Broadcast(payload []byte) {
	e.sent <- sent{payload: string(payload), broadcast: true}
}

func (e *fakeEndpoint) Receive() <-chan commontypes.BinaryMessageWithSender { return e.received }

func (e *fakeEndpoint) Start() error { return nil }

func (e *fakeEndpoint) Close() error {
	e.closed <- struct{}{}
	return nil
}

// TestEndpoint2 checks an OCR 3.1 endpoint opens with its priority configs, sends and receives every kind of message
// over it, and its requests' responses round trip through the node.
func TestEndpoint2(t *testing.T) {
	t.Parallel()
	host := newFakeHost2()
	_, factory := connect(t, serve(t, newFakeHost(), host))

	digest := ocrtypes.ConfigDigest{7}
	defaultConfig := ocrtypes.BinaryNetworkEndpoint2Config{
		MaxMessageLength: 10, MessagesRatePerOracle: 1.5,
		OverrideOutgoingMessageBufferSize: new(9),
	}
	lowConfig := ocrtypes.BinaryNetworkEndpoint2Config{
		MaxMessageLength: 20, BytesRatePerOracle: 2.5,
		OverrideIncomingMessageBufferSize: new(8),
	}
	endpoint, err := factory.NewEndpoint(digest, []string{"a", "b"}, nil, defaultConfig, lowConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = endpoint.Close() })

	hosted := host.endpoint2(t, digest)
	assert.Equal(t, []string{"a", "b"}, hosted.peerIDs)
	assert.Equal(t, defaultConfig, hosted.defaultPriorityConfig)
	assert.Equal(t, lowConfig, hosted.lowPriorityConfig)

	// Every kind of outbound message the node's endpoint takes, to one oracle and broadcast.
	endpoint.SendTo(ocrtypes.OutboundBinaryMessagePlain{Payload: []byte("plain"), Priority: ocrtypes.BinaryMessagePriorityDefault}, 1)
	// A request's policy is a value both ways, as libocr's oracles send it and its networking takes it.
	endpoint.SendTo(ocrtypes.OutboundBinaryMessageRequest{
		ResponsePolicy: ocrtypes.SingleUseSizedLimitedResponsePolicy{MaxSize: 3, ExpiryTimestamp: time.UnixMilli(1000)},
		Payload:        []byte("request"),
		Priority:       ocrtypes.BinaryMessagePriorityDefault,
	}, 1)
	endpoint.Broadcast(ocrtypes.OutboundBinaryMessagePlain{Payload: []byte("all"), Priority: ocrtypes.BinaryMessagePriorityLow})
	assertSent2(t, hosted.sent, sent2{to: 1, msg: ocrtypes.OutboundBinaryMessagePlain{Payload: []byte("plain"), Priority: ocrtypes.BinaryMessagePriorityDefault}})
	assertSent2(t, hosted.sent, sent2{to: 1, msg: ocrtypes.OutboundBinaryMessageRequest{
		ResponsePolicy: ocrtypes.SingleUseSizedLimitedResponsePolicy{MaxSize: 3, ExpiryTimestamp: time.UnixMilli(1000)},
		Payload:        []byte("request"),
		Priority:       ocrtypes.BinaryMessagePriorityDefault,
	}})
	assertSent2(t, hosted.sent, sent2{broadcast: true, msg: ocrtypes.OutboundBinaryMessagePlain{Payload: []byte("all"), Priority: ocrtypes.BinaryMessagePriorityLow}})

	// Every kind of inbound message, and the response to a request the handle of the inbound one names.
	handle := &testRequestHandle{priority: ocrtypes.BinaryMessagePriorityDefault}
	hosted.received <- ocrtypes.InboundBinaryMessageWithSender{InboundBinaryMessage: ocrtypes.InboundBinaryMessagePlain{Payload: []byte("from-2"), Priority: ocrtypes.BinaryMessagePriorityDefault}, Sender: 2}
	hosted.received <- ocrtypes.InboundBinaryMessageWithSender{InboundBinaryMessage: ocrtypes.InboundBinaryMessageRequest{RequestHandle: handle, Payload: []byte("ask"), Priority: ocrtypes.BinaryMessagePriorityDefault}, Sender: 2}
	hosted.received <- ocrtypes.InboundBinaryMessageWithSender{InboundBinaryMessage: ocrtypes.InboundBinaryMessageResponse{Payload: []byte("answered"), Priority: ocrtypes.BinaryMessagePriorityLow}, Sender: 2}

	received := receiveWithin(t, endpoint.Receive())
	assert.Equal(t, ocrtypes.InboundBinaryMessagePlain{Payload: []byte("from-2"), Priority: ocrtypes.BinaryMessagePriorityDefault}, received.InboundBinaryMessage)
	assert.Equal(t, commontypes.OracleID(2), received.Sender)

	received = receiveWithin(t, endpoint.Receive())
	request, ok := received.InboundBinaryMessage.(ocrtypes.InboundBinaryMessageRequest)
	require.True(t, ok)
	assert.Equal(t, []byte("ask"), request.Payload)
	assert.Equal(t, ocrtypes.BinaryMessagePriorityDefault, request.Priority)

	// The process answers the request through its handle, which the node's endpoint must see with the request's
	// priority and the handle it gave the request.
	response := request.RequestHandle.MakeResponse([]byte("response"))
	endpoint.SendTo(response, 1)
	sent := receiveWithin(t, hosted.sent)
	responseSent, ok := sent.msg.(ocrtypes.OutboundBinaryMessageResponse)
	require.True(t, ok)
	assert.Equal(t, []byte("response"), responseSent.Payload)
	assert.Equal(t, ocrtypes.BinaryMessagePriorityDefault, responseSent.Priority)
	assert.Equal(t, ocrtypes.RequestHandle(handle), ocrtypes.MustGetOutboundBinaryMessageResponseRequestHandle(responseSent))

	received = receiveWithin(t, endpoint.Receive())
	assert.Equal(t, ocrtypes.InboundBinaryMessageResponse{Payload: []byte("answered"), Priority: ocrtypes.BinaryMessagePriorityLow}, received.InboundBinaryMessage)

	// A request can only be responded to once: a second response to it is dropped, and the endpoint stays open.
	endpoint.SendTo(response, 1)
	after := ocrtypes.OutboundBinaryMessagePlain{Payload: []byte("after"), Priority: ocrtypes.BinaryMessagePriorityDefault}
	endpoint.SendTo(after, 1)
	assertSent2(t, hosted.sent, sent2{to: 1, msg: after})
}

// TestRequests_DropsOldestWhenFull checks the requests past maxRequests drop the oldest one still held, so a response
// to it is no longer known, while every newer request is.
func TestRequests_DropsOldestWhenFull(t *testing.T) {
	t.Parallel()
	r := &requests{requests: map[uint64]*request{}}
	first := r.add(&request{})
	second := r.add(&request{})
	_, ok := r.take(second)
	require.True(t, ok)

	var last uint64
	for range maxRequests - 1 {
		last = r.add(&request{})
	}

	_, ok = r.take(first)
	assert.True(t, ok)
	first = r.add(&request{})
	r.add(&request{})
	assert.Len(t, r.requests, maxRequests)

	_, ok = r.take(second + 1)
	assert.False(t, ok)
	_, ok = r.take(last)
	assert.True(t, ok)
	_, ok = r.take(first)
	assert.True(t, ok)
}

func TestEndpoint2_NoHost(t *testing.T) {
	t.Parallel()
	_, factory := connect(t, serve(t, newFakeHost(), nil))

	_, err := factory.NewEndpoint(ocrtypes.ConfigDigest{9}, nil, nil,
		ocrtypes.BinaryNetworkEndpoint2Config{}, ocrtypes.BinaryNetworkEndpoint2Config{})
	require.ErrorContains(t, err, "the node lends this process no OCR 3.1 networking")
}

func assertSent2(t *testing.T, ch <-chan sent2, want sent2) {
	t.Helper()
	assert.Equal(t, want, receiveWithin(t, ch))
}

func (h *fakeHost2) endpoint2(t *testing.T, digest ocrtypes.ConfigDigest) *fakeEndpoint2 {
	t.Helper()
	require.Equal(t, digest, receiveWithin(t, h.opened))
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.endpoints[digest]
}

func (h *fakeHost2) PeerID() string { return "12D3KooWPeer" }

func (h *fakeHost2) NewEndpoint(digest ocrtypes.ConfigDigest, peerIDs []string,
	_ []commontypes.BootstrapperLocator, defaultPriorityConfig,
	lowPriorityConfig ocrtypes.BinaryNetworkEndpoint2Config) (ocrtypes.BinaryNetworkEndpoint2, error) {
	e := &fakeEndpoint2{
		peerIDs:               peerIDs,
		defaultPriorityConfig: defaultPriorityConfig,
		lowPriorityConfig:     lowPriorityConfig,
		sent:                  make(chan sent2, 10),
		received:              make(chan ocrtypes.InboundBinaryMessageWithSender, 10),
		closed:                make(chan struct{}, 1),
	}
	h.mu.Lock()
	h.endpoints[digest] = e
	h.mu.Unlock()
	h.opened <- digest
	return e, nil
}

// fakeHost2 is a host whose OCR 3.1 endpoints record what they are given.
type fakeHost2 struct {
	mu        sync.Mutex
	endpoints map[ocrtypes.ConfigDigest]*fakeEndpoint2
	opened    chan ocrtypes.ConfigDigest
}

func newFakeHost2() *fakeHost2 {
	return &fakeHost2{
		endpoints: map[ocrtypes.ConfigDigest]*fakeEndpoint2{},
		opened:    make(chan ocrtypes.ConfigDigest, 10),
	}
}

type sent2 struct {
	to        commontypes.OracleID
	broadcast bool
	msg       ocrtypes.OutboundBinaryMessage
}

type fakeEndpoint2 struct {
	peerIDs               []string
	defaultPriorityConfig ocrtypes.BinaryNetworkEndpoint2Config
	lowPriorityConfig     ocrtypes.BinaryNetworkEndpoint2Config
	sent                  chan sent2
	received              chan ocrtypes.InboundBinaryMessageWithSender
	closed                chan struct{}
}

func (e *fakeEndpoint2) SendTo(msg ocrtypes.OutboundBinaryMessage, to commontypes.OracleID) {
	e.sent <- sent2{msg: msg, to: to}
}

func (e *fakeEndpoint2) Broadcast(msg ocrtypes.OutboundBinaryMessage) {
	e.sent <- sent2{msg: msg, broadcast: true}
}

func (e *fakeEndpoint2) Receive() <-chan ocrtypes.InboundBinaryMessageWithSender { return e.received }

func (e *fakeEndpoint2) Close() error {
	e.closed <- struct{}{}
	return nil
}

// testRequestHandle is the handle of a request the host's endpoint received.
type testRequestHandle struct {
	priority ocrtypes.BinaryMessageOutboundPriority
}

func (h *testRequestHandle) MakeResponse(payload []byte) ocrtypes.OutboundBinaryMessageResponse {
	return ocrtypes.MustMakeOutboundBinaryMessageResponse(h, payload, h.priority)
}
