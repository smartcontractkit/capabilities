package remote

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/smartcontractkit/libocr/commontypes"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"

	"github.com/smartcontractkit/capabilities/libs/capability/ocr/remote/internal/pb"
)

// RegisterServer serves the node's OCR networking as the Network service on s. Its factory hands out the endpoint
// factories for OCR 3 and OCR 3.1, and it may return nil for the OCR 3.1 one while the node serves no OCR 3.1
// networking.
func RegisterServer(s grpc.ServiceRegistrar, lggr logger.Logger,
	factory func(context.Context) (ocrtypes.BinaryNetworkEndpointFactory, ocrtypes.BinaryNetworkEndpoint2Factory, error)) error {
	pb.RegisterNetworkServer(s, &networkServer{lggr: logger.Named(lggr, "OCRNetworkServer"), factory: factory})
	return nil
}

type networkServer struct {
	pb.UnimplementedNetworkServer
	lggr    logger.Logger
	factory func(context.Context) (ocrtypes.BinaryNetworkEndpointFactory, ocrtypes.BinaryNetworkEndpoint2Factory, error)
}

func (s *networkServer) Connect(stream pb.Network_ConnectServer) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if err != nil {
		return err
	}

	open := first.GetOpen()
	if open == nil {
		return status.Error(codes.InvalidArgument, "the first request must open the endpoint")
	}

	digest, err := ocrtypes.BytesToConfigDigest(open.ConfigDigest)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid config digest: %v", err)
	}

	if open.GetDefaultPriorityConfig() != nil {
		return s.connect2(ctx, stream, digest, open)
	}

	factory, _, err := s.factory(ctx)
	if err != nil {
		return status.Errorf(codes.Unavailable, "failed to get the node's OCR network: %v", err)
	}
	if factory == nil {
		return status.Error(codes.Unavailable, "the node lends this process no OCR networking")
	}

	endpoint, err := factory.NewEndpoint(digest, open.PeerIds,
		bootstrappersFromPB(open.Bootstrappers), int(open.F), limitsFromPB(open.Limits))
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "failed to create endpoint: %v", err)
	}

	defer func() {
		if cerr := endpoint.Close(); cerr != nil {
			s.lggr.Warnw("Failed to close endpoint", "configDigest", digest, "err", cerr)
		}
	}()

	if err = endpoint.Start(); err != nil {
		return status.Errorf(codes.FailedPrecondition, "failed to start endpoint: %v", err)
	}

	if err = stream.Send(&pb.EndpointReply{Reply: &pb.EndpointReply_Opened{Opened: &pb.Opened{}}}); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	received := make(chan error, 1)
	go func() { received <- forwardReceived(ctx, endpoint, stream) }()
	err = forwardSent(endpoint, stream)
	cancel()
	return errors.Join(err, <-received)
}

// connect2 serves the rest of a stream whose endpoint is a BinaryNetworkEndpoint2, the endpoint OCR 3.1 runs over.
func (s *networkServer) connect2(ctx context.Context, stream pb.Network_ConnectServer,
	digest ocrtypes.ConfigDigest, open *pb.OpenRequest) error {
	_, factory, err := s.factory(ctx)
	if err != nil {
		return status.Errorf(codes.Unavailable, "failed to get the node's OCR network: %v", err)
	}
	if factory == nil {
		return status.Error(codes.Unavailable, "the node lends this process no OCR 3.1 networking")
	}

	defaultConfig, err := config2FromPB(open.GetDefaultPriorityConfig())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid default priority config: %v", err)
	}

	lowConfig, err := config2FromPB(open.GetLowPriorityConfig())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid low priority config: %v", err)
	}

	// Unlike the OCR 3 endpoint, a BinaryNetworkEndpoint2 has no Start: it serves as soon as it is created.
	endpoint, err := factory.NewEndpoint(digest, open.PeerIds, bootstrappersFromPB(open.Bootstrappers),
		defaultConfig, lowConfig)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "failed to create endpoint: %v", err)
	}

	defer func() {
		if cerr := endpoint.Close(); cerr != nil {
			s.lggr.Warnw("Failed to close endpoint", "configDigest", digest, "err", cerr)
		}
	}()

	if err = stream.Send(&pb.EndpointReply{Reply: &pb.EndpointReply_Opened{Opened: &pb.Opened{}}}); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	// requests holds the handle for each request the endpoint received that may still be responded to, by the handle
	// the process names it by.
	requests := &requests{requests: map[uint64]*request{}}
	received := make(chan error, 1)
	go func() { received <- forwardReceived2(ctx, endpoint, stream, requests) }()
	err = forwardSent2(ctx, endpoint, stream, requests)
	cancel()
	return errors.Join(err, <-received)
}

