package ocr

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/smartcontractkit/libocr/commontypes"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

// ocr3_1Factory makes the endpoints of OCR 3.1 oracles on the in-process network. The endpoints keep the rules that
// ragep2p applies to requests and responses, so that a plugin that breaks them fails in an embedded run too.
type ocr3_1Factory struct {
	net        *network
	peerID     string
	bufferSize int
}

var _ ocrtypes.BinaryNetworkEndpoint2Factory = ocr3_1Factory{}

func (f ocr3_1Factory) PeerID() string { return f.peerID }

func (f ocr3_1Factory) NewEndpoint(
	digest ocrtypes.ConfigDigest,
	peerIDs []string,
	_ []commontypes.BootstrapperLocator,
	defaultPriority ocrtypes.BinaryNetworkEndpoint2Config,
	lowPriority ocrtypes.BinaryNetworkEndpoint2Config,
) (ocrtypes.BinaryNetworkEndpoint2, error) {
	if !slices.Contains(peerIDs, f.peerID) {
		return nil, fmt.Errorf("peer %s is not one of the oracles of config digest %s", f.peerID, digest)
	}

	// One channel holds the messages of both priorities, so it holds as many as the two would.
	size := incomingBufferSize(defaultPriority, f.bufferSize) + incomingBufferSize(lowPriority, f.bufferSize)
	e := &ocr3_1Endpoint{
		net:     f.net,
		key:     endpointKey{digest: digest, peerID: f.peerID},
		peerIDs: slices.Clone(peerIDs),
		in:      make(chan ocrtypes.InboundBinaryMessageWithSender, size),
		closed:  make(chan struct{}),
	}

	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	if _, exists := f.net.ocr3_1[e.key]; exists {
		return nil, fmt.Errorf("peer %s already has an OCR 3.1 endpoint for config digest %s", f.peerID, digest)
	}

	f.net.ocr3_1[e.key] = e
	return e, nil
}

func incomingBufferSize(config ocrtypes.BinaryNetworkEndpoint2Config, fallback int) int {
	if config.OverrideIncomingMessageBufferSize != nil {
		return *config.OverrideIncomingMessageBufferSize
	}

	return fallback
}

type ocr3_1Endpoint struct {
	net     *network
	key     endpointKey
	peerIDs []string
	in      chan ocrtypes.InboundBinaryMessageWithSender

	closeOnce sync.Once
	closed    chan struct{}
}

var _ ocrtypes.BinaryNetworkEndpoint2 = (*ocr3_1Endpoint)(nil)

func (e *ocr3_1Endpoint) SendTo(msg ocrtypes.OutboundBinaryMessage, to commontypes.OracleID) {
	if int(to) >= len(e.peerIDs) {
		return
	}

	e.send(msg, e.peerIDs[to])
}

func (e *ocr3_1Endpoint) Broadcast(msg ocrtypes.OutboundBinaryMessage) {
	for _, peerID := range e.peerIDs {
		e.send(msg, peerID)
	}
}

func (e *ocr3_1Endpoint) send(msg ocrtypes.OutboundBinaryMessage, peerID string) {
	switch m := msg.(type) {
	case ocrtypes.OutboundBinaryMessagePlain:
		if !knownPriority(m.Priority) {
			return
		}

		e.deliver(e.peer(peerID), ocrtypes.InboundBinaryMessagePlain{Payload: slices.Clone(m.Payload), Priority: m.Priority})
	case ocrtypes.OutboundBinaryMessageRequest:
		if !knownPriority(m.Priority) {
			return
		}

		// Each recipient gets its own handle, as ragep2p gives each stream its own request.
		handle := &requestHandle{
			requester: e,
			responder: endpointKey{digest: e.key.digest, peerID: peerID},
			priority:  m.Priority,
		}
		if policy, ok := m.ResponsePolicy.(ocrtypes.SingleUseSizedLimitedResponsePolicy); ok {
			handle.policy = &policy
		}

		e.deliver(e.peer(peerID), ocrtypes.InboundBinaryMessageRequest{
			RequestHandle: handle,
			Payload:       slices.Clone(m.Payload),
			Priority:      m.Priority,
		})
	case ocrtypes.OutboundBinaryMessageResponse:
		handle, ok := ocrtypes.MustGetOutboundBinaryMessageResponseRequestHandle(m).(*requestHandle)
		if !ok || !handle.accept(e.key, peerID, m) {
			return
		}

		// A requester that has closed is no longer registered, and a new endpoint with its key did not make the request.
		if e.peer(peerID) != handle.requester {
			return
		}

		e.deliver(handle.requester, ocrtypes.InboundBinaryMessageResponse{Payload: slices.Clone(m.Payload), Priority: m.Priority})
	}
}

func (e *ocr3_1Endpoint) peer(peerID string) *ocr3_1Endpoint {
	e.net.mu.Lock()
	defer e.net.mu.Unlock()
	return e.net.ocr3_1[endpointKey{digest: e.key.digest, peerID: peerID}]
}

func (e *ocr3_1Endpoint) deliver(peer *ocr3_1Endpoint, msg ocrtypes.InboundBinaryMessage) {
	if peer == nil {
		return
	}

	sender, ok := senderIndex(peer.peerIDs, e.key.peerID)
	if !ok {
		return
	}

	select {
	case <-peer.closed:
	case peer.in <- ocrtypes.InboundBinaryMessageWithSender{InboundBinaryMessage: msg, Sender: sender}:
	default:
	}
}

func (e *ocr3_1Endpoint) Receive() <-chan ocrtypes.InboundBinaryMessageWithSender { return e.in }

func (e *ocr3_1Endpoint) Close() error {
	e.closeOnce.Do(func() {
		close(e.closed)
		e.net.mu.Lock()
		delete(e.net.ocr3_1, e.key)
		e.net.mu.Unlock()
	})
	return nil
}

func knownPriority(p ocrtypes.BinaryMessageOutboundPriority) bool {
	return p == ocrtypes.BinaryMessagePriorityDefault || p == ocrtypes.BinaryMessagePriorityLow
}

// requestHandle is a request as its recipient holds it. It accepts the responses that ragep2p accepts.
type requestHandle struct {
	requester *ocr3_1Endpoint
	responder endpointKey
	priority  ocrtypes.BinaryMessageOutboundPriority

	mu sync.Mutex
	// policy is nil when the request has no policy that ragep2p knows, or when a response has used it.
	policy *ocrtypes.SingleUseSizedLimitedResponsePolicy
}

func (h *requestHandle) MakeResponse(payload []byte) ocrtypes.OutboundBinaryMessageResponse {
	return ocrtypes.MustMakeOutboundBinaryMessageResponse(h, payload, h.priority)
}

// accept is whether the requester gets msg, sent by from to peerID. A response on another stream (other endpoints or
// another priority) leaves the request open. A response on the stream of the request uses it, even when it is
// rejected because it is late or too large.
func (h *requestHandle) accept(from endpointKey, peerID string, msg ocrtypes.OutboundBinaryMessageResponse) bool {
	if from != h.responder || peerID != h.requester.key.peerID || msg.Priority != h.priority {
		return false
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	policy := h.policy
	h.policy = nil
	return policy != nil && time.Now().Before(policy.ExpiryTimestamp) && len(msg.Payload) <= policy.MaxSize
}
