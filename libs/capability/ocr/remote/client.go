package remote

import (
	"context"
	"errors"
	"fmt"
	"sync"

	ragetypes "github.com/smartcontractkit/libocr/ragep2p/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/smartcontractkit/libocr/commontypes"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"

	"github.com/smartcontractkit/capabilities/libs/capability/ocr/remote/internal/pb"
)

// MaxMessageSize is the largest gRPC message between a node and a process: an OCR message as large as libocr allows,
// with room for its framing. gRPC's 4 MiB default would break an endpoint's stream on a large message, such as a
// leader's proposal carrying many observations; the endpoint on the node still enforces the oracle's own limits. The
// server [RegisterServer] serves on must receive messages this large.
const MaxMessageSize = ragetypes.MaxMessageLength + 1024

// NewClient is the BinaryNetworkEndpointFactory and the BinaryNetworkEndpoint2Factory served by RegisterServer on
// conn, for the node whose peer is peerID. The first is the endpoint of OCR 3, the second of OCR 3.1.
func NewClient(lggr logger.Logger, conn grpc.ClientConnInterface, peerID string) (
	ocrtypes.BinaryNetworkEndpointFactory, ocrtypes.BinaryNetworkEndpoint2Factory) {
	f := &endpointFactory{lggr: logger.Named(lggr, "OCRNetworkClient"), client: pb.NewNetworkClient(conn), peerID: peerID}
	return f, &endpointFactory2{endpointFactory: f}
}

// outboundBufferSize is how many messages an endpoint holds for the host before dropping the oldest.
const outboundBufferSize = 1024

var _ ocrtypes.BinaryNetworkEndpointFactory = (*endpointFactory)(nil)

type endpointFactory struct {
	lggr   logger.Logger
	client pb.NetworkClient
	peerID string
}

func (f *endpointFactory) PeerID() string { return f.peerID }

func (f *endpointFactory) NewEndpoint(digest ocrtypes.ConfigDigest, peerIDs []string,
	bootstrappers []commontypes.BootstrapperLocator, failureThreshold int,
	limits ocrtypes.BinaryNetworkEndpointLimits) (commontypes.BinaryNetworkEndpoint, error) {
	s, err := f.connect(digest)
	if err != nil {
		return nil, err
	}

	sendErr := s.rpc.Send(&pb.EndpointRequest{Request: &pb.EndpointRequest_Open{Open: &pb.OpenRequest{
		ConfigDigest:  digest[:],
		PeerIds:       peerIDs,
		Bootstrappers: bootstrappersToPB(bootstrappers),
		F:             int64(failureThreshold),
		Limits:        limitsToPB(limits),
	}}})
	return opened[commontypes.BinaryNetworkEndpoint](s, sendErr, func() commontypes.BinaryNetworkEndpoint {
		return &endpoint{stream: s, received: make(chan commontypes.BinaryMessageWithSender)}
	})
}

var _ ocrtypes.BinaryNetworkEndpoint2Factory = (*endpointFactory2)(nil)

// endpointFactory2 is the node's networking for the endpoints OCR 3.1 runs over, which it serves over the same
// connection as its OCR 3 networking.
type endpointFactory2 struct {
	*endpointFactory
}

