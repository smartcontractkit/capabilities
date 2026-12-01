package oracle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/shopspring/decimal"
	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"github.com/smartcontractkit/libocr/quorumhelper"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/smartcontractkit/chainlink-protos/cre/go/values/pb"

	"github.com/smartcontractkit/capabilities/libs/chainconsensus/metrics"
	ctypes "github.com/smartcontractkit/capabilities/libs/chainconsensus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
)

const (
	// OCRRoundMaxBatchSize - defines max number of requests that this node will process in a round, if requested by another node.
	// Needed to allow graceful roll out of OCRBatchSize increase.
	OCRRoundMaxBatchSize = 1000

	// MaxAggregatableExponent bounds the base-10 exponent of an aggregatable value. Comparing
	// decimals with different exponents rescales them to a common exponent, and that cost grows
	// with the exponent gap. Every in-tree producer reports exponent 0; the symmetric window
	// leaves room for scaled values.
	MaxAggregatableExponent = 128
)

var _ ocr3types.ReportingPlugin[[]byte] = (*reportingPlugin)(nil)

type Config struct {
	ocr3types.ReportingPluginConfig
	MaxBatchSize            int // max number of requests that this node will try to process in a single round
	MaxObservationLength    int // max length of observation in bytes
	MaxReportLengthBytes    int // max length of report in bytes
	MaxReportCount          int // max number of reports in a single round
	MinResponsesToAggregate int // minimum responses to aggregate to accept a read value; 0 means use F+1
}

// matchingThreshold returns the minimum number of nodes that must report identical
// observations for a read value to be accepted. When MinIdenticalObservations is
// zero the default of F+1 is used.
func (c Config) matchingThreshold() int {
	if c.MinResponsesToAggregate > 0 {
		return c.MinResponsesToAggregate
	}
	return c.F + 1
}

type reportingPlugin struct {
	config                       Config
	logger                       logger.SugaredLogger
	blocksProvider               BlocksProvider
	requestsStore                RequestsHandler
	metrics                      metrics.ConsensusMetrics
	enableMissingRequestRecovery limits.GateLimiter
	enableRequestIDDedupe        limits.GateLimiter
}

func newReportingPlugin(
	config Config,
	logger logger.SugaredLogger,
	blocksProvider BlocksProvider,
	requestsStore RequestsHandler,
	metrics metrics.ConsensusMetrics,
	limitsFactory limits.Factory,
) (*reportingPlugin, error) {
	rp := &reportingPlugin{
		config:         config,
		logger:         logger,
		blocksProvider: blocksProvider,
		requestsStore:  requestsStore,
		metrics:        metrics,
	}

	var err error
	rp.enableMissingRequestRecovery, err = limits.MakeGateLimiter(limitsFactory, cresettings.Default.MissingRequestRecoveryEnabled)
	if err != nil {
		return nil, fmt.Errorf("failed to create missing request recovery gate limiter: %w", err)
	}

	rp.enableRequestIDDedupe, err = limits.MakeGateLimiter(limitsFactory, cresettings.Default.RequestIDDedupeEnabled)
	if err != nil {
		return nil, fmt.Errorf("failed to create request ID dedupe gate limiter: %w", err)
	}

	return rp, nil
}

func (rp *reportingPlugin) Query(ctx context.Context, outctx ocr3types.OutcomeContext) (types.Query, error) {
	ids, err := rp.requestsStore.GetRequestIDs(rp.config.MaxBatchSize)
	if err != nil {
		return types.Query{}, fmt.Errorf("failed to get request ready for processing IDs: %w", err)
	}

	rp.logger.Debugw("Query complete", "ids", ids)
	return proto.Marshal(&ctypes.Query{RequestIDs: ids})
}

func (rp *reportingPlugin) tryUnmarshalPreviousOutcome(outctx ocr3types.OutcomeContext) *ctypes.Outcome {
	if len(outctx.PreviousOutcome) == 0 {
		return nil
	}

	var previousOutcome ctypes.Outcome
	err := proto.Unmarshal(outctx.PreviousOutcome, &previousOutcome)
	if err != nil {
		rp.logger.Warnw("Failed to unmarshal previous outcome", "err", err, "previousOutcome", hex.EncodeToString(outctx.PreviousOutcome))
		return nil
	}

	return &previousOutcome
}