// request is a request the endpoint received that the process may respond to, by the priority its response must carry.
type request struct {
	handle   ocrtypes.RequestHandle
	priority ocrtypes.BinaryMessageOutboundPriority
}

// maxRequests is how many requests an endpoint's stream holds the handles of. libocr doesn't respond to every
// request, and a request carries no expiry, so past it the oldest is dropped.
const maxRequests = 4096

// requests is the requests an endpoint's stream may still see responses to, at most maxRequests of them.
type requests struct {
	mu       sync.Mutex
	requests map[uint64]*request
	next     uint64
	// oldest is the lowest handle that may still be in requests. Handles are given in order, so it is the oldest
	// request.
	oldest uint64
}

// add names req by a handle for the process, which names it back in its response. Past maxRequests it drops the
// oldest request. A response to it is then dropped too.
func (r *requests) add(req *request) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	r.requests[r.next] = req
	for len(r.requests) > maxRequests {
		delete(r.requests, r.oldest)
		r.oldest++
	}

	return r.next
}

// take is the request the process responded to by handle, which can only be responded to once.
func (r *requests) take(handle uint64) (*request, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	req, ok := r.requests[handle]
	delete(r.requests, handle)
	return req, ok
}

func forwardSent2(ctx context.Context, endpoint ocrtypes.BinaryNetworkEndpoint2, stream pb.Network_ConnectServer,
	requests *requests) error {
	for {
		req, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
				return nil
			}

			return err
		}

		var msg *pb.OutboundMessage
		broadcast := false
		var to commontypes.OracleID
		switch r := req.Request.(type) {
		case *pb.EndpointRequest_SendTo2:
			msg = r.SendTo2.GetMsg()
			to = commontypes.OracleID(r.SendTo2.GetTo()) //nolint:gosec // oracle IDs fit in a uint8
		case *pb.EndpointRequest_Broadcast2:
			msg = r.Broadcast2.GetMsg()
			broadcast = true
		default:
			return status.Errorf(codes.InvalidArgument, "unexpected request %T after the endpoint is open", req.Request)
		}

		if err = sendToEndpoint(endpoint, to, broadcast, msg, requests); err != nil {
			return err
		}
	}
}