func (f *endpointFactory2) NewEndpoint(digest ocrtypes.ConfigDigest, peerIDs []string,
	bootstrappers []commontypes.BootstrapperLocator, defaultPriorityConfig,
	lowPriorityConfig ocrtypes.BinaryNetworkEndpoint2Config) (ocrtypes.BinaryNetworkEndpoint2, error) {
	s, err := f.connect(digest)
	if err != nil {
		return nil, err
	}

	sendErr := s.rpc.Send(&pb.EndpointRequest{Request: &pb.EndpointRequest_Open{Open: &pb.OpenRequest{
		ConfigDigest:          digest[:],
		PeerIds:               peerIDs,
		Bootstrappers:         bootstrappersToPB(bootstrappers),
		DefaultPriorityConfig: config2ToPB(defaultPriorityConfig),
		LowPriorityConfig:     config2ToPB(lowPriorityConfig),
	}}})
	return opened[ocrtypes.BinaryNetworkEndpoint2](s, sendErr, func() ocrtypes.BinaryNetworkEndpoint2 {
		e := &endpoint2{stream: s, received: make(chan ocrtypes.InboundBinaryMessageWithSender)}
		// Unlike the OCR 3 endpoint, whose host starts it, a BinaryNetworkEndpoint2 serves its host as soon as it is
		// opened.
		e.start()
		return e
	})
}

// connect opens the stream an endpoint lives on.
func (f *endpointFactory) connect(digest ocrtypes.ConfigDigest) (*stream, error) {
	ctx, cancel := context.WithCancel(context.Background())
	rpc, err := f.client.Connect(ctx, grpc.MaxCallRecvMsgSize(MaxMessageSize))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to connect endpoint: %w", err)
	}

	return &stream{
		lggr:     logger.With(f.lggr, "configDigest", digest),
		done:     ctx.Done(),
		cancel:   cancel,
		rpc:      rpc,
		outbound: make(chan *pb.EndpointRequest, outboundBufferSize),
	}, nil
}

// opened finishes opening an endpoint whose open request was sent, with sendErr from sending it. Its host answers
// with opened once the endpoint exists, and the endpoint is closed if it answers with anything else.
func opened[E any](s *stream, sendErr error, endpoint func() E) (E, error) {
	if sendErr != nil {
		_ = s.Close()
		return zero[E](), fmt.Errorf("failed to open endpoint: %w", sendErr)
	}

	reply, err := s.rpc.Recv()
	if err != nil {
		_ = s.Close()
		return zero[E](), fmt.Errorf("failed to open endpoint: %w", err)
	}

	if reply.GetOpened() == nil {
		_ = s.Close()
		return zero[E](), fmt.Errorf("expected the endpoint to be opened, got %T", reply.Reply)
	}

	return endpoint(), nil
}

func zero[E any]() E { var zero E; return zero }

// stream is the part of an endpoint OCR 3's and OCR 3.1's share: the stream to the node it lives on, the requests it
// queues on that stream, and its lifecycle.
type stream struct {
	lggr logger.Logger
	done <-chan struct{}
	// cancel closes the endpoint's side of rpc, which ends the stream.
	cancel   context.CancelFunc
	rpc      pb.Network_ConnectClient
	outbound chan *pb.EndpointRequest

	startOnce sync.Once
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func (s *stream) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		s.wg.Wait()
	})

	return nil
}

func (s *stream) sendLoop() {
	for {
		select {
		case <-s.done:
			return
		case req := <-s.outbound:
			if err := s.rpc.Send(req); err != nil {
				s.logStreamErr("Failed to send OCR message", err)
				return
			}
		}
	}
}

func (s *stream) enqueue(req *pb.EndpointRequest) {
	for {
		select {
		case s.outbound <- req:
			return
		default:
		}

		select {
		case <-s.outbound:
			s.lggr.Warn("Dropped the oldest outbound OCR message, the buffer is full")
		default:
		}
	}
}

func (s *stream) logStreamErr(msg string, err error) {
	if s.closed() || errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		return
	}

	s.lggr.Errorw(msg+", the endpoint is closed", "err", err)
}

func (s *stream) closed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

var _ commontypes.BinaryNetworkEndpoint = (*endpoint)(nil)

// endpoint is a BinaryNetworkEndpoint on the host, for the life of one stream.
type endpoint struct {
	*stream
	received chan commontypes.BinaryMessageWithSender
}

func (e *endpoint) Start() error {
	e.startOnce.Do(func() {
		e.wg.Go(e.sendLoop)
		e.wg.Go(e.receiveLoop)
	})

	return nil
}

