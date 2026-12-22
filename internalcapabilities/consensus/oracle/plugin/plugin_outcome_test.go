package plugin_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/smartcontractkit/capabilities/internalcapabilities/consensus/metrics"
	"github.com/smartcontractkit/capabilities/internalcapabilities/consensus/oracle"
	"github.com/smartcontractkit/capabilities/internalcapabilities/consensus/oracle/plugin"
	oracletypes "github.com/smartcontractkit/capabilities/internalcapabilities/consensus/oracle/types"

	pbtypes "github.com/smartcontractkit/chainlink-common/pkg/capabilities/consensus/ocr3/types"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/consensus/requests"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"

	"github.com/smartcontractkit/chainlink-protos/cre/go/sdk"
	"github.com/smartcontractkit/chainlink-protos/cre/go/values"
	valuespb "github.com/smartcontractkit/chainlink-protos/cre/go/values/pb"

	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	libocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

func testMetaData() oracle.ConsensusRequestMetadata {
	return oracle.ConsensusRequestMetadata{
		WorkflowID:               "0039525c34de895c8fa68006bd63f6ce4a45ef1bc66377e791c6a8ae803dc0e4",
		WorkflowOwner:            "1139525c34de895c8fa68006bd634387a9f1192a",
		WorkflowExecutionID:      "0102030405060708091011121314151617181920212223242526272829303132",
		WorkflowName:             "a1b2c3d4e5f6a1b2c3d4",
		WorkflowDonID:            1,
		WorkflowDonConfigVersion: 1,
		ReferenceID:              "01",
		KeyBundleID:              "evm",
		ReportID:                 "aabb",
	}
}

const expectedMetadataString = "requestId=0102030405060708091011121314151617181920212223242526272829303132-01" +
	" workflowExecutionId=0102030405060708091011121314151617181920212223242526272829303132" +
	" workflowStepReference=01" +
	" workflowId=0039525c34de895c8fa68006bd63f6ce4a45ef1bc66377e791c6a8ae803dc0e4" +
	" workflowOwner=1139525c34de895c8fa68006bd634387a9f1192a" +
	" workflowName=a1b2c3d4e5f6a1b2c3d4" +
	" workflowDonId=1" +
	" workflowDonConfigVersion=1" +
	" reportId=aabb" +
	" keyBundleId=evm"

// makeOutcomeTestObs builds a single AttributedObservation for direct Outcome() tests.
// If isError is true the observation carries an error string; otherwise it carries an int64 value.
func makeOutcomeTestObs(
	t *testing.T,
	reqID string,
	md oracle.ConsensusRequestMetadata,
	descriptorAgg sdk.AggregationType,
	observerID uint8,
	isError bool,
) libocrtypes.AttributedObservation {
	t.Helper()

	var simpleInputs *sdk.SimpleConsensusInputs
	if isError {
		simpleInputs = &sdk.SimpleConsensusInputs{
			Observation: &sdk.SimpleConsensusInputs_Error{
				Error: fmt.Sprintf("error from observer %d", observerID),
			},
			Descriptors: &sdk.ConsensusDescriptor{
				Descriptor_: &sdk.ConsensusDescriptor_Aggregation{Aggregation: descriptorAgg},
			},
		}
	} else {
		simpleInputs = &sdk.SimpleConsensusInputs{
			Observation: &sdk.SimpleConsensusInputs_Value{
				Value: values.Proto(values.NewInt64(int64(observerID) * 10)),
			},
			Descriptors: &sdk.ConsensusDescriptor{
				Descriptor_: &sdk.ConsensusDescriptor_Aggregation{Aggregation: descriptorAgg},
			},
		}
	}

	ro := &oracletypes.RequestObservation{
		Metadata:   plugin.ToRequestMetaData(md),
		Input:      simpleInputs,
		ReceivedAt: timestamppb.New(time.Now()),
	}

	obsProto := &oracletypes.Observation{
		Observations: map[string]*oracletypes.RequestObservation{reqID: ro},
	}
	b, err := proto.Marshal(obsProto)
	require.NoError(t, err)

	return libocrtypes.AttributedObservation{
		Observation: b,
		Observer:    commontypes.OracleID(observerID),
	}
}