func (rp *reportingPlugin) populateHeightFromPreviousOutcome(
	observation *ctypes.Observation,
	previousOutcome *ctypes.Outcome,
) {
	if previousOutcome == nil {
		return
	}

	prevChainHeight := previousOutcome.ChainHeight
	observation.ChainHeight.Finalized = max(observation.ChainHeight.Finalized, prevChainHeight.Finalized)
	observation.ChainHeight.Safe = max(observation.ChainHeight.Safe, prevChainHeight.Safe, observation.ChainHeight.Finalized)
	observation.ChainHeight.Latest = max(observation.ChainHeight.Latest, prevChainHeight.Latest, observation.ChainHeight.Safe)
}
func getRequestIDsFromObservation(ob *ctypes.Observation) []string {
	requestIDs := make([]string, 0, len(ob.Observations))
	for requestID := range ob.Observations {
		requestIDs = append(requestIDs, requestID)
	}

	return requestIDs
}
func (rp *reportingPlugin) Observation(
	ctx context.Context,
	outctx ocr3types.OutcomeContext,
	rawQuery types.Query,
) (types.Observation, error) {
	var query ctypes.Query
	if err := proto.Unmarshal(rawQuery, &query); err != nil {
		return nil, fmt.Errorf("failed to unmarshal request IDs: %w", err)
	}

	if len(query.RequestIDs) > rp.config.MaxBatchSize {
		return nil, fmt.Errorf("too many request IDs: got %d, expected %d", len(query.RequestIDs), rp.config.MaxBatchSize)
	}

	chainHeight := ctypes.ChainHeight{
		Finalized: rp.blocksProvider.GetFinalized(),
		Safe:      rp.blocksProvider.GetSafe(),
		Latest:    rp.blocksProvider.GetLatest(),
	}
	observation := &ctypes.Observation{ChainHeight: &chainHeight, Observations: make(map[string]*ctypes.RequestObservation, len(query.RequestIDs))}

	previousOutcome := rp.tryUnmarshalPreviousOutcome(outctx)
	rp.populateHeightFromPreviousOutcome(observation, previousOutcome)

	err := validateChainHeight(observation.ChainHeight)
	if err != nil {
		return nil, fmt.Errorf("invalid chain height: %w", err)
	}

	rp.logger.Infow("Captures chain observations",
		"finalized", observation.ChainHeight.Finalized,
		"safe", observation.ChainHeight.Safe,
		"latest", observation.ChainHeight.Latest)

	roundRequestIDs := make(map[string]struct{}, len(query.RequestIDs))
	for _, requestID := range query.RequestIDs {
		roundRequestIDs[requestID] = struct{}{}
	}

	// suggest requests to be processed in the next round
	observation.MissingRequestIDs, err = rp.getMissingRequestIDs(roundRequestIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to get missing request IDs: %w", err)
	}

	// due to errors in ragep2p, leader might have not received all requests, thus they are missing in the query.
	// Since F+1 nodes agreed in previous round on which requests are missing, it's safe to try to add observations
	// for those before processing the current query.
	err = rp.addObservationsOfPrevMissingRequests(ctx, roundRequestIDs, previousOutcome, observation)
	if err != nil {
		return nil, fmt.Errorf("failed to add observations for missing requests from previous outcome: %w", err)
	}

	open, err := rp.enableMissingRequestRecovery.IsOpen(ctx)
	if err != nil {
		rp.logger.Errorw("error checking if enableMissingRequestRecovery is enabled", "error", err)
	}
	observation.EnableMissingRequestRecovery = open

	open, err = rp.enableRequestIDDedupe.IsOpen(ctx)
	if err != nil {
		rp.logger.Errorw("error checking if enableRequestIDDedupe is enabled", "error", err)
	}
	observation.EnableRequestIDDedupe = open

	// add observations for requests provided by the leader in the query
	err = rp.addObservations(ctx, query.RequestIDs, observation)
	if err != nil {
		return nil, fmt.Errorf("failed to add observations for requests: %w", err)
	}

	rp.logger.Debugw("Observation complete", "requestIDs", getRequestIDsFromObservation(observation))
	rp.logger.Tracew("Observation", "observation", observation)

	rawObservation, err := proto.Marshal(observation)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal observation: %w", err)
	}

	rp.metrics.RecordRoundObservationSize(ctx, len(rawObservation))
	return rawObservation, nil
}

func (rp *reportingPlugin) addObservations(ctx context.Context, requestIDs []string, observation *ctypes.Observation) error {
	const observationFieldProtoKey = 2
	currentSize := proto.Size(observation)
	for _, requestID := range requestIDs {
		_, ok := observation.Observations[requestID]
		if ok {
			continue
		}

		request, ok := rp.requestsStore.GetRequest(requestID)
		if !ok {
			continue
		}

		reqObservation, err := request.GetOCRObservation()
		if err != nil {
			rp.logger.Errorw("Failed to get observation for a request - skipping", "requestID", requestID, "err", err)
			continue
		}

		if reqObservation == nil {
			rp.logger.Debugw("No observation for request", "requestID", requestID)
			continue
		}

		newSize, ok := hasCapacityToAdd(currentSize, observationFieldProtoKey, requestID, reqObservation, rp.config.MaxObservationLength)
		if !ok {
			rp.logger.Info("Observation exceeds max size, skipping request",
				"id", requestID,
				"request_in_batch", len(observation.Observations),
				"currentSize", currentSize,
				"newSize", newSize)
			continue
		}

		requestApproxSize := newSize - currentSize
		rp.metrics.RecordRequestObservationSize(ctx, requestApproxSize)

		currentSize = newSize
		observation.Observations[requestID] = reqObservation
		if len(observation.Observations) >= rp.config.MaxBatchSize {
			return nil
		}
	}

	return nil
}

func (rp *reportingPlugin) addObservationsOfPrevMissingRequests(ctx context.Context,
	roundRequestIDs map[string]struct{}, prevOutcome *ctypes.Outcome, observation *ctypes.Observation) error {
	if prevOutcome == nil {
		return nil
	}

	// double check which requests are still missing in the current round.
	// it's possible that leader received the request after the query phase of the previous round.
	leaderMissingRequests := make([]string, 0, len(prevOutcome.MissingRequestIDs))
	for _, missingRequestID := range prevOutcome.MissingRequestIDs {
		if _, ok := roundRequestIDs[missingRequestID]; ok {
			continue
		}

		leaderMissingRequests = append(leaderMissingRequests, missingRequestID)
	}

	if len(leaderMissingRequests) == 0 {
		return nil
	}

	rp.logger.Infow("Adding observations for missing requests. It's expected to happen occasionally. "+
		"If you see this log line frequently there might be an issue in communication between the current leader and workflow DON",
		"leaderMissingRequests", leaderMissingRequests)

	// Prioritize the original list of missing requests from the previous outcome.
	// This handles cases where the leader's order of requests in query is different from the majority of other nodes.
	return rp.addObservations(ctx, prevOutcome.MissingRequestIDs, observation)
}