func (e *endpoint) SendTo(payload []byte, to commontypes.OracleID) {
	e.enqueue(&pb.EndpointRequest{Request: &pb.EndpointRequest_SendTo{SendTo: &pb.SendToRequest{
		Payload: payload,
		To:      uint32(to),
	}}})
}

func (e *endpoint) Broadcast(payload []byte) {
	e.enqueue(&pb.EndpointRequest{Request: &pb.EndpointRequest_Broadcast{Broadcast: &pb.BroadcastRequest{Payload: payload}}})
}

func (e *endpoint) Receive() <-chan commontypes.BinaryMessageWithSender { return e.received }

func (e *endpoint) receiveLoop() {
	for {
		reply, err := e.rpc.Recv()
		if err != nil {
			e.logStreamErr("Failed to receive OCR message", err)
			return
		}

		msg := reply.GetMessage()
		if msg == nil {
			e.lggr.Warnw("Ignoring unexpected reply", "reply", fmt.Sprintf("%T", reply.Reply))
			continue
		}

		select {
		case <-e.done:
			return
		case e.received <- commontypes.BinaryMessageWithSender{Msg: msg.Payload, Sender: commontypes.OracleID(msg.Sender)}: //nolint:gosec // oracle IDs fit in a uint8
		}
	}
}

var _ ocrtypes.BinaryNetworkEndpoint2 = (*endpoint2)(nil)

// endpoint2 is a BinaryNetworkEndpoint2 on the host, for the life of one stream.
type endpoint2 struct {
	*stream
	received chan ocrtypes.InboundBinaryMessageWithSender
}

func (e *endpoint2) start() {
	e.startOnce.Do(func() {
		e.wg.Go(e.sendLoop)
		e.wg.Go(e.receiveLoop)
	})
}

func (e *endpoint2) SendTo(msg ocrtypes.OutboundBinaryMessage, to commontypes.OracleID) {
	out := e.outboundMessage(msg)
	if out == nil {
		return
	}

	e.enqueue(&pb.EndpointRequest{Request: &pb.EndpointRequest_SendTo2{SendTo2: &pb.SendTo2Request{
		Msg: out,
		To:  uint32(to),
	}}})
}

func (e *endpoint2) Broadcast(msg ocrtypes.OutboundBinaryMessage) {
	out := e.outboundMessage(msg)
	if out == nil {
		return
	}

	e.enqueue(&pb.EndpointRequest{Request: &pb.EndpointRequest_Broadcast2{Broadcast2: &pb.Broadcast2Request{Msg: out}}})
}

func (e *endpoint2) Receive() <-chan ocrtypes.InboundBinaryMessageWithSender { return e.received }

func (e *endpoint2) receiveLoop() {
	for {
		reply, err := e.rpc.Recv()
		if err != nil {
			e.logStreamErr("Failed to receive OCR message", err)
			return
		}

		msg := reply.GetMessage2()
		if msg == nil {
			e.lggr.Warnw("Ignoring unexpected reply", "reply", fmt.Sprintf("%T", reply.Reply))
			continue
		}

		inbound, err := inboundFromPB(e, msg)
		if err != nil {
			e.lggr.Errorw("Ignoring inbound OCR message the node malformed", "err", err)
			continue
		}

		select {
		case <-e.done:
			return
		case e.received <- ocrtypes.InboundBinaryMessageWithSender{ //nolint:gosec // oracle IDs fit in a uint8
			InboundBinaryMessage: inbound,
			Sender:               commontypes.OracleID(msg.Sender), //nolint:gosec // oracle IDs fit in a uint8
		}:
		}
	}
}