// extractSingleFailureMessage unmarshals Outcome bytes, asserts exactly one failed
// consensus outcome is present, and returns its FailureMessage.
func extractSingleFailureMessage(t *testing.T, outcomeBytes ocr3types.Outcome) string {
	t.Helper()
	outcome := &oracletypes.Outcome{}
	require.NoError(t, proto.Unmarshal(outcomeBytes, outcome))
	require.Len(t, outcome.Outcomes, 1, "expected exactly one consensus outcome")
	failure := outcome.Outcomes[0].GetFailure()
	require.NotNil(t, failure, "expected a failed consensus outcome, got a success")
	return failure.FailureMessage
}

func extractSingleFailureCode(t *testing.T, outcomeBytes ocr3types.Outcome) oracletypes.ConsensusFailureCode {
	t.Helper()
	outcome := &oracletypes.Outcome{}
	require.NoError(t, proto.Unmarshal(outcomeBytes, outcome))
	require.Len(t, outcome.Outcomes, 1, "expected exactly one consensus outcome")
	failure := outcome.Outcomes[0].GetFailure()
	require.NotNil(t, failure, "expected a failed consensus outcome, got a success")
	return failure.GetCode()
}

// Test_Outcome_DuplicateRequestIDsInQuery checks that a query listing the same
// request ID multiple times produces a single outcome for it.
func Test_Outcome_DuplicateRequestIDsInQuery(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	reportingPlugin, _ := createReportingPlugin(t, lggr, testF, testN, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()

	var attributed []libocrtypes.AttributedObservation
	for i := range uint8(5) {
		attributed = append(attributed, makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, i, false))
	}

	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID, reqID, reqID}})
	require.NoError(t, err)

	outcomeBytes, err := reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, attributed)
	require.NoError(t, err)

	outcome := &oracletypes.Outcome{}
	require.NoError(t, proto.Unmarshal(outcomeBytes, outcome))
	require.Len(t, outcome.Outcomes, 1, "expected a single outcome for a request ID repeated in the query")
}

// Test_Outcome_RequestWithHistoricalOutcome checks that a queried request which
// already has an entry in the previous outcome's HistoricalOutcomes is not
// processed again.
func Test_Outcome_RequestWithHistoricalOutcome(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	reportingPlugin, _ := createReportingPlugin(t, lggr, testF, testN, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()

	var attributed []libocrtypes.AttributedObservation
	for i := range uint8(5) {
		attributed = append(attributed, makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, i, false))
	}

	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	prevOutcomeBytes, err := proto.Marshal(&oracletypes.Outcome{HistoricalOutcomes: map[string]uint64{reqID: 1}})
	require.NoError(t, err)

	outcomeBytes, err := reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 2, PreviousOutcome: prevOutcomeBytes}, qBytes, attributed)
	require.NoError(t, err)

	outcome := &oracletypes.Outcome{}
	require.NoError(t, proto.Unmarshal(outcomeBytes, outcome))
	require.Empty(t, outcome.Outcomes, "expected no new outcome for a request with a historical outcome")
	require.Equal(t, map[string]uint64{reqID: 1}, outcome.HistoricalOutcomes)
}

// Test_ValidateObservation_RequestIDConsistency checks that an observation entry is
// rejected when its map key does not match its metadata's request ID or when it is
// for a request that is not in the query.
func Test_ValidateObservation_RequestIDConsistency(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	reportingPlugin, _ := createReportingPlugin(t, lggr, testF, testN, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()

	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	ao := makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 0, false)
	require.NoError(t, reportingPlugin.ValidateObservation(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, ao))

	// Entry keyed under a different request's ID than its metadata declares.
	mismatched := makeOutcomeTestObs(t, "some-other-request-id", md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 0, false)
	err = reportingPlugin.ValidateObservation(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, mismatched)
	require.ErrorContains(t, err, "does not match metadata request ID")

	// Entry for a request that is not part of the query.
	otherMD := testMetaData()
	otherMD.ReferenceID = "02"
	notQueried := makeOutcomeTestObs(t, otherMD.RequestID(), otherMD, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 0, false)
	err = reportingPlugin.ValidateObservation(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, notQueried)
	require.ErrorContains(t, err, "not in the query")
}