func (rp *reportingPlugin) getMissingRequestIDs(roundRequests map[string]struct{}) ([]string, error) {
	localRequestIDs, err := rp.requestsStore.GetRequestIDs(rp.config.MaxBatchSize)
	if err != nil {
		return nil, fmt.Errorf("failed to get local request IDs: %w", err)
	}

	var missingRequestIDs []string
	for _, requestID := range localRequestIDs {
		if _, ok := roundRequests[requestID]; !ok {
			missingRequestIDs = append(missingRequestIDs, requestID)
		}
	}

	if len(missingRequestIDs) > 0 {
		rp.logger.Infow("Proposing missing request IDs: present in local store but absent from the leader's query",
			"missingRequestIDs", missingRequestIDs)
	}

	return missingRequestIDs, nil
}

func (rp *reportingPlugin) ValidateObservation(_ context.Context, outctx ocr3types.OutcomeContext, query types.Query, ao types.AttributedObservation) error {
	ob := new(ctypes.Observation)
	if err := proto.Unmarshal(ao.Observation, ob); err != nil {
		return fmt.Errorf("could not unmarshal proposed observation: %w. OracleID: %d", err, ao.Observer)
	}

	err := validateChainHeight(ob.ChainHeight)
	if err != nil {
		return fmt.Errorf("invalid chain height: %w. OracleID: %d", err, ao.Observer)
	}

	err = rp.validateExternalObservationAgainstOutcome(ob, outctx)
	if err != nil {
		return fmt.Errorf("observation contradicts prev outcome: %w. OracleID: %d", err, ao.Observer)
	}

	err = rp.validateMissingRequestIDs(ob)
	if err != nil {
		return fmt.Errorf("invalid missing request ids: %w. OracleID: %d", err, ao.Observer)
	}

	for requestID, requestOb := range ob.Observations {
		if requestOb == nil {
			continue
		}

		switch tRequestOb := requestOb.Observation.(type) {
		case *ctypes.RequestObservation_Aggregatable:
			if value := tRequestOb.Aggregatable.GetValue(); value != nil &&
				math.Abs(float64(value.Exponent)) > MaxAggregatableExponent {
				return fmt.Errorf("aggregatable exponent out of range for request ID %s: got %d, allowed [-%d, %d]. OracleID: %d",
					requestID, value.Exponent, MaxAggregatableExponent, MaxAggregatableExponent, ao.Observer)
			}
		case *ctypes.RequestObservation_Hashable:
			if len(tRequestOb.Hashable) != ctypes.HashLength {
				return fmt.Errorf("invalid hash length for request ID %s: got %d, expected %d. OracleID: %d", requestID, len(tRequestOb.Hashable), ctypes.HashLength, ao.Observer)
			}
		case *ctypes.RequestObservation_Volatile:
			if tRequestOb.Volatile == nil {
				return fmt.Errorf("volatile observation is nil for request ID %s. OracleID: %d", requestID, ao.Observer)
			}

			observationsSet := make(map[ctypes.Hash]struct{}, len(tRequestOb.Volatile.Observations))
			if len(tRequestOb.Volatile.Observations) > ctypes.MaxNumberOfVolatileObservations {
				return fmt.Errorf("too many volatile observations for request ID %s: got %d, expected at most %d. OracleID: %d", requestID, len(tRequestOb.Volatile.Observations), ctypes.MaxNumberOfVolatileObservations, ao.Observer)
			}

			for _, volatileOb := range tRequestOb.Volatile.Observations {
				if volatileOb == nil {
					return fmt.Errorf("volatile observation value is nil for request ID %s. OracleID: %d", requestID, ao.Observer)
				}

				if len(volatileOb.Hash) != ctypes.HashLength {
					return fmt.Errorf("invalid hash length for volatile observation of request ID %s: got %d, expected %d. OracleID: %d", requestID, len(volatileOb.Hash), ctypes.HashLength, ao.Observer)
				}

				key := ctypes.Hash(volatileOb.Hash)
				if _, ok := observationsSet[key]; ok {
					return fmt.Errorf("duplicate volatile observation for request ID %s: hash %s. OracleID: %d", requestID, hex.EncodeToString(volatileOb.Hash), ao.Observer)
				}

				observationsSet[key] = struct{}{}
			}
		}
	}

	return nil
}

func (rp *reportingPlugin) validateMissingRequestIDs(ob *ctypes.Observation) error {
	if len(ob.MissingRequestIDs) > rp.config.MaxBatchSize {
		return fmt.Errorf("too many missing request IDs: got %d, expected at most %d", len(ob.MissingRequestIDs), rp.config.MaxBatchSize)
	}

	set := make(map[string]struct{}, len(ob.MissingRequestIDs))
	for _, id := range ob.MissingRequestIDs {
		_, ok := set[id]
		if ok {
			return fmt.Errorf("duplicate missing request ID: %s", id)
		}
		set[id] = struct{}{}
	}

	return nil
}

