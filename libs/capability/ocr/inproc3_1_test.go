package ocr

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/libocr/commontypes"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

var testPeers3_1 = []string{"a", "b", "c"}

const (
	oracleA commontypes.OracleID = iota
	oracleB
	oracleC
)

func TestOCR3_1EndpointPlain(t *testing.T) {
	t.Parallel()
	a, b, c := testEndpoints3_1(t, newNetwork(), ocrtypes.ConfigDigest{1})

	a.Broadcast(ocrtypes.OutboundBinaryMessagePlain{Payload: []byte("all"), Priority: ocrtypes.BinaryMessagePriorityLow})
	for _, e := range []*ocr3_1Endpoint{a, b, c} {
		assert.Equal(t, ocrtypes.InboundBinaryMessageWithSender{
			InboundBinaryMessage: ocrtypes.InboundBinaryMessagePlain{Payload: []byte("all"), Priority: ocrtypes.BinaryMessagePriorityLow},
			Sender:               oracleA,
		}, mustReceive(t, e))
	}

	b.SendTo(ocrtypes.OutboundBinaryMessagePlain{Payload: []byte("c"), Priority: ocrtypes.BinaryMessagePriorityDefault}, oracleC)
	assert.Equal(t, oracleB, mustReceive(t, c).Sender)
	assertNothing(t, a, b)

	b.SendTo(ocrtypes.OutboundBinaryMessagePlain{Payload: []byte("c")}, oracleC)
	assertNothing(t, c)
}

func TestOCR3_1EndpointRequestResponse(t *testing.T) {
	t.Parallel()
	a, b, _ := testEndpoints3_1(t, newNetwork(), ocrtypes.ConfigDigest{1})

	handle := request(t, a, b, time.Hour, 10)
	b.SendTo(handle.MakeResponse([]byte("response")), oracleA)
	assert.Equal(t, ocrtypes.InboundBinaryMessageWithSender{
		InboundBinaryMessage: ocrtypes.InboundBinaryMessageResponse{Payload: []byte("response"), Priority: ocrtypes.BinaryMessagePriorityLow},
		Sender:               oracleB,
	}, mustReceive(t, a))

	b.SendTo(handle.MakeResponse([]byte("again")), oracleA)
	assertNothing(t, a)
}

func TestOCR3_1EndpointRejectsResponses(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		expiry  time.Duration
		maxSize int
		policy  bool
	}{
		"late":      {expiry: -time.Second, maxSize: 10, policy: true},
		"too large": {expiry: time.Hour, maxSize: 3, policy: true},
		"no policy": {expiry: time.Hour, maxSize: 10},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, b, _ := testEndpoints3_1(t, newNetwork(), ocrtypes.ConfigDigest{1})
			var handle ocrtypes.RequestHandle
			if tc.policy {
				handle = request(t, a, b, tc.expiry, tc.maxSize)
			} else {
				a.SendTo(ocrtypes.OutboundBinaryMessageRequest{Payload: []byte("request"), Priority: ocrtypes.BinaryMessagePriorityLow}, oracleB)
				handle = mustReceive(t, b).InboundBinaryMessage.(ocrtypes.InboundBinaryMessageRequest).RequestHandle
			}

			b.SendTo(handle.MakeResponse([]byte("response")), oracleA)
			assertNothing(t, a)
			b.SendTo(handle.MakeResponse([]byte("r")), oracleA)
			assert.Empty(t, a.in, "a rejected response uses the request")
		})
	}
}

func TestOCR3_1EndpointResponseOnAnotherStream(t *testing.T) {
	t.Parallel()
	a, b, c := testEndpoints3_1(t, newNetwork(), ocrtypes.ConfigDigest{1})
	handle := request(t, a, b, time.Hour, 10)

	b.SendTo(handle.MakeResponse([]byte("response")), oracleC)
	b.SendTo(ocrtypes.MustMakeOutboundBinaryMessageResponse(handle, []byte("response"), ocrtypes.BinaryMessagePriorityDefault), oracleA)
	c.SendTo(handle.MakeResponse([]byte("response")), oracleA)
	assertNothing(t, a, b, c)

	b.SendTo(handle.MakeResponse([]byte("response")), oracleA)
	assert.Equal(t, oracleB, mustReceive(t, a).Sender, "a response on another stream leaves the request open")
}

func TestOCR3_1EndpointBroadcastRequest(t *testing.T) {
	t.Parallel()
	a, b, c := testEndpoints3_1(t, newNetwork(), ocrtypes.ConfigDigest{1})
	a.Broadcast(ocrtypes.OutboundBinaryMessageRequest{
		ResponsePolicy: ocrtypes.SingleUseSizedLimitedResponsePolicy{MaxSize: 10, ExpiryTimestamp: time.Now().Add(time.Hour)},
		Payload:        []byte("request"),
		Priority:       ocrtypes.BinaryMessagePriorityLow,
	})
	self := mustReceive(t, a).InboundBinaryMessage.(ocrtypes.InboundBinaryMessageRequest).RequestHandle
	fromB := mustReceive(t, b).InboundBinaryMessage.(ocrtypes.InboundBinaryMessageRequest).RequestHandle
	fromC := mustReceive(t, c).InboundBinaryMessage.(ocrtypes.InboundBinaryMessageRequest).RequestHandle

	b.Broadcast(fromB.MakeResponse([]byte("b")))
	c.SendTo(fromC.MakeResponse([]byte("c")), oracleA)
	a.SendTo(self.MakeResponse([]byte("a")), oracleA)
	assert.Equal(t, oracleB, mustReceive(t, a).Sender, "each recipient's request is its own")
	assert.Equal(t, oracleC, mustReceive(t, a).Sender)
	assert.Equal(t, oracleA, mustReceive(t, a).Sender)
	assertNothing(t, a, b, c)
}