func Test_ValidateObservation_RejectsExtremeDecimalExponent(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	reportingPlugin, _ := createReportingPlugin(t, lggr, 2, 7, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()
	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	ao := makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 0, false)
	obs := &oracletypes.Observation{}
	require.NoError(t, proto.Unmarshal(ao.Observation, obs))
	obs.Observations[reqID].Input.Observation = &sdk.SimpleConsensusInputs_Value{
		Value: valuespb.NewDecimalValue(decimal.New(1, math.MaxInt32)),
	}
	ao.Observation, err = proto.Marshal(obs)
	require.NoError(t, err)

	err = reportingPlugin.ValidateObservation(t.Context(), ocr3types.OutcomeContext{SeqNr: 1}, qBytes, ao)
	require.Error(t, err)
	require.ErrorContains(t, err, "decimal exponent out of range")
}

func Test_ValidateObservation_AcceptsNilValue(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	reportingPlugin, _ := createReportingPlugin(t, lggr, 2, 7, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()
	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	ao := makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 0, false)
	obs := &oracletypes.Observation{}
	require.NoError(t, proto.Unmarshal(ao.Observation, obs))
	obs.Observations[reqID].Input.Observation = &sdk.SimpleConsensusInputs_Value{Value: &valuespb.Value{}}
	ao.Observation, err = proto.Marshal(obs)
	require.NoError(t, err)

	require.NoError(t, reportingPlugin.ValidateObservation(t.Context(), ocr3types.OutcomeContext{SeqNr: 1}, qBytes, ao))
}

// Test_Outcome_PlusOneErrors checks that when f+1 errors are received, Outcome() embeds the
// per-field metadata string ("Consensus metadata: requestId=...") and the descriptor type
// string ("Descriptor type: AGGREGATION_TYPE_MEDIAN").
func Test_Outcome_PlusOneErrors(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	reportingPlugin, _ := createReportingPlugin(t, lggr, testF, testN, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()

	// 2f+1 = 5 observations: 3 errors (= f+1) and 2 values.
	attributed := []libocrtypes.AttributedObservation{
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 0, true),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 1, true),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 2, true),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 3, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 4, false),
	}

	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	outcomeBytes, err := reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, attributed)
	require.NoError(t, err)

	msg := extractSingleFailureMessage(t, outcomeBytes)

	// Reduced path: individual metadata fields formatted as key=value pairs.
	assert.Contains(t, msg, "Consensus metadata: "+expectedMetadataString)
	assert.Contains(t, msg, "Descriptor type: AGGREGATION_TYPE_MEDIAN")
	// Old verbose proto-dump key must be absent.
	assert.NotContains(t, msg, "Consensus metadata, descriptor and default:")
}

// Test_Outcome_AggregationFailure checks that when aggregation itself fails
// (not enough identical values), the failure message uses the reduced metadata
// format including the descriptor type string.
func Test_Outcome_AggregationFailure(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	reportingPlugin, _ := createReportingPlugin(t, lggr, testF, testN, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()

	// Five distinct values with IDENTICAL aggregation: no value reaches the f+1=3 threshold,
	// so CalculateOutcomeForObservations returns an aggregation error.
	attributed := []libocrtypes.AttributedObservation{
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 0, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 1, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 2, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 3, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 4, false),
	}

	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	outcomeBytes, err := reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, attributed)
	require.NoError(t, err)

	msg := extractSingleFailureMessage(t, outcomeBytes)

	// Reduced path applied to the aggregation-failure branch as well.
	assert.Contains(t, msg, "Consensus metadata: "+expectedMetadataString)
	assert.Contains(t, msg, "Descriptor type: AGGREGATION_TYPE_IDENTICAL")
	assert.NotContains(t, msg, "Consensus metadata, descriptor and default:")
}