// sendToEndpoint gives the endpoint msg, which the process sends to one oracle or to all of them.
func sendToEndpoint(endpoint ocrtypes.BinaryNetworkEndpoint2, to commontypes.OracleID, broadcast bool,
	msg *pb.OutboundMessage, requests *requests) error {
	if msg == nil {
		return status.Error(codes.InvalidArgument, "an outbound message must be set")
	}

	// A wire priority fits in the byte the protocol carries it in.
	priority := ocrtypes.BinaryMessageOutboundPriority(msg.GetPriority()) //nolint:gosec // wire priorities fit in a byte
	switch kind := msg.Kind.(type) {
	case nil:
		if broadcast {
			endpoint.Broadcast(ocrtypes.OutboundBinaryMessagePlain{Payload: msg.Payload, Priority: priority})
		} else {
			endpoint.SendTo(ocrtypes.OutboundBinaryMessagePlain{Payload: msg.Payload, Priority: priority}, to)
		}
	case *pb.OutboundMessage_Request:
		if kind.Request == nil {
			return status.Error(codes.InvalidArgument, "a request must carry its response policy")
		}

		// The node's networking only honors a policy given by value: with a pointer, ragep2p tracks the request with no
		// policy, and the response to it can't be accepted.
		send(endpoint, to, broadcast, ocrtypes.OutboundBinaryMessageRequest{
			ResponsePolicy: ocrtypes.SingleUseSizedLimitedResponsePolicy{
				MaxSize:         int(kind.Request.GetMaxSize()),
				ExpiryTimestamp: time.UnixMilli(kind.Request.GetExpiryUnixMillis()),
			},
			Payload:  msg.Payload,
			Priority: priority,
		})
	case *pb.OutboundMessage_ResponseTo:
		req, ok := requests.take(kind.ResponseTo)
		if !ok {
			// The request was dropped because the table was full, or it was already answered. The remote oracle
			// copes with a request that gets no response, so only this response is dropped.
			return nil
		}

		// The response must carry its request's priority, whatever the process claims, or the node's networking
		// drops it.
		send(endpoint, to, broadcast, ocrtypes.MustMakeOutboundBinaryMessageResponse(req.handle, msg.Payload, req.priority))
	default:
		return status.Errorf(codes.InvalidArgument, "unknown outbound message kind %T", msg.Kind)
	}

	return nil
}

// send is msg to one oracle, or to every oracle of the endpoint for a broadcast.
func send[MSG ocrtypes.OutboundBinaryMessage](endpoint ocrtypes.BinaryNetworkEndpoint2, to commontypes.OracleID,
	broadcast bool, msg MSG) {
	if broadcast {
		endpoint.Broadcast(msg)
	} else {
		endpoint.SendTo(msg, to)
	}
}

func forwardReceived2(ctx context.Context, endpoint ocrtypes.BinaryNetworkEndpoint2, stream pb.Network_ConnectServer,
	requests *requests) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-endpoint.Receive():
			if !ok {
				return nil
			}

			inbound, err := inboundToPB(requests, msg)
			if err != nil {
				return err
			}

			err = stream.Send(&pb.EndpointReply{Reply: &pb.EndpointReply_Message2{Message2: inbound}})
			if err != nil {
				return err
			}
		}
	}
}

// inboundToPB is msg as the process expects it on the wire. A request is named by a fresh handle the process responds
// through.
func inboundToPB(requests *requests, msg ocrtypes.InboundBinaryMessageWithSender) (*pb.InboundMessage, error) {
	inbound := &pb.InboundMessage{Payload: msg.GetPayload(), Sender: uint32(msg.Sender)}
	switch m := msg.InboundBinaryMessage.(type) {
	case ocrtypes.InboundBinaryMessagePlain:
		inbound.Kind = pb.MessageKind_PLAIN
		inbound.Priority = int32(m.Priority)
	case ocrtypes.InboundBinaryMessageRequest:
		inbound.Kind = pb.MessageKind_REQUEST
		inbound.Priority = int32(m.Priority)
		inbound.RequestHandle = requests.add(&request{handle: m.RequestHandle, priority: m.Priority})
	case ocrtypes.InboundBinaryMessageResponse:
		inbound.Kind = pb.MessageKind_RESPONSE
		inbound.Priority = int32(m.Priority)
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "the node's endpoint received an unknown message %T",
			msg.InboundBinaryMessage)
	}

	return inbound, nil
}

func bootstrappersToPB(locators []commontypes.BootstrapperLocator) []*pb.BootstrapperLocator {
	out := make([]*pb.BootstrapperLocator, len(locators))
	for i, l := range locators {
		out[i] = &pb.BootstrapperLocator{PeerId: l.PeerID, Addrs: l.Addrs}
	}

	return out
}