func (rp *reportingPlugin) validateExternalObservationAgainstOutcome(ob *ctypes.Observation, outctx ocr3types.OutcomeContext) error {
	if len(outctx.PreviousOutcome) == 0 {
		return nil
	}

	var prev ctypes.Outcome
	err := proto.Unmarshal(outctx.PreviousOutcome, &prev)
	if err != nil {
		rp.logger.Errorw("Could not unmarshal previous outcome", "err", err, "previousOutcome", hex.EncodeToString(outctx.PreviousOutcome))
		return nil
	}

	if prev.ChainHeight == nil {
		return nil
	}

	err = validateChainHeightAgainstOutcome(ob.ChainHeight, prev.ChainHeight)
	if err != nil {
		return fmt.Errorf("invalid chain height compared to previous outcome: %w", err)
	}

	return nil
}

func validateChainHeight(chainHeight *ctypes.ChainHeight) error {
	if chainHeight == nil {
		return fmt.Errorf("chain height is nil")
	}
	if chainHeight.Latest < chainHeight.Safe {
		return fmt.Errorf("expected latest %d to be gt or equal to safe %d", chainHeight.Latest, chainHeight.Safe)
	}
	if chainHeight.Safe < chainHeight.Finalized {
		return fmt.Errorf("expected safe %d to be gt or equal to finalized %d", chainHeight.Safe, chainHeight.Finalized)
	}

	return nil
}

func fPlusOneLowestBlockHeight(obs []attributedObservation, f int, getHeight func(ob *ctypes.ChainHeight) int64) int64 {
	sort.Slice(obs, func(i, j int) bool {
		return getHeight(obs[i].Observation.ChainHeight) < getHeight(obs[j].Observation.ChainHeight)
	})

	return getHeight(obs[f].Observation.ChainHeight)
}

func validateChainHeightAgainstOutcome(ob *ctypes.ChainHeight, prevOutcome *ctypes.ChainHeight) error {
	if ob.Latest < prevOutcome.Latest {
		return fmt.Errorf("expected latest %d to be gt or equal to previous latest %d", ob.Latest, prevOutcome.Latest)
	}
	if ob.Safe < prevOutcome.Safe {
		return fmt.Errorf("expected safe %d to be gt or equal to previous safe %d", ob.Safe, prevOutcome.Safe)
	}
	if ob.Finalized < prevOutcome.Finalized {
		return fmt.Errorf("expected finalized %d to be gt or equal to previous finalized %d", ob.Finalized, prevOutcome.Finalized)
	}

	return nil
}

func (rp *reportingPlugin) ObservationQuorum(_ context.Context, outctx ocr3types.OutcomeContext, query types.Query, aos []types.AttributedObservation) (quorumReached bool, err error) {
	return quorumhelper.ObservationCountReachesObservationQuorum(quorumhelper.QuorumNMinusF, rp.config.N, rp.config.F, aos), nil
}

func (rp *reportingPlugin) agreeOnObservationType(requestID string, aos []attributedObservation) (ctypes.ObservationType, error) {
	iterator := func(yield func(commontypes.OracleID, *observation[ctypes.ObservationType, ctypes.ObservationType]) bool) {
		for _, ob := range aos {
			requestOb, ok := ob.Observation.Observations[requestID]
			if !ok || requestOb == nil {
				continue
			}
			var observationType ctypes.ObservationType
			switch requestOb.GetObservation().(type) {
			case *ctypes.RequestObservation_EventuallyConsistent:
				observationType = ctypes.ObservationType_EVENTUALLY_CONSISTENT
			case *ctypes.RequestObservation_LockableToBlock:
				observationType = ctypes.ObservationType_LOCKABLE_TO_BLOCK
			case *ctypes.RequestObservation_Aggregatable:
				observationType = ctypes.ObservationType_AGGREGATABLE
			case *ctypes.RequestObservation_Error:
				observationType = ctypes.ObservationType_ERROR
			case *ctypes.RequestObservation_Hashable:
				observationType = ctypes.ObservationType_HASHABLE
			case *ctypes.RequestObservation_Volatile:
				observationType = ctypes.ObservationType_VOLATILE
			}
			if !yield(ob.Observer, &observation[ctypes.ObservationType, ctypes.ObservationType]{
				Key:   observationType,
				Value: observationType,
			}) {
				return
			}
		}
	}

	value, _, err := mode[ctypes.ObservationType, ctypes.ObservationType](rp.config.N, rp.config.F, rp.config.matchingThreshold(), iterator)
	return value, err
}