// Test_Outcome_FailureMessageFormatting asserts the exact FailureMessage strings
// produced for the two failure paths (structured
// metadata lines, descriptor type name, and bracket-formatted error lists).
func Test_Outcome_FailureMessageFormatting(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	reportingPlugin, _ := createReportingPlugin(t, lggr, testF, testN, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()

	t.Run("f_plus_one_errors", func(t *testing.T) {
		attributed := []libocrtypes.AttributedObservation{
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 0, true),
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 1, true),
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 2, true),
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 3, false),
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 4, false),
		}

		qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
		require.NoError(t, err)

		outcomeBytes, err := reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, attributed)
		require.NoError(t, err)

		msg := extractSingleFailureMessage(t, outcomeBytes)
		want := fmt.Sprintf(
			"consensus calculation failed: received 3 errors which is >= f+1 (3) for requestID %s; Consensus metadata: %s; Descriptor type: AGGREGATION_TYPE_MEDIAN; Errors received: [error from observer 0,error from observer 1,error from observer 2]",
			reqID,
			expectedMetadataString,
		)
		assert.Equal(t, want, msg)
	})

	t.Run("aggregation_failure", func(t *testing.T) {
		attributed := []libocrtypes.AttributedObservation{
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 0, false),
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 1, false),
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 2, false),
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 3, false),
			makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 4, false),
		}

		qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
		require.NoError(t, err)

		outcomeBytes, err := reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, attributed)
		require.NoError(t, err)

		msg := extractSingleFailureMessage(t, outcomeBytes)
		want := fmt.Sprintf(
			"consensus calculation failed: no values met f+1 threshold for identical consensus; Consensus metadata: %s; Descriptor type: AGGREGATION_TYPE_IDENTICAL; Values received: [0,10,20,30,40]; Errors received: []",
			expectedMetadataString,
		)
		assert.Equal(t, want, msg)
	})
}

// Test_Outcome_IdenticalConsensus_failureCode checks that an identical-consensus threshold
// failure is reported with the dedicated failure code rather than the generic one.
func Test_Outcome_IdenticalConsensus_failureCode(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	reportingPlugin, _ := createReportingPlugin(t, lggr, testF, testN, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()

	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	fiveDistinctIdentical := []libocrtypes.AttributedObservation{
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 0, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 1, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 2, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 3, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_IDENTICAL, 4, false),
	}

	outcomeBytes, err := reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, fiveDistinctIdentical)
	require.NoError(t, err)

	code := extractSingleFailureCode(t, outcomeBytes)
	assert.Equal(t, oracletypes.ConsensusFailureCode_NO_VALUES_MET_FPLUS1_THRESHOLD_FOR_IDENTICAL_CONSENSUS, code)

	msg := extractSingleFailureMessage(t, outcomeBytes)
	assert.Contains(t, msg, "no values met f+1 threshold for identical consensus")
}

func makeTestObs(
	t *testing.T,
	reqID string,
	md oracle.ConsensusRequestMetadata,
	observerID uint8,
	input *sdk.SimpleConsensusInputs,
) libocrtypes.AttributedObservation {
	t.Helper()

	ro := &oracletypes.RequestObservation{
		Metadata:   plugin.ToRequestMetaData(md),
		Input:      input,
		ReceivedAt: timestamppb.New(time.Now()),
	}

	obsProto := &oracletypes.Observation{
		Observations: map[string]*oracletypes.RequestObservation{reqID: ro},
	}
	b, err := proto.Marshal(obsProto)
	require.NoError(t, err)

	return libocrtypes.AttributedObservation{
		Observation: b,
		Observer:    commontypes.OracleID(observerID),
	}
}