func bootstrappersFromPB(locators []*pb.BootstrapperLocator) []commontypes.BootstrapperLocator {
	out := make([]commontypes.BootstrapperLocator, len(locators))
	for i, l := range locators {
		out[i] = commontypes.BootstrapperLocator{PeerID: l.PeerId, Addrs: l.Addrs}
	}

	return out
}

func limitsToPB(l ocrtypes.BinaryNetworkEndpointLimits) *pb.EndpointLimits {
	return &pb.EndpointLimits{
		MaxMessageLength:          int64(l.MaxMessageLength),
		MessagesRatePerOracle:     l.MessagesRatePerOracle,
		MessagesCapacityPerOracle: int64(l.MessagesCapacityPerOracle),
		BytesRatePerOracle:        l.BytesRatePerOracle,
		BytesCapacityPerOracle:    int64(l.BytesCapacityPerOracle),
	}
}

func limitsFromPB(l *pb.EndpointLimits) ocrtypes.BinaryNetworkEndpointLimits {
	return ocrtypes.BinaryNetworkEndpointLimits{
		MaxMessageLength:          int(l.GetMaxMessageLength()),
		MessagesRatePerOracle:     l.GetMessagesRatePerOracle(),
		MessagesCapacityPerOracle: int(l.GetMessagesCapacityPerOracle()),
		BytesRatePerOracle:        l.GetBytesRatePerOracle(),
		BytesCapacityPerOracle:    int(l.GetBytesCapacityPerOracle()),
	}
}

func forwardSent(endpoint commontypes.BinaryNetworkEndpoint, stream pb.Network_ConnectServer) error {
	for {
		req, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
				return nil
			}

			return err
		}

		switch r := req.Request.(type) {
		case *pb.EndpointRequest_SendTo:
			endpoint.SendTo(r.SendTo.Payload, commontypes.OracleID(r.SendTo.To)) //nolint:gosec // oracle IDs fit in a uint8
		case *pb.EndpointRequest_Broadcast:
			endpoint.Broadcast(r.Broadcast.GetPayload())
		default:
			return status.Errorf(codes.InvalidArgument, "unexpected request %T after the endpoint is open", req.Request)
		}
	}
}

func forwardReceived(ctx context.Context, endpoint commontypes.BinaryNetworkEndpoint, stream pb.Network_ConnectServer) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-endpoint.Receive():
			if !ok {
				return nil
			}

			err := stream.Send(&pb.EndpointReply{Reply: &pb.EndpointReply_Message{Message: &pb.Message{
				Payload: msg.Msg,
				Sender:  uint32(msg.Sender),
			}}})
			if err != nil {
				return err
			}
		}
	}
}

func config2FromPB(c *pb.Endpoint2Config) (ocrtypes.BinaryNetworkEndpoint2Config, error) {
	if c == nil {
		return ocrtypes.BinaryNetworkEndpoint2Config{}, nil
	}

	config := ocrtypes.BinaryNetworkEndpoint2Config{BinaryNetworkEndpointLimits: limitsFromPB(c.GetLimits())}
	if size := c.OverrideIncomingMessageBufferSize; size != nil {
		if *size < 0 || *size > math.MaxInt {
			return ocrtypes.BinaryNetworkEndpoint2Config{}, errors.New("bad override_incoming_message_buffer_size")
		}

		incoming := int(*size)
		config.OverrideIncomingMessageBufferSize = &incoming
	}

	if size := c.OverrideOutgoingMessageBufferSize; size != nil {
		if *size < 0 || *size > math.MaxInt {
			return ocrtypes.BinaryNetworkEndpoint2Config{}, errors.New("bad override_outgoing_message_buffer_size")
		}

		outgoing := int(*size)
		config.OverrideOutgoingMessageBufferSize = &outgoing
	}

	return config, nil
}