// inboundFromPB is msg as an InboundBinaryMessage, whose requests the endpoint can respond to through the handle the
// node named.
func inboundFromPB(e *endpoint2, msg *pb.InboundMessage) (ocrtypes.InboundBinaryMessage, error) {
	// A wire priority fits in the byte the protocol carries it in.
	priority := ocrtypes.BinaryMessageOutboundPriority(msg.Priority) //nolint:gosec // wire priorities fit in a byte
	switch msg.GetKind() {
	case pb.MessageKind_PLAIN:
		return ocrtypes.InboundBinaryMessagePlain{Payload: msg.Payload, Priority: priority}, nil
	case pb.MessageKind_REQUEST:
		return ocrtypes.InboundBinaryMessageRequest{
			RequestHandle: &requestHandle{endpoint: e, id: msg.GetRequestHandle(), priority: priority},
			Payload:       msg.Payload,
			Priority:      priority,
		}, nil
	case pb.MessageKind_RESPONSE:
		return ocrtypes.InboundBinaryMessageResponse{Payload: msg.Payload, Priority: priority}, nil
	default:
		return nil, fmt.Errorf("unknown message kind %d", msg.GetKind())
	}
}

// requestHandle responds to a request the host received, naming it by the handle the node gave the request.
type requestHandle struct {
	endpoint *endpoint2
	id       uint64
	priority ocrtypes.BinaryMessageOutboundPriority
}

var _ ocrtypes.RequestHandle = (*requestHandle)(nil)

func (h *requestHandle) MakeResponse(payload []byte) ocrtypes.OutboundBinaryMessageResponse {
	// A response's priority must match its request's, or the node's networking drops it.
	return ocrtypes.MustMakeOutboundBinaryMessageResponse(h, payload, h.priority)
}

// outboundMessage is msg as the node's networking expects it on the wire, or nil if it cannot be carried, which the
// endpoint drops.
func (e *endpoint2) outboundMessage(msg ocrtypes.OutboundBinaryMessage) *pb.OutboundMessage {
	out := &pb.OutboundMessage{Payload: msg.GetPayload()}
	switch msg := msg.(type) {
	case ocrtypes.OutboundBinaryMessagePlain:
		out.Priority = int32(msg.Priority)
	case ocrtypes.OutboundBinaryMessageRequest:
		out.Priority = int32(msg.Priority)
		// libocr's oracles give the policy by value, which is the only form its networking carries.
		policy, ok := msg.ResponsePolicy.(ocrtypes.SingleUseSizedLimitedResponsePolicy)
		if !ok {
			e.lggr.Errorw("Dropping an outbound OCR request whose response policy the wire cannot carry",
				"policy", fmt.Sprintf("%T", msg.ResponsePolicy))
			return nil
		}

		out.Kind = &pb.OutboundMessage_Request{Request: &pb.ResponsePolicy{
			MaxSize:          int64(policy.MaxSize),
			ExpiryUnixMillis: policy.ExpiryTimestamp.UnixMilli(),
		}}
	case ocrtypes.OutboundBinaryMessageResponse:
		out.Priority = int32(msg.Priority)
		// A response can only name a request this endpoint received, whose handle is ours, so the claim always holds.
		handle := ocrtypes.MustGetOutboundBinaryMessageResponseRequestHandle(msg).(*requestHandle) //nolint:forcetypeassert
		out.Kind = &pb.OutboundMessage_ResponseTo{ResponseTo: handle.id}
	}
	return out
}

func config2ToPB(c ocrtypes.BinaryNetworkEndpoint2Config) *pb.Endpoint2Config {
	return &pb.Endpoint2Config{
		Limits:                            limitsToPB(c.BinaryNetworkEndpointLimits),
		OverrideIncomingMessageBufferSize: overrideBufferSize(c.OverrideIncomingMessageBufferSize),
		OverrideOutgoingMessageBufferSize: overrideBufferSize(c.OverrideOutgoingMessageBufferSize),
	}
}

func overrideBufferSize(size *int) *int64 {
	if size == nil {
		return nil
	}

	out := int64(*size)
	return &out
}