func Test_Outcome_NilInputs(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	reportingPlugin, _ := createReportingPlugin(t, lggr, testF, testN, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()

	// 2f+1 = 5 observations: one malformed (nil Input) + four valid values with MEDIAN
	// aggregation. The four valid values [10,20,30,40] have median 25, so consensus
	// should succeed.
	attributed := []libocrtypes.AttributedObservation{
		makeTestObs(t, reqID, md, 0, nil),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 1, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 2, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 3, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 4, false),
	}

	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	outcomeBytes, err := reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, attributed)
	require.NoError(t, err)

	// Consensus should succeed with the 4 valid identical observations.
	outcome := &oracletypes.Outcome{}
	require.NoError(t, proto.Unmarshal(outcomeBytes, outcome))
	require.Len(t, outcome.Outcomes, 1)
	require.NotNil(t, outcome.Outcomes[0].GetSuccess(), "expected a successful consensus outcome")
}

func Test_Outcome_AllNilInputs(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	reportingPlugin, _ := createReportingPlugin(t, lggr, testF, testN, 5, defaultMaxLengthBytes)

	md := testMetaData()
	reqID := md.RequestID()

	// 2f+1 = 5 observations, all with nil Input.
	attributed := []libocrtypes.AttributedObservation{
		makeTestObs(t, reqID, md, 0, nil),
		makeTestObs(t, reqID, md, 1, nil),
		makeTestObs(t, reqID, md, 2, nil),
		makeTestObs(t, reqID, md, 3, nil),
		makeTestObs(t, reqID, md, 4, nil),
	}

	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	outcomeBytes, err := reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, attributed)
	require.NoError(t, err)

	// All observations are skipped, so consensus should fail.
	outcome := &oracletypes.Outcome{}
	require.NoError(t, proto.Unmarshal(outcomeBytes, outcome))
	require.Len(t, outcome.Outcomes, 1)
	require.NotNil(t, outcome.Outcomes[0].GetFailure(), "expected a failed consensus outcome when all inputs are nil")
}

func Test_Outcome_RecordsObservationQuorumForTimeoutClassification(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	ctx := context.Background()

	const testF, testN = 2, 7
	tracker := oracle.NewObservationQuorumTracker()
	reqStore := requests.NewStore[*oracle.ConsensusRequest]()

	metricsInstance, err := metrics.NewMetrics()
	require.NoError(t, err)

	reportingPlugin, err := plugin.NewReportingPlugin(lggr, metricsInstance, testF, testN, reqStore, tracker, &pbtypes.ReportingPluginConfig{
		MaxQueryLengthBytes:       defaultMaxLengthBytes,
		MaxObservationLengthBytes: defaultMaxLengthBytes,
		MaxOutcomeLengthBytes:     defaultMaxLengthBytes,
		MaxReportLengthBytes:      defaultMaxLengthBytes,
		MaxReportCount:            defaultMaxReportCount,
	}, "evm", defaultMaxLengthBytes)
	require.NoError(t, err)

	md := testMetaData()
	reqID := md.RequestID()

	qBytes, err := proto.Marshal(&oracletypes.Query{RequestIDs: []string{reqID}})
	require.NoError(t, err)

	// Fewer than 2f+1 observations.
	attributed := []libocrtypes.AttributedObservation{
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 0, false),
		makeOutcomeTestObs(t, reqID, md, sdk.AggregationType_AGGREGATION_TYPE_MEDIAN, 1, false),
	}

	_, err = reportingPlugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, qBytes, attributed)
	require.NoError(t, err)
	require.False(t, tracker.ReachedQuorum(reqID))
	require.Equal(t, 2, tracker.MaxObservations(reqID))

	req := oracle.NewConsensusRequest(
		&sdk.SimpleConsensusInputs{},
		time.Now(),
		time.Now().Add(time.Second),
		make(chan oracle.ConsensusResponse, 1),
		md,
		tracker,
		false,
		false,
	)
	req.SendTimeout(ctx)

	resp := <-req.CallbackCh
	var capErr caperrors.Error
	require.True(t, errors.As(resp.Err, &capErr))
	require.Equal(t, caperrors.InsufficientObservations, capErr.Code())
}