func (rp *reportingPlugin) aggregateValue(requestID string, aos []attributedObservation) (*pb.Decimal, error) {
	aggrMethod, err := rp.agreeOnAggregationMethod(requestID, aos)
	if err != nil {
		return nil, fmt.Errorf("could not determine aggregation method: %w", err)
	}

	values := make([]decimal.Decimal, 0, len(aos))
	for _, ob := range aos {
		requestOb, ok := ob.Observation.Observations[requestID]
		if !ok || requestOb == nil {
			continue
		}

		aggrOb := requestOb.GetAggregatable()
		if aggrOb == nil || aggrOb.Value == nil || aggrOb.Value.Coefficient == nil {
			continue
		}

		values = append(values, decimal.NewFromBigInt(pb.NewIntFromBigInt(aggrOb.Value.Coefficient), aggrOb.Value.Exponent))
	}

	byzQuorum := byzQuorumSize(rp.config.N, rp.config.F)
	if len(values) < byzQuorum {
		return nil, fmt.Errorf("not enough observations to aggregate value. Got %d, expected at least %d", len(values), byzQuorum)
	}

	sort.Slice(values, func(i, j int) bool {
		return values[i].LessThan(values[j])
	})

	switch aggrMethod {
	case ctypes.AggregationMethodFPlusOneHighest:
		result := values[len(values)-(rp.config.F+1)]
		return &pb.Decimal{
			Coefficient: pb.NewBigIntFromInt(result.Coefficient()),
			Exponent:    result.Exponent(),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported aggregation method: %s", aggrMethod)
	}
}

func (rp *reportingPlugin) agreeOnAggregationMethod(requestID string, aos []attributedObservation) (string, error) {
	iterator := func(yield func(commontypes.OracleID, *observation[string, string]) bool) {
		for _, ob := range aos {
			requestOb, ok := ob.Observation.Observations[requestID]
			if !ok || requestOb == nil {
				continue
			}
			aggrOb := requestOb.GetAggregatable()
			if aggrOb == nil {
				continue
			}
			if !yield(ob.Observer, &observation[string, string]{
				Key:   aggrOb.Method,
				Value: aggrOb.Method,
			}) {
				return
			}
		}
	}

	value, _, err := mode[string, string](rp.config.N, rp.config.F, rp.config.matchingThreshold(), iterator)
	return value, err
}

func (rp *reportingPlugin) agreeOnMissingRequestIDs(aos []attributedObservation) ([]string, error) {
	counter := make(map[string]int)
	var result []string
	minMatching := rp.config.matchingThreshold()
	for _, ob := range aos {
		// MissingRequestIDs are guaranteed to be unique per observation by ValidateObservation
		for _, missingRequestID := range ob.Observation.MissingRequestIDs {
			counter[missingRequestID]++
			if counter[missingRequestID] == minMatching {
				result = append(result, missingRequestID)
			}
		}
	}

	sort.Strings(result)
	if len(result) > 0 {
		rp.logger.Infow("Quorum agreed on missing request IDs: committing them to the outcome for recovery in the next round",
			"missingRequestIDs", result)
	}
	return result, nil
}

// agreeOnFeatureEnableMissingRequestRecovery reaches DON-wide quorum, once per round, on
// whether missing-request recovery is enabled. This is a per-node, per-round capability flag
// unrelated to any specific request ID, so it is voted on independently of per-request
// observation quorum (which the aggregation loop in Outcome enforces on its own).
// TODO: clean up settings flag and logic when all nodes in all envs support missing-request recovery: https://smartcontract-it.atlassian.net/browse/PLEX-3461
func (rp *reportingPlugin) agreeOnEnableMissingRequestRecovery(aos []attributedObservation) bool {
	minMatching := byzQuorumSize(rp.config.N, rp.config.F)
	counter := 0
	for _, ob := range aos {
		if ob.Observation.EnableMissingRequestRecovery {
			counter++
			if counter >= minMatching {
				rp.logger.Infow("Quorum reached for enabling missing request recovery: recovered requests will be aggregated into this round's outcome",
					"votes", counter, "required", minMatching)
				return true
			}
		}
	}
	return false
}

// agreeOnEnableRequestIDDedupe reaches DON-wide quorum, once per round, on whether repeated
// request IDs in the leader's query are deduped. Like missing-request recovery this is a per-node,
// per-round capability vote, so mixed-version nodes keep producing the same outcome until enough
// nodes are upgraded for 2F+1 of them to dedupe.
func (rp *reportingPlugin) agreeOnEnableRequestIDDedupe(aos []attributedObservation) bool {
	minMatching := byzQuorumSize(rp.config.N, rp.config.F)
	counter := 0
	for _, ob := range aos {
		if ob.Observation.EnableRequestIDDedupe {
			counter++
			if counter >= minMatching {
				rp.logger.Infow("Quorum reached for deduping request IDs from the leader's query",
					"votes", counter, "required", minMatching)
				return true
			}
		}
	}
	return false
}

// dedupeRequestIDs returns ids in first-seen order with duplicates removed.
func dedupeRequestIDs(ids []string) []string {
	if len(ids) <= 1 {
		return ids
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (rp *reportingPlugin) agreeOnEventuallyConsistentValue(requestID string, aos []attributedObservation) ([]byte, int, error) {
	iterator := func(yield func(commontypes.OracleID, *observation[[32]byte, []byte]) bool) {
		for _, ob := range aos {
			requestOb, ok := ob.Observation.Observations[requestID]
			if !ok || requestOb == nil {
				continue
			}

			if _, ok := requestOb.Observation.(*ctypes.RequestObservation_EventuallyConsistent); !ok {
				if !yield(ob.Observer, nil) {
					return
				}
				continue
			}

			key := sha256.Sum256(requestOb.GetEventuallyConsistent())
			if !yield(ob.Observer, &observation[[32]byte, []byte]{
				Key:   key,
				Value: requestOb.GetEventuallyConsistent(),
			}) {
				return
			}
		}
	}

	return mode[[32]byte, []byte](rp.config.N, rp.config.F, rp.config.matchingThreshold(), iterator)
}

func (rp *reportingPlugin) agreeOnHashableValue(requestID string, aos []attributedObservation) ([]byte, int, error) {
	iterator := func(yield func(commontypes.OracleID, *observation[[32]byte, []byte]) bool) {
		for _, ob := range aos {
			requestOb, ok := ob.Observation.Observations[requestID]
			if !ok || requestOb == nil {
				continue
			}

			if _, ok := requestOb.Observation.(*ctypes.RequestObservation_Hashable); !ok {
				if !yield(ob.Observer, nil) {
					return
				}
				continue
			}

			var key ctypes.Hash
			if len(requestOb.GetHashable()) != ctypes.HashLength {
				// should not happen due to validation, but just in case, we don't want to panic here.
				if !yield(ob.Observer, nil) {
					return
				}
				continue
			}

			copy(key[:], requestOb.GetHashable())
			if !yield(ob.Observer, &observation[[32]byte, []byte]{
				Key:   key,
				Value: requestOb.GetHashable(),
			}) {
				return
			}
		}
	}

	return mode[[32]byte, []byte](rp.config.N, rp.config.F, rp.config.matchingThreshold(), iterator)
}

func medianUInt64(heights []uint64) float64 {
	if len(heights) == 0 {
		return 0
	}
	slices.Sort(heights)
	n := len(heights)
	if n%2 == 1 {
		return float64(heights[n/2])
	}
	return float64(heights[n/2-1]+heights[n/2]) / 2
}

// isVolatileCandidateABetter returns true if a should win over b (higher supporter count, then higher median height, then lower min oracle id).
func isVolatileCandidateABetter(a, b *volatileOutcomeCandidate) bool {
	if a.supporters != b.supporters {
		return a.supporters > b.supporters
	}

	aHeight := medianUInt64(a.heights)
	bHeight := medianUInt64(b.heights)
	if aHeight != bHeight {
		return aHeight > bHeight
	}

	if a.lowestOracle != b.lowestOracle {
		return a.lowestOracle < b.lowestOracle
	}
	return bytes.Compare(a.hash[:], b.hash[:]) < 0
}

type volatileOutcomeCandidate struct {
	hash         ctypes.Hash
	supporters   int
	lowestOracle commontypes.OracleID
	heights      []uint64
}

func (rp *reportingPlugin) agreeOnVolatileValue(requestID string, aos []attributedObservation) (*ctypes.RequestOutcome, int, error) {
	candidates := make(map[ctypes.Hash]volatileOutcomeCandidate)
	var totalNum int
	for _, ao := range aos {
		requestOb, ok := ao.Observation.Observations[requestID]
		if !ok || requestOb == nil {
			continue
		}
		totalNum++

		volOb, ok := requestOb.Observation.(*ctypes.RequestObservation_Volatile)
		if !ok || volOb.Volatile == nil {
			continue
		}

		for _, vo := range volOb.Volatile.Observations {
			if vo == nil || len(vo.Hash) != ctypes.HashLength {
				continue
			}
			key := ctypes.Hash(vo.Hash)
			stats, ok := candidates[key]
			if !ok {
				stats = volatileOutcomeCandidate{
					hash:         key,
					supporters:   1,
					lowestOracle: ao.Observer,
					heights:      []uint64{vo.Height},
				}
			} else {
				stats.supporters++
				stats.lowestOracle = min(stats.lowestOracle, ao.Observer)
				stats.heights = append(stats.heights, vo.Height)
			}
			candidates[key] = stats
		}
	}

	expectedObs := byzQuorumSize(rp.config.N, rp.config.F)

	if totalNum < expectedObs {
		return nil, 0, fmt.Errorf("insufficient number of observations: expected %d, got %d", expectedObs, totalNum)
	}

	var best *volatileOutcomeCandidate
	for _, candidate := range candidates {
		if candidate.supporters < rp.config.matchingThreshold() {
			continue
		}
		if best == nil || isVolatileCandidateABetter(&candidate, best) {
			best = &candidate
		}
	}

	if best != nil {
		return &ctypes.RequestOutcome{
			Outcome: &ctypes.RequestOutcome_Hashable{Hashable: best.hash[:]},
		}, best.supporters, nil
	}

	errPayload, errorCount, err := modeForError(rp.config.N, rp.config.F, rp.config.matchingThreshold(), requestID, aos)
	if err != nil {
		if errors.Is(err, errInsufficientErrorOb) {
			return nil, errorCount, errors.New("no volatile outcome candidate reached F+1 supporters")
		}
		return nil, errorCount, err
	}
	return &ctypes.RequestOutcome{
		Outcome: &ctypes.RequestOutcome_Error{Error: &ctypes.RequestError{Errors: errPayload}},
	}, errorCount, nil
}

func (rp *reportingPlugin) agreeOnChainHeight(aos []attributedObservation) (*ctypes.ChainHeight, error) {
	if len(aos) < rp.config.F+1 {
		return nil, fmt.Errorf("not enough observations to calculate chain height. Got %d, expected at least %d", len(aos), rp.config.F+1)
	}

	return &ctypes.ChainHeight{
		Latest:    fPlusOneLowestBlockHeight(aos, rp.config.F, func(o *ctypes.ChainHeight) int64 { return o.Latest }),
		Safe:      fPlusOneLowestBlockHeight(aos, rp.config.F, func(o *ctypes.ChainHeight) int64 { return o.Safe }),
		Finalized: fPlusOneLowestBlockHeight(aos, rp.config.F, func(o *ctypes.ChainHeight) int64 { return o.Finalized }),
	}, nil
}

type attributedObservation struct {
	Observer    commontypes.OracleID
	Observation *ctypes.Observation
}

func (rp *reportingPlugin) Outcome(
	ctx context.Context,
	outctx ocr3types.OutcomeContext,
	rawQuery types.Query,
	rawAOs []types.AttributedObservation,
) (ocr3types.Outcome, error) {
	aos := make([]attributedObservation, len(rawAOs))
	for i, ao := range rawAOs {
		aos[i] = attributedObservation{
			Observer:    ao.Observer,
			Observation: new(ctypes.Observation),
		}
		if err := proto.Unmarshal(ao.Observation, aos[i].Observation); err != nil {
			return nil, fmt.Errorf("could not unmarshal proposed observation: %w", err)
		}
	}

	outcome := ctypes.Outcome{ChainHeight: &ctypes.ChainHeight{}}
	// TODO PLEX-1572: report common chain height
	var err error
	outcome.ChainHeight, err = rp.agreeOnChainHeight(aos)
	if err != nil {
		return nil, fmt.Errorf("could not determine chain height: %w", err)
	}

	var query ctypes.Query
	if err := proto.Unmarshal(rawQuery, &query); err != nil {
		return nil, fmt.Errorf("failed to unmarshal request IDs: %w", err)
	}

	// The leader's query is untrusted and may repeat IDs; a repeated ID yields a second outcome
	// and report for the same request. Gate the dedupe on DON quorum so mixed-version nodes
	// commit the same outcome during a rollout.
	requestIDs := query.RequestIDs
	if rp.agreeOnEnableRequestIDDedupe(aos) {
		requestIDs = dedupeRequestIDs(query.RequestIDs)
	}

	seen := make(map[string]struct{}, len(requestIDs))
	for _, requestID := range requestIDs {
		seen[requestID] = struct{}{}
	}

	if prevOutcome := rp.tryUnmarshalPreviousOutcome(outctx); prevOutcome != nil && rp.agreeOnEnableMissingRequestRecovery(aos) {
		// Requests that the leader's query omitted but that a quorum of nodes still supplied
		// observations for (via addObservationsOfPrevMissingRequests) must still be aggregated here,
		// otherwise they would be recycled into MissingRequestIDs forever instead of getting resolved.
		recoveredRequestIDs := make([]string, 0, len(prevOutcome.MissingRequestIDs))
		for _, requestID := range prevOutcome.MissingRequestIDs {
			if _, ok := seen[requestID]; ok {
				continue
			}
			seen[requestID] = struct{}{}
			requestIDs = append(requestIDs, requestID)
			recoveredRequestIDs = append(recoveredRequestIDs, requestID)
		}

		if len(recoveredRequestIDs) > 0 {
			rp.logger.Infow("Missing request recovery: adding previously missing requests to this round's outcome "+
				"(they were omitted by the leader's query but agreed upon by a quorum in the previous round)",
				"recoveredRequestIDs", recoveredRequestIDs)
		}
	}

	for _, requestID := range requestIDs {
		observationType, err := rp.agreeOnObservationType(requestID, aos)
		if err != nil {
			rp.logger.Infow("Could not determine observation type", "requestID", requestID, "err", err)
			continue
		}

		switch observationType {
		case ctypes.ObservationType_AGGREGATABLE:
			value, err := rp.aggregateValue(requestID, aos)
			if err != nil {
				rp.logger.Infow("Could not determine request value", "requestID", requestID, "err", err)
				continue
			}

			outcome.Outcomes = append(outcome.Outcomes, &ctypes.RequestOutcome{
				RequestID: requestID,
				Outcome:   &ctypes.RequestOutcome_Aggregatable{Aggregatable: value},
			})
		case ctypes.ObservationType_EVENTUALLY_CONSISTENT:
			value, identicalCount, err := rp.agreeOnEventuallyConsistentValue(requestID, aos)
			rp.metrics.RecordIdenticalResponseCount(ctx, identicalCount, observationType.String())
			if err != nil {
				rp.logger.Infow("Could not determine request value", "requestID", requestID, "err", err)
				continue
			}
			outcome.Outcomes = append(outcome.Outcomes, &ctypes.RequestOutcome{
				RequestID: requestID,
				Outcome:   &ctypes.RequestOutcome_EventuallyConsistent{EventuallyConsistent: value},
			})
		case ctypes.ObservationType_LOCKABLE_TO_BLOCK:
			outcome.Outcomes = append(outcome.Outcomes, &ctypes.RequestOutcome{
				RequestID: requestID,
				Outcome:   &ctypes.RequestOutcome_LockableToBlock{LockableToBlock: &emptypb.Empty{}},
			})
		case ctypes.ObservationType_ERROR:
			requestErrors, identicalCount, err := modeForError(rp.config.N, rp.config.F, rp.config.matchingThreshold(), requestID, aos)
			rp.metrics.RecordIdenticalResponseCount(ctx, identicalCount, observationType.String())
			if err != nil {
				rp.logger.Infow("Could not determine request error", "requestID", requestID, "err", err)
				continue
			}
			outcome.Outcomes = append(outcome.Outcomes, &ctypes.RequestOutcome{
				RequestID: requestID,
				Outcome:   &ctypes.RequestOutcome_Error{Error: &ctypes.RequestError{Errors: requestErrors}},
			})
		case ctypes.ObservationType_HASHABLE:
			value, identicalCount, err := rp.agreeOnHashableValue(requestID, aos)
			rp.metrics.RecordIdenticalResponseCount(ctx, identicalCount, observationType.String())
			if err != nil {
				rp.logger.Infow("Could not determine request hashable value", "requestID", requestID, "err", err)
				continue
			}
			outcome.Outcomes = append(outcome.Outcomes, &ctypes.RequestOutcome{
				RequestID: requestID,
				Outcome:   &ctypes.RequestOutcome_Hashable{Hashable: value},
			})
		case ctypes.ObservationType_VOLATILE:
			volatileOutcome, identicalCount, err := rp.agreeOnVolatileValue(requestID, aos)
			rp.metrics.RecordIdenticalResponseCount(ctx, identicalCount, observationType.String())
			if err != nil {
				rp.logger.Infow("Could not determine volatile request outcome", "requestID", requestID, "err", err)
				continue
			}
			outcome.Outcomes = append(outcome.Outcomes, &ctypes.RequestOutcome{
				RequestID: requestID,
				Outcome:   volatileOutcome.Outcome,
			})

		default:
			return nil, fmt.Errorf("unsupported observation type: %s", observationType)
		}
	}

	outcome.MissingRequestIDs, err = rp.agreeOnMissingRequestIDs(aos)
	if err != nil {
		return nil, fmt.Errorf("could not determine missing request IDs: %w", err)
	}

	return proto.Marshal(&outcome)
}

func (rp *reportingPlugin) Reports(ctx context.Context, seqNr uint64, rawOutcome ocr3types.Outcome) ([]ocr3types.ReportPlus[[]byte], error) {
	var outcome ctypes.Outcome
	if err := proto.Unmarshal(rawOutcome, &outcome); err != nil {
		return nil, fmt.Errorf("could not unmarshal proposed outcome: %w", err)
	}

	rp.metrics.RecordOutcomeChainHeight(ctx, outcome.ChainHeight)

	reports := make([]ocr3types.ReportPlus[[]byte], 0, len(outcome.Outcomes))
	for _, requestOutcome := range outcome.Outcomes {
		rep, info, err := getReportAndInfo(&outcome, requestOutcome)
		if err != nil {
			rp.logger.Errorw("Failed to get report and info for request outcome, skipping report generation for this request", "requestID", requestOutcome.RequestID, "err", err)
			continue
		}
		if len(rep) > rp.config.MaxReportLengthBytes {
			rp.logger.Errorw("report is too large to transmit", "seqNr", seqNr, "requestID", requestOutcome.RequestID, "reportSize", len(rep), "maxReportLengthBytes", rp.config.MaxReportLengthBytes)
			continue
		}

		infoAsB, err := marshalInfo(info)
		if err != nil {
			return nil, fmt.Errorf("failed to create report info for request, error: %w", err)
		}
		reports = append(reports, ocr3types.ReportPlus[[]byte]{
			ReportWithInfo: ocr3types.ReportWithInfo[[]byte]{
				Report: rep,
				Info:   infoAsB,
			},
		})

		if len(reports) == rp.config.MaxReportCount {
			rp.logger.Warnw("maximum number of reports reached, stopping further report generation for this round", "seqNr", seqNr, "maxNumberOfReports", rp.config.MaxReportCount)
			break
		}
	}
	return reports, nil
}

func getReportAndInfo(outcome *ctypes.Outcome, requestOutcome *ctypes.RequestOutcome) ([]byte, map[string]any, error) {
	reportInfo := map[string]any{
		"keyBundleName": "evm",
	}

	rep := ctypes.RequestReport{
		RequestID: requestOutcome.RequestID,
	}
	switch requestOutcome.Outcome.(type) {
	case *ctypes.RequestOutcome_Aggregatable:
		rep.Report = &ctypes.RequestReport_Aggregatable{Aggregatable: requestOutcome.GetAggregatable()}
	case *ctypes.RequestOutcome_EventuallyConsistent:
		rep.Report = &ctypes.RequestReport_EventuallyConsistent{EventuallyConsistent: requestOutcome.GetEventuallyConsistent()}
	case *ctypes.RequestOutcome_LockableToBlock:
		rep.Report = &ctypes.RequestReport_LockableToBlock{LockableToBlock: outcome.ChainHeight}
	case *ctypes.RequestOutcome_Error:
		rep.Report = &ctypes.RequestReport_Error{Error: requestOutcome.GetError()}
	case *ctypes.RequestOutcome_Hashable:
		reportInfo[reportInfoKeyReportType] = reportTypeHashable
		reportInfo[reportInfoKeyRequestID] = requestOutcome.RequestID
		return requestOutcome.GetHashable(), reportInfo, nil
	default:
		return nil, nil, fmt.Errorf("unsupported observation type: %T", requestOutcome.Outcome)
	}

	asProto, err := proto.Marshal(&rep)
	if err != nil {
		return nil, nil, fmt.Errorf("could not marshal request report: %w", err)
	}
	return asProto, reportInfo, nil
}

func marshalInfo(infoAsMap map[string]any) ([]byte, error) {
	infos, err := structpb.NewStruct(infoAsMap)
	if err != nil {
		return nil, fmt.Errorf("failed to create structpb for report info: %w", err)
	}

	infoBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(infos)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal report info: %w", err)
	}
	return infoBytes, nil
}

func (rp *reportingPlugin) ShouldAcceptAttestedReport(
	ctx context.Context,
	seqNr uint64,
	reportWithInfo ocr3types.ReportWithInfo[[]byte],
) (bool, error) {
	return true, nil
}

func (rp *reportingPlugin) ShouldTransmitAcceptedReport(
	ctx context.Context,
	seqNr uint64,
	reportWithInfo ocr3types.ReportWithInfo[[]byte],
) (bool, error) {
	return true, nil
}

func (rp *reportingPlugin) Close() error {
	return errors.Join(rp.enableMissingRequestRecovery.Close(), rp.enableRequestIDDedupe.Close())
}