func TestOCR3_1EndpointClosedRequester(t *testing.T) {
	t.Parallel()
	net := newNetwork()
	a, b, _ := testEndpoints3_1(t, net, ocrtypes.ConfigDigest{1})
	handle := request(t, a, b, time.Hour, 10)
	require.NoError(t, a.Close())

	again, err := ocr3_1Factory{net: net, peerID: "a", bufferSize: 10}.NewEndpoint(ocrtypes.ConfigDigest{1}, testPeers3_1, nil,
		ocrtypes.BinaryNetworkEndpoint2Config{}, ocrtypes.BinaryNetworkEndpoint2Config{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = again.Close() })

	b.SendTo(handle.MakeResponse([]byte("response")), oracleA)
	assert.Empty(t, again.(*ocr3_1Endpoint).in, "a new endpoint did not make the request")
}

func TestOCR3_1EndpointsAreKeyedByDigest(t *testing.T) {
	t.Parallel()
	net := newNetwork()
	a, _, _ := testEndpoints3_1(t, net, ocrtypes.ConfigDigest{1})
	_, other, _ := testEndpoints3_1(t, net, ocrtypes.ConfigDigest{2})

	a.Broadcast(ocrtypes.OutboundBinaryMessagePlain{Payload: []byte("all"), Priority: ocrtypes.BinaryMessagePriorityDefault})
	assertNothing(t, other)

	_, err := ocr3_1Factory{net: net, peerID: "a"}.NewEndpoint(ocrtypes.ConfigDigest{1}, testPeers3_1, nil,
		ocrtypes.BinaryNetworkEndpoint2Config{}, ocrtypes.BinaryNetworkEndpoint2Config{})
	require.ErrorContains(t, err, "already has an OCR 3.1 endpoint")

	_, err = ocr3_1Factory{net: net, peerID: "d"}.NewEndpoint(ocrtypes.ConfigDigest{1}, testPeers3_1, nil,
		ocrtypes.BinaryNetworkEndpoint2Config{}, ocrtypes.BinaryNetworkEndpoint2Config{})
	require.ErrorContains(t, err, "is not one of the oracles")
}

func TestOCR3_1EndpointBufferSize(t *testing.T) {
	t.Parallel()
	low := 3
	e, err := ocr3_1Factory{net: newNetwork(), peerID: "a", bufferSize: 10}.NewEndpoint(ocrtypes.ConfigDigest{1}, testPeers3_1, nil,
		ocrtypes.BinaryNetworkEndpoint2Config{}, ocrtypes.BinaryNetworkEndpoint2Config{OverrideIncomingMessageBufferSize: &low})
	require.NoError(t, err)
	t.Cleanup(func() { _ = e.Close() })
	assert.Equal(t, 13, cap(e.(*ocr3_1Endpoint).in))
}

func testEndpoints3_1(t *testing.T, net *network, digest ocrtypes.ConfigDigest) (a, b, c *ocr3_1Endpoint) {
	t.Helper()
	endpoints := make([]*ocr3_1Endpoint, len(testPeers3_1))
	for i, peerID := range testPeers3_1 {
		e, err := ocr3_1Factory{net: net, peerID: peerID, bufferSize: 10}.NewEndpoint(digest, testPeers3_1, nil,
			ocrtypes.BinaryNetworkEndpoint2Config{}, ocrtypes.BinaryNetworkEndpoint2Config{})
		require.NoError(t, err)
		t.Cleanup(func() { _ = e.Close() })
		endpoints[i] = e.(*ocr3_1Endpoint)
	}

	return endpoints[0], endpoints[1], endpoints[2]
}

// request sends a request from requester to responder, and is the handle responder gets.
func request(t *testing.T, requester, responder *ocr3_1Endpoint, expiry time.Duration, maxSize int) ocrtypes.RequestHandle {
	t.Helper()
	requester.SendTo(ocrtypes.OutboundBinaryMessageRequest{
		ResponsePolicy: ocrtypes.SingleUseSizedLimitedResponsePolicy{MaxSize: maxSize, ExpiryTimestamp: time.Now().Add(expiry)},
		Payload:        []byte("request"),
		Priority:       ocrtypes.BinaryMessagePriorityLow,
	}, oracleB)
	msg := mustReceive(t, responder)
	req, ok := msg.InboundBinaryMessage.(ocrtypes.InboundBinaryMessageRequest)
	require.True(t, ok, "got %T", msg.InboundBinaryMessage)
	assert.Equal(t, []byte("request"), req.Payload)
	assert.Equal(t, ocrtypes.BinaryMessagePriorityLow, req.Priority)
	return req.RequestHandle
}

// mustReceive is the next message e has. Delivery is synchronous, so a message that was sent is already there.
func mustReceive(t *testing.T, e *ocr3_1Endpoint) ocrtypes.InboundBinaryMessageWithSender {
	t.Helper()
	select {
	case msg := <-e.Receive():
		return msg
	default:
		require.FailNow(t, "no message", "peer %s", e.key.peerID)
		return ocrtypes.InboundBinaryMessageWithSender{}
	}
}

func assertNothing(t *testing.T, endpoints ...*ocr3_1Endpoint) {
	t.Helper()
	for _, e := range endpoints {
		assert.Empty(t, e.in, "peer %s", e.key.peerID)
	}
}
