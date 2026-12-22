package actions

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/assert"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	ocrtypes "github.com/smartcontractkit/chainlink-common/pkg/capabilities/consensus/ocr3/types"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/chain-capabilities/evm"
	commoncfg "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	workflowpb "github.com/smartcontractkit/chainlink-protos/cre/go/sdk"

	p2ptypes "github.com/smartcontractkit/libocr/ragep2p/types"

	capcommon "github.com/smartcontractkit/capabilities/chain_capabilities/common"
	"github.com/smartcontractkit/capabilities/chain_capabilities/common/test"
	ts "github.com/smartcontractkit/capabilities/chain_capabilities/common/transmission_schedule"

	"github.com/smartcontractkit/capabilities/chain_capabilities/evm/internal/contracts"
	"github.com/smartcontractkit/capabilities/chain_capabilities/evm/internal/contracts/mocks"
	"github.com/smartcontractkit/capabilities/chain_capabilities/evm/monitoring"
	evmtest "github.com/smartcontractkit/capabilities/chain_capabilities/evm/test"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	evmtypes "github.com/smartcontractkit/chainlink-common/pkg/types/chains/evm"
	"github.com/smartcontractkit/chainlink-evm/pkg/testutils"
	"github.com/smartcontractkit/chainlink-protos/cre/go/values/pb"

	"github.com/stretchr/testify/mock"

	mocks2 "github.com/smartcontractkit/chainlink-common/pkg/types/mocks"

	"github.com/stretchr/testify/require"
)

const (
	ConfiguredReceiverGasMinimum = 1000
	EnoughReceiverGas            = ConfiguredReceiverGasMinimum + 1
	NotEnoughReceiverGas         = ConfiguredReceiverGasMinimum - 1
)

type writeReportTestFixture struct {
	receiver       common.Address
	request        *evm.WriteReportRequest
	metadata       capabilities.RequestMetadata
	transmissionID contracts.TransmissionID
}

func newWriteReportTestFixture(t *testing.T) writeReportTestFixture {
	t.Helper()

	receiver := testutils.NewAddress()
	reportMetadata := createTestReportMetadata()
	encodedReportMetadata, err := reportMetadata.Encode()
	require.NoError(t, err)

	signedReport := &workflowpb.ReportResponse{
		RawReport:     encodedReportMetadata,
		ReportContext: []byte{},
		Sigs:          generateRandomSignatures(),
	}
	request := &evm.WriteReportRequest{
		Receiver: receiver.Bytes(),
		Report:   signedReport,
	}
	metadata := createTestRequestMetadata(reportMetadata)
	transmissionID, err := getTransmissionID(metadata.WorkflowExecutionID, request)
	require.NoError(t, err)

	return writeReportTestFixture{
		receiver:       receiver,
		request:        request,
		metadata:       metadata,
		transmissionID: transmissionID,
	}
}

func expectFailedTransmissionEvent(t *testing.T, mockForwarderClient *mocks.CREForwarderClient, txHash evmtypes.Hash) {
	t.Helper()

	mockForwarderClient.EXPECT().
		GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]*evmtypes.Log{{TxHash: txHash, Data: failedLogData(), BlockNumber: big.NewInt(100)}}, nil)
}

func expectSuccessfulTransmissionEvent(t *testing.T, mockForwarderClient *mocks.CREForwarderClient, txHash evmtypes.Hash) {
	t.Helper()

	mockForwarderClient.EXPECT().
		GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]*evmtypes.Log{{TxHash: txHash, Data: successLogData(), BlockNumber: big.NewInt(100)}}, nil)
}

// TestAssessFailedTransmission_TxGasCheck covers the retry decision for a failed transmission.
// It compares the prior tx's actual onchain gas limit against the request's gas limit — both
// trustless, and identical across honest nodes. A retry delivers more receiver gas iff the
// prior tx used less gas than the request, since the forwarder overhead is identical between
// attempts. No forwarder gas accounting is involved.
func TestAssessFailedTransmission_TxGasCheck(t *testing.T) {
	t.Parallel()

	newWriteReport := func() *WriteReport {
		return &WriteReport{
			ReceiverGasMinimum:   ConfiguredReceiverGasMinimum,
			forwarderGasOverhead: contracts.ForwarderGasOverhead(0),
			lggr:                 logger.Sugared(logger.Test(t)),
			beholderProcessor:    test.NopBeholderProcessor{},
			messageBuilder:       monitoring.NewMessageBuilder(types.ChainInfo{}, capabilities.CapabilityInfo{}, ""),
		}
	}
	// writeReport + retriever whose prior failed tx carried priorTxGas; tx fetch never fails.
	newWriteReportWithPriorTxGas := func(t *testing.T, priorTxGas uint64) (*WriteReport, TxHashRetriever) {
		t.Helper()
		mockForwarderClient := mocks.NewCREForwarderClient(t)
		priorTxHash := evmtypes.Hash(test.RandomBytes(32))
		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]*evmtypes.Log{{TxHash: priorTxHash, Data: failedLogData(), BlockNumber: big.NewInt(100)}}, nil)
		mockEVMService := mocks2.NewEVMService(t)
		expectLatestHeader(mockEVMService)
		mockEVMService.EXPECT().
			GetTransactionByHash(mock.Anything, evmtypes.GetTransactionByHashRequest{Hash: priorTxHash, IsExternal: false}).
			Return(&evmtypes.Transaction{Gas: priorTxGas}, nil)
		wr := newWriteReport()
		wr.EVMService = mockEVMService
		return wr, newTestTxHashRetriever(t, mockForwarderClient, logger.Test(t), newWriteReportTestFixture(t).transmissionID)
	}
	// writeReport + retriever whose prior failed tx exists but its gas cannot be fetched.
	newWriteReportWithUnfetchableTxGas := func(t *testing.T) (*WriteReport, TxHashRetriever) {
		t.Helper()
		mockForwarderClient := mocks.NewCREForwarderClient(t)
		priorTxHash := evmtypes.Hash(test.RandomBytes(32))
		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]*evmtypes.Log{{TxHash: priorTxHash, Data: failedLogData(), BlockNumber: big.NewInt(100)}}, nil)
		mockEVMService := mocks2.NewEVMService(t)
		expectLatestHeader(mockEVMService)
		mockEVMService.EXPECT().
			GetTransactionByHash(mock.Anything, evmtypes.GetTransactionByHashRequest{Hash: priorTxHash, IsExternal: false}).
			Return(nil, errors.New("tx not found"))
		wr := newWriteReport()
		wr.EVMService = mockEVMService
		return wr, newTestTxHashRetriever(t, mockForwarderClient, logger.Test(t), newWriteReportTestFixture(t).transmissionID)
	}

	t.Run("prior tx used less gas than requested => retry (attack case)", func(t *testing.T) {
		t.Parallel()

		requestedGasLimit := uint64(500_000)
		wr, retriever := newWriteReportWithPriorTxGas(t, 380_000)
		request := &evm.WriteReportRequest{GasConfig: &evm.GasConfig{GasLimit: requestedGasLimit}}
		decision, err := wr.assessFailedTransmission(t.Context(), request, contracts.TransmissionInfo{
			State:    contracts.TransmissionStateFailed,
			GasLimit: big.NewInt(309_432), // attacker's tx recorded budget
		}, retriever, monitoring.TelemetryContext{})
		require.NoError(t, err)
		require.True(t, decision.retry)
		require.Equal(t, uint64(380_000), decision.priorTxGas)
	})

	t.Run("prior tx used exactly the requested gas => no retry (genuine revert)", func(t *testing.T) {
		t.Parallel()

		requestedGasLimit := uint64(500_000)
		wr, retriever := newWriteReportWithPriorTxGas(t, requestedGasLimit)
		request := &evm.WriteReportRequest{GasConfig: &evm.GasConfig{GasLimit: requestedGasLimit}}
		decision, err := wr.assessFailedTransmission(t.Context(), request, contracts.TransmissionInfo{
			State:    contracts.TransmissionStateFailed,
			GasLimit: big.NewInt(int64(requestedGasLimit - 50_000)),
		}, retriever, monitoring.TelemetryContext{})
		require.NoError(t, err)
		require.False(t, decision.retry)
	})

	t.Run("prior tx used more than requested => no retry (retry would deliver less)", func(t *testing.T) {
		t.Parallel()

		requestedGasLimit := uint64(500_000)
		wr, retriever := newWriteReportWithPriorTxGas(t, requestedGasLimit+100_000)
		request := &evm.WriteReportRequest{GasConfig: &evm.GasConfig{GasLimit: requestedGasLimit}}
		decision, err := wr.assessFailedTransmission(t.Context(), request, contracts.TransmissionInfo{
			State:    contracts.TransmissionStateFailed,
			GasLimit: big.NewInt(int64(requestedGasLimit)),
		}, retriever, monitoring.TelemetryContext{})
		require.NoError(t, err)
		require.False(t, decision.retry)
	})

	t.Run("tx gas fetch fails => retry", func(t *testing.T) {
		t.Parallel()

		requestedGasLimit := uint64(500_000)
		wr, retriever := newWriteReportWithUnfetchableTxGas(t)
		request := &evm.WriteReportRequest{GasConfig: &evm.GasConfig{GasLimit: requestedGasLimit}}
		// The recorded budget no longer matters: without the prior tx's gas we retry, which
		// sends at least as much gas as the failed attempt had.
		decision, err := wr.assessFailedTransmission(t.Context(), request, contracts.TransmissionInfo{
			State:    contracts.TransmissionStateFailed,
			GasLimit: big.NewInt(450_000),
		}, retriever, monitoring.TelemetryContext{})
		require.NoError(t, err)
		require.True(t, decision.retry)
	})

	t.Run("gas limit check disabled => no retry and no tx fetch", func(t *testing.T) {
		t.Parallel()

		requestedGasLimit := uint64(500_000)
		wr := newWriteReport()
		wr.disableGasLimitCheck = true
		// The mock EVM service is never set: any GetTransactionByHash call would nil-panic.
		mockForwarderClient := mocks.NewCREForwarderClient(t)
		priorTxHash := evmtypes.Hash(test.RandomBytes(32))
		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]*evmtypes.Log{{TxHash: priorTxHash, Data: failedLogData(), BlockNumber: big.NewInt(100)}}, nil)
		retriever := newTestTxHashRetriever(t, mockForwarderClient, logger.Test(t), newWriteReportTestFixture(t).transmissionID)
		request := &evm.WriteReportRequest{GasConfig: &evm.GasConfig{GasLimit: requestedGasLimit}}
		decision, err := wr.assessFailedTransmission(t.Context(), request, contracts.TransmissionInfo{
			State:    contracts.TransmissionStateFailed,
			GasLimit: big.NewInt(1),
		}, retriever, monitoring.TelemetryContext{})
		require.NoError(t, err)
		require.False(t, decision.retry)
		require.Equal(t, priorTxHash, decision.priorTxHash)
	})

	t.Run("nil recorded gas limit but tx carried requested gas => no retry", func(t *testing.T) {
		t.Parallel()

		requestedGasLimit := uint64(500_000)
		wr, retriever := newWriteReportWithPriorTxGas(t, requestedGasLimit)
		request := &evm.WriteReportRequest{GasConfig: &evm.GasConfig{GasLimit: requestedGasLimit}}
		decision, err := wr.assessFailedTransmission(t.Context(), request, contracts.TransmissionInfo{
			State: contracts.TransmissionStateFailed,
		}, retriever, monitoring.TelemetryContext{})
		require.NoError(t, err)
		require.False(t, decision.retry)
	})
}

func expectReceiptFetchFailure(t *testing.T, evmServiceMock *mocks2.EVMService, txHash evmtypes.Hash) error {
	t.Helper()

	rpcErr := errors.New("rpc error: code = Unknown desc = RPC call failed: not found")
	evmServiceMock.EXPECT().
		GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
		Return((*evmtypes.Receipt)(nil), rpcErr)
	return rpcErr
}

func requirePublicUserError(t *testing.T, err error) {
	t.Helper()

	require.Error(t, err)
	var capErr caperrors.Error
	require.True(t, errors.As(err, &capErr))
	require.Equal(t, caperrors.OriginUser, capErr.Origin())
}

func requireRevertReplyBuildError(t *testing.T, err error, revertReason string, txHash evmtypes.Hash, cause error) {
	t.Helper()

	require.Error(t, err)
	require.Contains(t, err.Error(), revertReason)
	require.Contains(t, err.Error(), "0x"+hex.EncodeToString(txHash[:]))
	require.Contains(t, err.Error(), "this is the root cause, but an additional error occurred while fetching more info")
	require.Contains(t, err.Error(), cause.Error())
	require.NotContains(t, err.Error(), "context deadline exceeded")
}

// successLogData returns 32 bytes of ABI-encoded boolean true for successful report result
func successLogData() []byte {
	data := make([]byte, 32)
	data[31] = 0x01
	return data
}

// failedLogData returns 32 bytes of ABI-encoded boolean false for failed report result
func failedLogData() []byte {
	return make([]byte, 32)
}

func nonNilPositiveGasCfgMatcher() any {
	return mock.MatchedBy(func(gc *evm.GasConfig) bool {
		return gc != nil && gc.GasLimit > 0
	})
}

func TestWithQuickRetry(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)

	t.Run("retries until success", func(t *testing.T) {
		ctx := t.Context()
		attempts := 0

		result, err := capcommon.WithQuickRetry(ctx, lggr, func(ctx context.Context) (string, error) {
			attempts++
			if attempts < 3 {
				return "", errors.New("transient error")
			}
			return "success after retries", nil
		})

		require.NoError(t, err)
		require.Equal(t, "success after retries", result)
		require.Equal(t, 3, attempts)
	})

	t.Run("respects parent context timeout", func(t *testing.T) {
		// Parent context with 200ms timeout - shorter than capcommon.WithQuickRetry('s 10s
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := capcommon.WithQuickRetry(ctx, lggr, func(ctx context.Context) (string, error) {
			return "", errors.New("always fails")
		})
		elapsed := time.Since(start)

		require.Error(t, err)
		// Should complete within parent timeout + some margin
		require.Less(t, elapsed, 500*time.Millisecond, "should respect parent context timeout")
	})

	t.Run("returns original error not context deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		expectedErr := "specific RPC error"
		_, err := capcommon.WithQuickRetry(ctx, lggr, func(ctx context.Context) (string, error) {
			return "", errors.New(expectedErr)
		})

		require.Error(t, err)
		require.Equal(t, expectedErr, err.Error())
		require.NotContains(t, err.Error(), "context deadline exceeded")
	})

	t.Run("makes multiple retry attempts with backoff", func(t *testing.T) {
		// Use a 1s parent timeout to keep test fast
		ctx, cancel := context.WithTimeout(t.Context(), 1*time.Second)
		defer cancel()

		attempts := 0
		_, err := capcommon.WithQuickRetry(ctx, lggr, func(ctx context.Context) (string, error) {
			attempts++
			return "", errors.New("always fails")
		})

		require.Error(t, err)
		// With 1s timeout and 100ms initial backoff, should get several attempts
		// (100ms + 200ms + 400ms = 700ms for 3 retries, then timeout)
		require.GreaterOrEqual(t, attempts, 3, "should make multiple retry attempts")
		require.LessOrEqual(t, attempts, 6, "should be bounded by timeout")
	})

	t.Run("with cancelled context returns original error from fn", func(t *testing.T) {
		// Create an already-cancelled context
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately

		expectedErr := "fn error"
		_, err := capcommon.WithQuickRetry(ctx, lggr, func(ctx context.Context) (string, error) {
			return "", errors.New(expectedErr)
		})

		require.Error(t, err)
		// The retry strategy calls fn at least once before checking context.
		// Since fn returns an error, lastErr is set, and we return the original error.
		require.Equal(t, expectedErr, err.Error())
	})
}

func TestWithPollingRetry(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)

	t.Run("retries until success", func(t *testing.T) {
		ctx := t.Context()
		attempts := 0

		result, err := capcommon.WithPollingRetry(ctx, lggr, func(ctx context.Context) (int, error) {
			attempts++
			if attempts < 4 {
				return 0, errors.New("not ready yet")
			}
			return 100, nil
		})

		require.NoError(t, err)
		require.Equal(t, 100, result)
		require.Equal(t, 4, attempts)
	})

	t.Run("respects parent context timeout", func(t *testing.T) {
		// Parent context with 300ms timeout - shorter than withPollingRetry's 60s
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := capcommon.WithPollingRetry(ctx, lggr, func(ctx context.Context) (int, error) {
			return 0, errors.New("always fails")
		})
		elapsed := time.Since(start)

		require.Error(t, err)
		// Should complete within parent timeout + some margin
		require.Less(t, elapsed, 600*time.Millisecond, "should respect parent context timeout")
	})

	t.Run("returns original error not context deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()

		expectedErr := "chain state not updated"
		_, err := capcommon.WithPollingRetry(ctx, lggr, func(ctx context.Context) (int, error) {
			return 0, errors.New(expectedErr)
		})

		require.Error(t, err)
		require.Equal(t, expectedErr, err.Error())
		require.NotContains(t, err.Error(), "context deadline exceeded")
	})

	t.Run("uses longer backoff than quick retry", func(t *testing.T) {
		ctx := t.Context()
		attempts := 0
		var timestamps []time.Time

		start := time.Now()
		_, _ = capcommon.WithPollingRetry(ctx, lggr, func(ctx context.Context) (int, error) {
			attempts++
			timestamps = append(timestamps, time.Now())
			if attempts >= 4 {
				return 1, nil // succeed to stop
			}
			return 0, errors.New("not ready")
		})

		// Verify backoff is happening (gaps should increase)
		if len(timestamps) >= 3 {
			gap1 := timestamps[1].Sub(timestamps[0])
			gap2 := timestamps[2].Sub(timestamps[1])
			// Second gap should be roughly 2x the first (exponential backoff)
			// Allow some tolerance for timing variations
			require.Greater(t, gap2, gap1/2, "backoff should be exponential")
		}

		totalTime := time.Since(start)
		// Should complete reasonably fast with just 4 attempts
		require.Less(t, totalTime, 2*time.Second)
	})

	t.Run("with cancelled context returns original error from fn", func(t *testing.T) {
		// Create an already-cancelled context
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Cancel immediately

		expectedErr := "fn error"
		_, err := capcommon.WithPollingRetry(ctx, lggr, func(ctx context.Context) (int, error) {
			return 0, errors.New(expectedErr)
		})

		require.Error(t, err)
		// The retry strategy calls fn at least once before checking context.
		// Since fn returns an error, lastErr is set, and we return the original error.
		require.Equal(t, expectedErr, err.Error())
	})
}

func TestWriteReport_InputValidation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lggr := logger.Test(t)
	t.Run("Invalid receiver address", func(t *testing.T) {
		_, _, service := createMocksAndCapability(t, lggr)
		_, err := service.WriteReport(ctx, capabilities.RequestMetadata{WorkflowID: "wf-id"}, &evm.WriteReportRequest{
			Report: &workflowpb.ReportResponse{
				Sigs: generateRandomSignatures(),
			},
		})
		require.Error(t, err)
		require.Equal(t, "[3]InvalidArgument: received address is not 20 bytes long. Address in HEX: ", err.Error())
	})

	t.Run("Invalid report metadata", func(t *testing.T) {
		_, _, service := createMocksAndCapability(t, lggr)
		_, err := service.WriteReport(ctx, capabilities.RequestMetadata{WorkflowID: "wf-id"}, &evm.WriteReportRequest{
			Receiver: testutils.NewAddress().Bytes(),
			Report: &workflowpb.ReportResponse{
				Sigs: generateRandomSignatures(),
			},
		})
		require.Error(t, err)
		require.Equal(t, "[3]InvalidArgument: metadata: raw too short, want ≥109, got 0", err.Error())
	})

	t.Run("Report signatures are not empty", func(t *testing.T) {
		_, _, service := createMocksAndCapability(t, lggr)

		reportMetadata := createTestReportMetadata()
		encodedReportMetadata, _ := reportMetadata.Encode()
		_, err := service.WriteReport(ctx, createTestRequestMetadata(reportMetadata), &evm.WriteReportRequest{
			Receiver: testutils.NewAddress().Bytes(),
			Report: &workflowpb.ReportResponse{
				RawReport:     encodedReportMetadata,
				ReportContext: []byte{},
				Sigs:          []*workflowpb.AttributedSignature{},
			},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "no signatures provided")
	})

	t.Run("Invalid request metadata", func(t *testing.T) {
		_, _, service := createMocksAndCapability(t, lggr)
		reportMetadata := createTestReportMetadata()
		reportMetadata.Version = 20
		encodedReportMetadata, _ := reportMetadata.Encode()
		_, err := service.WriteReport(ctx, createTestRequestMetadata(reportMetadata), &evm.WriteReportRequest{
			Receiver: testutils.NewAddress().Bytes(),
			Report: &workflowpb.ReportResponse{
				RawReport:     encodedReportMetadata,
				ReportContext: []byte{},
				Sigs:          generateRandomSignatures(),
			},
		})
		require.Error(t, err)
		require.Contains(t, "[3]InvalidArgument: unsupported report version: 20", err.Error())
	})

	t.Run("Workflow names do not match", func(t *testing.T) {
		_, _, service := createMocksAndCapability(t, lggr)
		reportMetadata := createTestReportMetadata()
		encodedReportMetadata, _ := reportMetadata.Encode()
		workflowName := [10]byte(test.RandomBytes(10))
		reportMetadata.WorkflowName = hex.EncodeToString(workflowName[:])
		_, err := service.WriteReport(ctx, createTestRequestMetadata(reportMetadata), &evm.WriteReportRequest{
			Receiver: testutils.NewAddress().Bytes(),
			Report: &workflowpb.ReportResponse{
				RawReport:     encodedReportMetadata,
				ReportContext: []byte{},
				Sigs:          generateRandomSignatures(),
			},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "workflowName in the report does not match WorkflowName in the request metadata.")
	})

	t.Run("Workflow IDs do not match", func(t *testing.T) {
		_, _, service := createMocksAndCapability(t, lggr)
		reportMetadata := createTestReportMetadata()
		encodedReportMetadata, _ := reportMetadata.Encode()
		workflowID := [32]byte(test.RandomBytes(32))
		reportMetadata.WorkflowID = hex.EncodeToString(workflowID[:])
		_, err := service.WriteReport(ctx, createTestRequestMetadata(reportMetadata), &evm.WriteReportRequest{
			Receiver: testutils.NewAddress().Bytes(),
			Report: &workflowpb.ReportResponse{
				RawReport:     encodedReportMetadata,
				ReportContext: []byte{},
				Sigs:          generateRandomSignatures(),
			},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "workflowID in the report does not match WorkflowID in the request metadata.")
	})

	t.Run("Workflow execution IDs do not match and workflow name less than 10 characters work", func(t *testing.T) {
		_, _, service := createMocksAndCapability(t, lggr)
		reportMetadata := createTestReportMetadata()
		reportMetadata.WorkflowName = "12345"
		encodedReportMetadata, _ := reportMetadata.Encode()
		workflowID := [32]byte(test.RandomBytes(32))
		reportMetadata.ExecutionID = hex.EncodeToString(workflowID[:])
		_, err := service.WriteReport(ctx, createTestRequestMetadata(reportMetadata), &evm.WriteReportRequest{
			Receiver: testutils.NewAddress().Bytes(),
			Report: &workflowpb.ReportResponse{
				RawReport:     encodedReportMetadata,
				ReportContext: []byte{},
				Sigs:          generateRandomSignatures(),
			},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "workflowExecutionID in the report does not match WorkflowExecutionID in the request metadata.")
	})

	t.Run("GasConfig.GasLimit below minimum is rejected", func(t *testing.T) {
		_, _, service := createMocksAndCapability(t, lggr)
		reportMetadata := createTestReportMetadata()
		encodedReportMetadata, _ := reportMetadata.Encode()

		belowMinimum := ConfiguredReceiverGasMinimum + contracts.ForwarderGasOverhead(0) - 1

		_, err := service.WriteReport(ctx, createTestRequestMetadata(reportMetadata), &evm.WriteReportRequest{
			Receiver: testutils.NewAddress().Bytes(),
			Report: &workflowpb.ReportResponse{
				RawReport:     encodedReportMetadata,
				ReportContext: []byte{},
				Sigs:          generateRandomSignatures(),
			},
			GasConfig: &evm.GasConfig{GasLimit: belowMinimum},
		})
		require.Error(t, err)
	})

	t.Run("nil and 0 GasConfig skips gas limit check", func(t *testing.T) {
		_, _, service := createMocksAndCapability(t, lggr)
		reportMetadata := createTestReportMetadata()
		encodedReportMetadata, _ := reportMetadata.Encode()

		require.NoError(t, service.validateInputsAndReportMetadata(createTestRequestMetadata(reportMetadata), &evm.WriteReportRequest{
			Receiver:  testutils.NewAddress().Bytes(),
			Report:    &workflowpb.ReportResponse{RawReport: encodedReportMetadata, Sigs: generateRandomSignatures()},
			GasConfig: nil,
		}))

		require.NoError(t, service.validateInputsAndReportMetadata(createTestRequestMetadata(reportMetadata), &evm.WriteReportRequest{
			Receiver:  testutils.NewAddress().Bytes(),
			Report:    &workflowpb.ReportResponse{RawReport: encodedReportMetadata, Sigs: generateRandomSignatures()},
			GasConfig: &evm.GasConfig{GasLimit: 0},
		}))
	})
}

func TestWriteReport_ExecuteWriteReport(t *testing.T) {
	t.Parallel()

	t.Run("Fail when workflow execution id is not valid", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		_, _, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)
		md := fixture.metadata
		md.WorkflowExecutionID = "not-hex"

		_, err := service.WriteReport(ctx, md, fixture.request)
		require.Error(t, err)
	})

	t.Run("Fail while getting transmission info", func(t *testing.T) {
		// Short timeout so quick retry fails fast in tests
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		testLogger := logger.Test(t)
		_, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		errorMsg := "some error"
		expectedError := "[2]Unknown: failed to get transmission info: some error"

		// Will be retried until context timeout
		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{}, errors.New(errorMsg))

		fixture := newWriteReportTestFixture(t)
		_, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.Error(t, err)
		require.Equal(t, expectedError, err.Error())
		// Verify we get the original error, not a context timeout
		require.NotContains(t, err.Error(), "context deadline exceeded")
	})

	t.Run("TX already transmitted successfully", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		transmissionInfo := contracts.TransmissionInfo{
			Success:         true,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateSucceeded,
		}
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, mock.Anything).Return(transmissionInfo, nil).Once()

		txHash := evmtypes.Hash(test.RandomBytes(32))
		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
			Return(&receipt, nil)

		evmServiceMock.EXPECT().
			CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
			Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(2000)}, nil)

		fixture := newWriteReportTestFixture(t)
		txResult, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.NoError(t, err)
		equalWriteReportReply(t, &evm.WriteReportReply{
			TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
			TxHash:                          receipt.TxHash[:],
			ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS.Enum(),
			TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(2000)),
		}, txResult.Response)
		evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")
	})

	t.Run("TX already transmitted successfully - Failed to fetch report emitted log", func(t *testing.T) {
		// Short timeout so polling retry fails fast in tests
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		testLogger := logger.Test(t)
		_, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		transmissionInfo := contracts.TransmissionInfo{
			Success:         true,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateSucceeded,
		}
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, mock.Anything).Return(transmissionInfo, nil)

		// Will be retried until context timeout
		expectedError := "Error getting report emitted log"
		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(nil, errors.New(expectedError))

		fixture := newWriteReportTestFixture(t)
		_, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.Error(t, err)
		require.Contains(t, err.Error(), expectedError)
		// Verify we get the original error, not a context timeout
		require.NotContains(t, err.Error(), "context deadline exceeded")
	})

	t.Run("TX already transmitted successfully - Failed to fetch transaction receipt", func(t *testing.T) {
		// Short timeout so quick retry fails fast in tests
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		transmissionInfo := contracts.TransmissionInfo{
			Success:         true,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateSucceeded,
		}
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, mock.Anything).Return(transmissionInfo, nil)

		txHash := evmtypes.Hash(test.RandomBytes(32))
		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		// Will be retried until context timeout
		expectedError := "Error getting tx receipt"
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
			Return(nil, errors.New(expectedError))

		fixture := newWriteReportTestFixture(t)
		_, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.Error(t, err)
		require.Contains(t, err.Error(), expectedError)
		// Verify we get the original error, not a context timeout
		require.NotContains(t, err.Error(), "context deadline exceeded")
	})

	t.Run("TX already transmitted successfully - Failed to calculate transaction fee", func(t *testing.T) {
		// Short timeout so quick retry fails fast in tests
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		transmissionInfo := contracts.TransmissionInfo{
			Success:         true,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateSucceeded,
		}
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, mock.Anything).Return(transmissionInfo, nil)

		txHash := evmtypes.Hash(test.RandomBytes(32))
		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
			Return(&receipt, nil)

		// Will be retried until context timeout
		expectedError := "Error calculating transaction fee"
		evmServiceMock.EXPECT().
			CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
			Return(nil, errors.New(expectedError))

		fixture := newWriteReportTestFixture(t)
		_, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.Error(t, err)
		require.Contains(t, err.Error(), expectedError)
		// Verify we get the original error, not a context timeout
		require.NotContains(t, err.Error(), "context deadline exceeded")
	})

	t.Run("TX already transmitted - Invalid receiver (does NOT retry, returns reverted + invalid receiver message)", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		// Transmission already attempted by someone else, marked invalid receiver => do not retry
		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: true,
				State:           contracts.TransmissionStateInvalidReceiver,
				GasLimit:        big.NewInt(EnoughReceiverGas),
			}, nil).
			Once()

		// Tx hash must be discovered from processed events
		txHash := evmtypes.Hash(test.RandomBytes(32))
		expectFailedTransmissionEvent(t, mockForwarderClient, txHash)

		// Receipt + fee calculation for that tx hash
		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
			Return(&receipt, nil)

		evmServiceMock.EXPECT().
			CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
			Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(2000)}, nil)

		txResult, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.NoError(t, err)

		equalWriteReportReply(t, &evm.WriteReportReply{
			TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
			TxHash:                          receipt.TxHash[:],
			ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_REVERTED.Enum(),
			TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(2000)),
			ErrorMessage:                    new(fixture.transmissionID.InvalidReceiverMessage()),
		}, txResult.Response)

		// No new tx was submitted locally, but the on-chain fee is still metered from the receipt.
		evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")

		// Also prove we didn't attempt a new tx.
		mockForwarderClient.AssertNotCalled(t, "InvokeOnReport", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("TX already transmitted and failed with enough gas - tx hash retrieval fails => returns error (no retry)", func(t *testing.T) {
		// Short timeout so polling retry fails fast in tests
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		testLogger := logger.Test(t)
		_, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		// Make request gas big enough so code uses:
		//   txGasLimit = requestGasLimit - overhead
		desiredReceiverGas := uint64(EnoughReceiverGas * 100)
		writeReportGasLimit := contracts.ForwarderGasOverhead(0) + desiredReceiverGas
		fixture.request.GasConfig = &evm.GasConfig{GasLimit: writeReportGasLimit}

		// We want to hit:
		//   if transmissionInfo.GasLimit.Uint64() > txGasLimit { ... GetFailedTransmissionHash ... if err return err }
		// txGasLimit computed == desiredReceiverGas
		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateFailed,
				GasLimit:        new(big.Int).SetUint64(desiredReceiverGas + 1), // strictly greater => no retry path
			}, nil)

		// Force TxHashRetriever.GetFailedTransmissionHash() to fail - will be retried until context timeout
		expectedErr := "error getting report emitted log"
		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(nil, errors.New(expectedErr))

		_, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.Error(t, err)
		require.Contains(t, err.Error(), expectedErr)
		// Verify we get the original error, not a context timeout
		require.NotContains(t, err.Error(), "context deadline exceeded")

		// Ensure no retry / no new tx attempt happened.
		mockForwarderClient.AssertNotCalled(t, "InvokeOnReport", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("TX already transmitted and failed with enough gas - does NOT retry (no InvokeOnReport)", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		// Make request.GasConfig.GasLimit *definitely* bigger than (ReceiverGasMinimum + overhead),
		// so executeWriteReport uses:
		//   txGasLimit = requestGasLimit - overhead
		desiredReceiverGas := uint64(EnoughReceiverGas * 100)
		writeReportGasLimit := contracts.ForwarderGasOverhead(0) + desiredReceiverGas
		fixture.request.GasConfig = &evm.GasConfig{GasLimit: writeReportGasLimit}

		// Previously attempted and failed, but transmission recorded gasLimit is strictly greater than
		// computed txGasLimit => NO retry.
		// (computed txGasLimit == desiredReceiverGas)
		transmissionInfo := contracts.TransmissionInfo{
			Success:         false,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateFailed,
			GasLimit:        new(big.Int).SetUint64(desiredReceiverGas + 1),
		}
		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(transmissionInfo, nil).
			Once()

		txHash := evmtypes.Hash(test.RandomBytes(32))
		expectFailedTransmissionEvent(t, mockForwarderClient, txHash)

		// Prior tx carried exactly the requested gas limit => genuine revert, no retry.
		evmServiceMock.EXPECT().
			GetTransactionByHash(mock.Anything, evmtypes.GetTransactionByHashRequest{Hash: txHash, IsExternal: false}).
			Return(&evmtypes.Transaction{Gas: writeReportGasLimit}, nil)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
			Return(&receipt, nil)

		evmServiceMock.EXPECT().
			CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
			Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(2000)}, nil)

		txResult, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.NoError(t, err)

		// Prove we didn't attempt a new tx.
		mockForwarderClient.AssertNotCalled(t, "InvokeOnReport", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

		equalWriteReportReply(t, &evm.WriteReportReply{
			TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
			TxHash:                          receipt.TxHash[:],
			ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_REVERTED.Enum(),
			TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(2000)),
			ErrorMessage:                    new("receiver contract execution failure"),
		}, txResult.Response)
		evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")
	})

	t.Run("TX already transmitted and failed with enough gas at queue position > 0 - does NOT retry or timeout", func(t *testing.T) {
		for _, queuePosition := range []int{1, 2, 3} {
			t.Run("queue position "+strconv.Itoa(queuePosition), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()

				testLogger := logger.Test(t)
				evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

				var testPeerID p2ptypes.PeerID
				testPeerID[0] = 0x01
				var otherPeerID1 p2ptypes.PeerID
				otherPeerID1[0] = 0x02
				var otherPeerID2 p2ptypes.PeerID
				otherPeerID2[0] = 0x03
				var otherPeerID3 p2ptypes.PeerID
				otherPeerID3[0] = 0x04
				service.transmissionScheduler = ts.NewTransmissionScheduler(
					testPeerID,
					[]p2ptypes.PeerID{testPeerID, otherPeerID1, otherPeerID2, otherPeerID3},
					5*time.Second, // long delta stage; should not wait this long
					2,
					testLogger,
				)

				receiverAddress := testutils.NewAddress()
				signedReport, capabilitiesMetadata, transmissionID := createReportAndMetadataForQueuePosition(
					t,
					&service.transmissionScheduler,
					receiverAddress.Bytes(),
					queuePosition,
				)

				desiredReceiverGas := uint64(EnoughReceiverGas * 100)
				writeReportGasLimit := contracts.ForwarderGasOverhead(0) + desiredReceiverGas

				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, transmissionID).
					Return(contracts.TransmissionInfo{
						Success:         false,
						InvalidReceiver: false,
						State:           contracts.TransmissionStateFailed,
						GasLimit:        new(big.Int).SetUint64(desiredReceiverGas + 1),
					}, nil).
					Once()

				txHash := evmtypes.Hash(test.RandomBytes(32))
				mockForwarderClient.EXPECT().
					GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Return([]*evmtypes.Log{{TxHash: txHash, Data: failedLogData(), BlockNumber: big.NewInt(100)}}, nil)

				// Prior tx carried exactly the requested gas limit => genuine revert, no retry.
				evmServiceMock.EXPECT().
					GetTransactionByHash(mock.Anything, evmtypes.GetTransactionByHashRequest{Hash: txHash, IsExternal: false}).
					Return(&evmtypes.Transaction{Gas: writeReportGasLimit}, nil)

				receipt := evmtypes.Receipt{
					Status:            1,
					TxHash:            txHash,
					GasUsed:           1000,
					EffectiveGasPrice: big.NewInt(2),
				}
				evmServiceMock.EXPECT().
					GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
					Return(&receipt, nil)

				evmServiceMock.EXPECT().
					CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
					Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(2000)}, nil)

				start := time.Now()
				txResult, err := service.WriteReport(ctx, capabilitiesMetadata, &evm.WriteReportRequest{
					Receiver: receiverAddress.Bytes(),
					Report:   signedReport,
					GasConfig: &evm.GasConfig{
						GasLimit: writeReportGasLimit,
					},
				})
				require.NoError(t, err)
				require.Less(t, time.Since(start), time.Second)

				mockForwarderClient.AssertNotCalled(t, "InvokeOnReport", mock.Anything, mock.Anything, mock.Anything, mock.Anything)

				equalWriteReportReply(t, &evm.WriteReportReply{
					TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
					TxHash:                          receipt.TxHash[:],
					ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_REVERTED.Enum(),
					TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(2000)),
					ErrorMessage:                    new("receiver contract execution failure"),
				}, txResult.Response)
				evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")
			})
		}
	})

	t.Run("TX previously failed with insufficient gas - retries by invoking again", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		// Also make request gas large enough that code uses:
		//   txGasLimit = requestGasLimit - overhead
		desiredReceiverGasMin := uint64(EnoughReceiverGas * 100)
		writeReportGasLimit := contracts.ForwarderGasOverhead(0) + desiredReceiverGasMin
		fixture.request.GasConfig = &evm.GasConfig{GasLimit: writeReportGasLimit}

		// Previously attempted and failed with too-low transmission gas => should retry.
		// (computed txGasLimit == desiredReceiverGasMin, and NotEnoughReceiverGas should be <= that)
		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateFailed,
				GasLimit:        big.NewInt(NotEnoughReceiverGas),
			}, nil).
			Once()

		// The prior failed tx used less gas than requested => retry path. One-shot: the
		// post-retry success lookup must fall through to the success event expectation below.
		priorFailedTxHash := evmtypes.Hash(test.RandomBytes(32))
		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]*evmtypes.Log{{TxHash: priorFailedTxHash, Data: failedLogData(), BlockNumber: big.NewInt(100)}}, nil).
			Times(1)
		evmServiceMock.EXPECT().
			GetTransactionByHash(mock.Anything, evmtypes.GetTransactionByHashRequest{Hash: priorFailedTxHash, IsExternal: false}).
			Return(&evmtypes.Transaction{Gas: writeReportGasLimit - 1}, nil)

		txHash := evmtypes.Hash(test.RandomBytes(32))
		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(&evmtypes.TransactionResult{
				TxHash:           txHash,
				TxStatus:         evmtypes.TxSuccess,
				TxIdempotencyKey: "retry-idempotency-key",
			}, nil).
			Once()

		// After retry, succeeded.
		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         true,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateSucceeded,
				GasLimit:        big.NewInt(EnoughReceiverGas),
			}, nil).
			Once()

		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
			Return(&receipt, nil)

		retryTxFee := int64(2000)
		evmServiceMock.EXPECT().
			CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
			Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(retryTxFee)}, nil)

		txResult, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.NoError(t, err)

		equalWriteReportReply(t, &evm.WriteReportReply{
			TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
			TxHash:                          receipt.TxHash[:],
			ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS.Enum(),
			TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(retryTxFee)),
		}, txResult.Response)

		// Retried tx => should be metered.
		evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")
	})

	t.Run("TX first transmission - Successful TX execution (ensures non-nil + positive gas config passed to forwarder)", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)
		// IMPORTANT: no GasConfig provided here; service must synthesize one with GasLimit > 0.

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateNotAttempted,
			}, nil).
			Once()

		txHash := evmtypes.Hash(test.RandomBytes(32))
		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(&evmtypes.TransactionResult{
				TxHash:           txHash,
				TxStatus:         evmtypes.TxSuccess,
				TxIdempotencyKey: "test-idempotency-key",
			}, nil).
			Once()

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         true,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateSucceeded,
				GasLimit:        big.NewInt(EnoughReceiverGas),
			}, nil).
			Once()

		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
			Return(&receipt, nil)

		retryTxFee := int64(2000)
		evmServiceMock.EXPECT().
			CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
			Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(retryTxFee)}, nil)

		txResult, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.NoError(t, err)

		equalWriteReportReply(t, &evm.WriteReportReply{
			TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
			TxHash:                          receipt.TxHash[:],
			ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS.Enum(),
			TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(retryTxFee)),
		}, txResult.Response)

		evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")
	})

	t.Run("TX first transmission - Error submitting TX (ensures gas config passed is non-nil + positive)", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		_, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateNotAttempted,
			}, nil).
			Once()

		expectedError := "Error sending tx to write report"
		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(nil, errors.New(expectedError)).
			Once()

		_, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.Error(t, err)
		require.Contains(t, err.Error(), expectedError)
	})

	t.Run("TX first transmission with zero-value scheduler (no DeltaStage) succeeds", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		// Override with zero-value scheduler to simulate DeltaStage not configured
		service.transmissionScheduler = ts.TransmissionScheduler{}

		fixture := newWriteReportTestFixture(t)

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateNotAttempted,
			}, nil).
			Once()

		txHash := evmtypes.Hash(test.RandomBytes(32))
		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(&evmtypes.TransactionResult{
				TxHash:           txHash,
				TxStatus:         evmtypes.TxSuccess,
				TxIdempotencyKey: "test-idempotency-key",
			}, nil).
			Once()

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         true,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateSucceeded,
				GasLimit:        big.NewInt(EnoughReceiverGas),
			}, nil).
			Once()

		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
			Return(&receipt, nil)

		evmServiceMock.EXPECT().
			CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
			Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(2000)}, nil)

		txResult, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.NoError(t, err)

		equalWriteReportReply(t, &evm.WriteReportReply{
			TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
			TxHash:                          receipt.TxHash[:],
			ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS.Enum(),
			TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(2000)),
		}, txResult.Response)

		evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")
	})

	t.Run("TX first transmission - Duplicate tx: txmgr reports reverted but transmission succeeded => use onchain tx hash", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		// Not attempted yet.
		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateNotAttempted,
			}, nil).
			Once()

		// Txmgr returns "reverted" (duplicate tx scenario).
		txHashFromTxmgr := evmtypes.Hash(test.RandomBytes(32))
		txHashFromLogs := evmtypes.Hash(test.RandomBytes(32))

		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(&evmtypes.TransactionResult{
				TxHash:           txHashFromTxmgr,
				TxStatus:         evmtypes.TxReverted, // triggers duplicate-tx branch
				TxIdempotencyKey: "dup-idempotency-key",
			}, nil).
			Once()

		// Final transmission status is succeeded.
		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         true,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateSucceeded,
				GasLimit:        big.NewInt(EnoughReceiverGas),
			}, nil).
			Once()

		// TxHashRetriever should be used in duplicate tx branch.
		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHashFromLogs)

		// Receipt should be fetched for the *log* hash, not the txmgr hash.
		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHashFromLogs,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHashFromLogs, IsExternal: false}).
			Return(&receipt, nil)

		txFee := int64(2000)
		evmServiceMock.EXPECT().
			CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
			Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(txFee)}, nil)

		txResult, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.NoError(t, err)

		equalWriteReportReply(t, &evm.WriteReportReply{
			TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
			TxHash:                          receipt.TxHash[:],
			ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS.Enum(),
			TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(txFee)),
		}, txResult.Response)

		evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")
	})

	t.Run("TX first transmission - Fatal tx but transmission succeeded => use onchain tx hash", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateNotAttempted,
			}, nil).
			Once()

		txHashFromTxmgr := evmtypes.Hash(test.RandomBytes(32))
		txHashFromLogs := evmtypes.Hash(test.RandomBytes(32))

		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(&evmtypes.TransactionResult{
				TxHash:           txHashFromTxmgr,
				TxStatus:         evmtypes.TxFatal,
				TxIdempotencyKey: "fatal-idempotency-key",
			}, nil).
			Once()

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         true,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateSucceeded,
				GasLimit:        big.NewInt(EnoughReceiverGas),
			}, nil).
			Once()

		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHashFromLogs)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHashFromLogs,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().
			GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHashFromLogs, IsExternal: false}).
			Return(&receipt, nil)

		txFee := int64(2000)
		evmServiceMock.EXPECT().
			CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
			Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(txFee)}, nil)

		txResult, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.NoError(t, err)

		equalWriteReportReply(t, &evm.WriteReportReply{
			TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
			TxHash:                          receipt.TxHash[:],
			ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS.Enum(),
			TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(txFee)),
		}, txResult.Response)

		evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")
	})

	t.Run("TX first transmission - Fatal tx and GetSuccessfulTransmissionHash fails => returns error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 1*time.Second)
		defer cancel()
		testLogger := logger.Test(t)
		_, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateNotAttempted,
			}, nil).
			Once()

		txHashFromTxmgr := evmtypes.Hash(test.RandomBytes(32))

		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(&evmtypes.TransactionResult{
				TxHash:           txHashFromTxmgr,
				TxStatus:         evmtypes.TxFatal,
				TxIdempotencyKey: "fatal-idempotency-key",
			}, nil).
			Once()

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         true,
				InvalidReceiver: false,
				State:           contracts.TransmissionStateSucceeded,
				GasLimit:        big.NewInt(EnoughReceiverGas),
			}, nil).
			Once()

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(nil, errors.New("failed to get report processed events"))

		_, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to get report processed events")
	})

	t.Run("TX locally attempted but failed; queue position behavior", func(t *testing.T) {
		for _, queuePosition := range []int{0, 1, 2, 3} {
			t.Run("queue position "+strconv.Itoa(queuePosition), func(t *testing.T) {
				ctx := t.Context()
				testLogger := logger.Test(t)
				evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

				var testPeerID p2ptypes.PeerID
				testPeerID[0] = 0x01
				var otherPeerID1 p2ptypes.PeerID
				otherPeerID1[0] = 0x02
				var otherPeerID2 p2ptypes.PeerID
				otherPeerID2[0] = 0x03
				var otherPeerID3 p2ptypes.PeerID
				otherPeerID3[0] = 0x04
				scheduler := ts.NewTransmissionScheduler(
					testPeerID,
					[]p2ptypes.PeerID{testPeerID, otherPeerID1, otherPeerID2, otherPeerID3},
					10*time.Millisecond,
					2,
					testLogger,
				)
				service.transmissionScheduler = scheduler

				receiverAddress := testutils.NewAddress()
				signedReport, capabilitiesMetadata, transmissionID := createReportAndMetadataForQueuePosition(
					t,
					&scheduler,
					receiverAddress.Bytes(),
					queuePosition,
				)

				// Make request gas large enough so we compute txGasLimit = requestGasLimit - overhead
				desiredReceiverGas := uint64(EnoughReceiverGas * 100)
				writeReportGasLimit := contracts.ForwarderGasOverhead(0) + desiredReceiverGas

				writeReportRequest := &evm.WriteReportRequest{
					Receiver: receiverAddress.Bytes(),
					Report:   signedReport,
					GasConfig: &evm.GasConfig{
						GasLimit: writeReportGasLimit,
					},
				}

				// 1) Initial GetTransmissionInfo: previously attempted and failed with too-low gas => we will retry (InvokeOnReport).
				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, transmissionID).
					Return(contracts.TransmissionInfo{
						Success:         false,
						InvalidReceiver: false,
						State:           contracts.TransmissionStateFailed,
						GasLimit:        big.NewInt(NotEnoughReceiverGas),
					}, nil).
					Once()

				// 2) InvokeOnReport: local retry returns a "latest" tx hash.
				latestTxHash := evmtypes.Hash(test.RandomBytes(32))
				mockForwarderClient.
					On("InvokeOnReport", mock.Anything, receiverAddress, signedReport, nonNilPositiveGasCfgMatcher()).
					Return(&evmtypes.TransactionResult{
						TxHash:           latestTxHash,
						TxStatus:         evmtypes.TxSuccess,
						TxIdempotencyKey: "retry-idempotency-key",
					}, nil).
					Once()

				// 3) After submitting, final transmission state is Failed.
				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, transmissionID).
					Return(contracts.TransmissionInfo{
						Success:         false,
						InvalidReceiver: false,
						State:           contracts.TransmissionStateFailed,
						GasLimit:        big.NewInt(EnoughReceiverGas),
					}, nil).
					Once()

				var receiptTxHash evmtypes.Hash
				// Earliest failed log is the prior attempt's tx; the tx-gas check fetches it.
				var priorFailedTxHash evmtypes.Hash
				if queuePosition == 0 {
					receiptTxHash = latestTxHash
					priorFailedTxHash = latestTxHash
					mockForwarderClient.EXPECT().
						GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
						Return([]*evmtypes.Log{
							{TxHash: latestTxHash, Data: failedLogData(), BlockNumber: big.NewInt(100)},
						}, nil)
				} else {
					originalFailedTxHash := evmtypes.Hash(test.RandomBytes(32))
					receiptTxHash = originalFailedTxHash
					priorFailedTxHash = originalFailedTxHash
					mockForwarderClient.EXPECT().
						GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
						Return([]*evmtypes.Log{
							{TxHash: latestTxHash, Data: failedLogData(), BlockNumber: big.NewInt(200)},
							{TxHash: originalFailedTxHash, Data: failedLogData(), BlockNumber: big.NewInt(100)},
						}, nil)
				}

				// Prior tx used less gas than requested => retry path.
				evmServiceMock.EXPECT().
					GetTransactionByHash(mock.Anything, evmtypes.GetTransactionByHashRequest{Hash: priorFailedTxHash, IsExternal: false}).
					Return(&evmtypes.Transaction{Gas: writeReportGasLimit - 1}, nil)

				receipt := evmtypes.Receipt{
					Status:            1,
					TxHash:            receiptTxHash,
					GasUsed:           1000,
					EffectiveGasPrice: big.NewInt(2),
				}
				evmServiceMock.EXPECT().
					GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: receiptTxHash, IsExternal: false}).
					Return(&receipt, nil)

				txFee := int64(2000)
				evmServiceMock.EXPECT().
					CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).
					Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(txFee)}, nil)

				txResult, err := service.WriteReport(ctx, capabilitiesMetadata, writeReportRequest)
				require.NoError(t, err)
				require.NotNil(t, txResult)
				require.NotNil(t, txResult.Response)

				require.Equal(t, receiptTxHash[:], txResult.Response.TxHash)
				require.NotNil(t, txResult.Response.ReceiverContractExecutionStatus)
				require.Equal(t, evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_REVERTED.Enum(), txResult.Response.ReceiverContractExecutionStatus.Enum())
				evmtest.ValidateMeteringWriteReport(t, txResult.ResponseMetadata, 1, "0.000000000000002", "2000")
			})
		}
	})

	t.Run("Invalid transmission state (default switch) => returns error", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		_, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		const invalidState = contracts.TransmissionStateFailed + 10

		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, mock.Anything).
			Return(contracts.TransmissionInfo{
				Success:         false,
				InvalidReceiver: false,
				State:           invalidState,
			}, nil).
			Once()

		_, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.Error(t, err)
		require.Contains(t, err.Error(), getInvalidStateErrorMessage(invalidState))

		// Prove we didn't attempt to submit anything.
		mockForwarderClient.AssertNotCalled(t, "InvokeOnReport", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})
}

func TestPollTransmissionInfo_QueuePositionScenarios(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("position 0 succeeded, others return succeeded", func(t *testing.T) {
		for _, queuePosition := range []int{0, 1, 2, 3} {
			t.Run("queue position "+strconv.Itoa(queuePosition), func(t *testing.T) {
				wr, testLogger, mockForwarderClient, request, transmissionID :=
					setupPollTransmissionInfoForQueuePosition(t, queuePosition)

				expectedInfo := contracts.TransmissionInfo{
					Success:         true,
					InvalidReceiver: false,
					State:           contracts.TransmissionStateSucceeded,
				}
				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, transmissionID).
					Return(expectedInfo, nil).
					Once()

				txHashRetriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
				info, err := wr.pollTransmissionInfo(ctx, request, monitoring.TelemetryContext{}, transmissionID, queuePosition, txHashRetriever)
				require.NoError(t, err)
				require.Equal(t, expectedInfo.State, info.State)
			})
		}
	})

	t.Run("position 0 failed, next one succeeded, rest handle success", func(t *testing.T) {
		for _, queuePosition := range []int{0, 1, 2, 3} {
			t.Run("queue position "+strconv.Itoa(queuePosition), func(t *testing.T) {
				wr, testLogger, mockForwarderClient, request, transmissionID :=
					setupPollTransmissionInfoForQueuePosition(t, queuePosition)

				expectedState := contracts.TransmissionStateSucceeded
				if queuePosition == 0 {
					expectedState = contracts.TransmissionStateFailed
				}

				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, transmissionID).
					Return(contracts.TransmissionInfo{
						Success:         expectedState == contracts.TransmissionStateSucceeded,
						InvalidReceiver: false,
						State:           expectedState,
					}, nil).
					Once()

				txHashRetriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
				info, err := wr.pollTransmissionInfo(ctx, request, monitoring.TelemetryContext{}, transmissionID, queuePosition, txHashRetriever)
				require.NoError(t, err)
				require.Equal(t, expectedState, info.State)
			})
		}
	})

	t.Run("all positions fail", func(t *testing.T) {
		for _, queuePosition := range []int{0, 1, 2, 3} {
			t.Run("queue position "+strconv.Itoa(queuePosition), func(t *testing.T) {
				wr, testLogger, mockForwarderClient, request, transmissionID :=
					setupPollTransmissionInfoForQueuePosition(t, queuePosition)

				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, transmissionID).
					Return(contracts.TransmissionInfo{
						Success:         false,
						InvalidReceiver: false,
						State:           contracts.TransmissionStateFailed,
					}, nil).
					Once()

				if queuePosition > 0 {
					logs := []*evmtypes.Log{
						{TxHash: evmtypes.Hash(test.RandomBytes(32)), Data: failedLogData(), BlockNumber: big.NewInt(100)},
						{TxHash: evmtypes.Hash(test.RandomBytes(32)), Data: failedLogData(), BlockNumber: big.NewInt(101)},
						{TxHash: evmtypes.Hash(test.RandomBytes(32)), Data: failedLogData(), BlockNumber: big.NewInt(102)},
					}
					mockForwarderClient.EXPECT().
						GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
						Return(logs, nil)
				}

				txHashRetriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
				info, err := wr.pollTransmissionInfo(ctx, request, monitoring.TelemetryContext{}, transmissionID, queuePosition, txHashRetriever)
				require.NoError(t, err)
				require.Equal(t, contracts.TransmissionStateFailed, info.State)
			})
		}
	})

	t.Run("failed with enough gas early returns without waiting for delta stage", func(t *testing.T) {
		// Positions 2+: with a single prior failed attempt the queue-count exit doesn't apply,
		// so only the prior tx's gas can end polling early.
		for _, queuePosition := range []int{2, 3} {
			t.Run("queue position "+strconv.Itoa(queuePosition), func(t *testing.T) {
				wr, testLogger, mockForwarderClient, request, transmissionID :=
					setupPollTransmissionInfoForQueuePosition(t, queuePosition)
				wr.transmissionScheduler.DeltaStage = 5 * time.Second

				requestedGasLimit := uint64(500_000)
				request.GasConfig = &evm.GasConfig{GasLimit: requestedGasLimit}

				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, transmissionID).
					Return(contracts.TransmissionInfo{
						Success: false,
						State:   contracts.TransmissionStateFailed,
					}, nil).
					Once()

				// One prior failed attempt (fewer than queuePosition), sent with the requested gas:
				// a retry would not deliver more gas, so polling stops without waiting.
				priorTxHash := evmtypes.Hash(test.RandomBytes(32))
				mockForwarderClient.EXPECT().
					GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
					Return([]*evmtypes.Log{{TxHash: priorTxHash, Data: failedLogData(), BlockNumber: big.NewInt(100)}}, nil)
				mockEVMService := mocks2.NewEVMService(t)
				expectLatestHeader(mockEVMService)
				mockEVMService.EXPECT().
					GetTransactionByHash(mock.Anything, evmtypes.GetTransactionByHashRequest{Hash: priorTxHash, IsExternal: false}).
					Return(&evmtypes.Transaction{Gas: requestedGasLimit}, nil)
				wr.EVMService = mockEVMService

				start := time.Now()
				txHashRetriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
				info, err := wr.pollTransmissionInfo(ctx, request, monitoring.TelemetryContext{}, transmissionID, queuePosition, txHashRetriever)
				require.NoError(t, err)
				require.Equal(t, contracts.TransmissionStateFailed, info.State)
				require.Less(t, time.Since(start), 500*time.Millisecond)
			})
		}
	})

	t.Run("failed with insufficient gas waits until prior queue nodes attempted", func(t *testing.T) {
		const queuePosition = 2
		wr, testLogger, mockForwarderClient, request, transmissionID :=
			setupPollTransmissionInfoForQueuePosition(t, queuePosition)
		wr.transmissionScheduler.DeltaStage = 200 * time.Millisecond

		requestedGasLimit := uint64(500_000)
		request.GasConfig = &evm.GasConfig{GasLimit: requestedGasLimit}

		failedInfo := contracts.TransmissionInfo{
			Success: false,
			State:   contracts.TransmissionStateFailed,
		}

		mockForwarderClient.EXPECT().
			GetTransmissionInfo(mock.Anything, transmissionID).
			Return(failedInfo, nil).
			Maybe()

		// The prior attempt was sent with less gas than requested, so a retry would help and
		// polling keeps waiting for the delta stage.
		priorTxHash := evmtypes.Hash(test.RandomBytes(32))
		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]*evmtypes.Log{
				{TxHash: priorTxHash, Data: failedLogData(), BlockNumber: big.NewInt(100)},
			}, nil).
			Maybe()
		mockEVMService := mocks2.NewEVMService(t)
		expectLatestHeader(mockEVMService)
		mockEVMService.EXPECT().
			GetTransactionByHash(mock.Anything, evmtypes.GetTransactionByHashRequest{Hash: priorTxHash, IsExternal: false}).
			Return(&evmtypes.Transaction{Gas: requestedGasLimit - 100_000}, nil).
			Maybe()
		wr.EVMService = mockEVMService

		start := time.Now()
		txHashRetriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		info, err := wr.pollTransmissionInfo(ctx, request, monitoring.TelemetryContext{}, transmissionID, queuePosition, txHashRetriever)
		require.NoError(t, err)
		require.Equal(t, contracts.TransmissionStateFailed, info.State)
		require.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond)
	})

	t.Run("failed with insufficient gas returns early once prior nodes attempted", func(t *testing.T) {
		const queuePosition = 2
		wr, testLogger, mockForwarderClient, request, transmissionID :=
			setupPollTransmissionInfoForQueuePosition(t, queuePosition)
		wr.transmissionScheduler.DeltaStage = 5 * time.Second

		request.GasConfig = &evm.GasConfig{GasLimit: 500_000}

		// All prior queue nodes already attempted (2 failed attempts >= queue position), so
		// polling stops without needing the prior tx's gas.
		mockForwarderClient.
			On("GetTransmissionInfo", mock.Anything, transmissionID).
			Return(contracts.TransmissionInfo{
				Success: false,
				State:   contracts.TransmissionStateFailed,
			}, nil).
			Once()

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return([]*evmtypes.Log{
				{TxHash: evmtypes.Hash(test.RandomBytes(32)), Data: failedLogData(), BlockNumber: big.NewInt(100)},
				{TxHash: evmtypes.Hash(test.RandomBytes(32)), Data: failedLogData(), BlockNumber: big.NewInt(101)},
			}, nil).
			Once()

		start := time.Now()
		txHashRetriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		info, err := wr.pollTransmissionInfo(ctx, request, monitoring.TelemetryContext{}, transmissionID, queuePosition, txHashRetriever)
		require.NoError(t, err)
		require.Equal(t, contracts.TransmissionStateFailed, info.State)
		require.Less(t, time.Since(start), 500*time.Millisecond)
	})
}

func TestPollTransmissionInfo_RaceConditions(t *testing.T) {
	t.Parallel()

	t.Run("timer returns stale state without final read", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		wr, testLogger, mockForwarderClient, request, transmissionID := setupPollTransmissionInfoForQueuePosition(t, 1)
		wr.transmissionScheduler.DeltaStage = 150 * time.Millisecond

		var chainStateUpdated atomic.Bool
		go func() {
			time.Sleep(120 * time.Millisecond)
			chainStateUpdated.Store(true)
		}()

		mockForwarderClient.EXPECT().
			GetTransmissionInfo(mock.Anything, transmissionID).
			RunAndReturn(func(context.Context, contracts.TransmissionID) (contracts.TransmissionInfo, error) {
				if chainStateUpdated.Load() {
					return contracts.TransmissionInfo{
						Success: true,
						State:   contracts.TransmissionStateSucceeded,
					}, nil
				}
				return contracts.TransmissionInfo{
					Success: false,
					State:   contracts.TransmissionStateNotAttempted,
				}, nil
			}).
			Maybe()

		txHashRetriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		info, err := wr.pollTransmissionInfo(ctx, request, monitoring.TelemetryContext{}, transmissionID, 1, txHashRetriever)
		require.NoError(t, err)
		require.True(t, chainStateUpdated.Load(), "state should have changed before stage timer returned")
		require.Equal(t, contracts.TransmissionStateSucceeded, info.State)
	})

	t.Run("all rpc errors including boundary read return error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		wr, testLogger, mockForwarderClient, request, transmissionID := setupPollTransmissionInfoForQueuePosition(t, 2)
		wr.transmissionScheduler.DeltaStage = 50 * time.Millisecond

		var rpcCalls atomic.Int64
		mockForwarderClient.EXPECT().
			GetTransmissionInfo(mock.Anything, transmissionID).
			RunAndReturn(func(context.Context, contracts.TransmissionID) (contracts.TransmissionInfo, error) {
				rpcCalls.Add(1)
				return contracts.TransmissionInfo{}, errors.New("rpc unavailable")
			}).
			Maybe()

		txHashRetriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		_, err := wr.pollTransmissionInfo(ctx, request, monitoring.TelemetryContext{}, transmissionID, 2, txHashRetriever)
		require.Greater(t, rpcCalls.Load(), int64(0))
		require.Error(t, err)
	})
}

func TestExecuteWriteReport_RaceConditionDuplicateInvocations(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	testLogger := logger.Test(t)
	mockEVMService := mocks2.NewEVMService(t)
	expectLatestHeader(mockEVMService)
	sharedForwarder := mocks.NewCREForwarderClient(t)

	mockEVMService.EXPECT().
		GetTransactionReceipt(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, req evmtypes.GeTransactionReceiptRequest) (*evmtypes.Receipt, error) {
			return &evmtypes.Receipt{
				Status:            1,
				TxHash:            req.Hash,
				GasUsed:           1000,
				EffectiveGasPrice: big.NewInt(2),
			}, nil
		}).
		Maybe()
	mockEVMService.EXPECT().
		CalculateTransactionFee(mock.Anything, mock.Anything).
		Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(2000)}, nil).
		Maybe()
	var nodeA p2ptypes.PeerID
	nodeA[0] = 0x01
	var nodeB p2ptypes.PeerID
	nodeB[0] = 0x02
	members := []p2ptypes.PeerID{nodeA, nodeB}

	schedulerA := ts.NewTransmissionScheduler(nodeA, members, 80*time.Millisecond, 1, testLogger)
	schedulerB := ts.NewTransmissionScheduler(nodeB, members, 80*time.Millisecond, 1, testLogger)

	serviceA := createMocksAndCapabilityWithScheduler(t, testLogger, mockEVMService, sharedForwarder, schedulerA)
	serviceB := createMocksAndCapabilityWithScheduler(t, testLogger, mockEVMService, sharedForwarder, schedulerB)

	reportMetadata := createTestReportMetadata()
	encodedReportMetadata, err := reportMetadata.Encode()
	require.NoError(t, err)

	receiver := testutils.NewAddress().Bytes()
	reqA := &evm.WriteReportRequest{
		Receiver: receiver,
		Report: &workflowpb.ReportResponse{
			RawReport:     encodedReportMetadata,
			ReportContext: []byte{},
			Sigs:          generateRandomSignatures(),
		},
	}
	reqB := &evm.WriteReportRequest{
		Receiver: receiver,
		Report: &workflowpb.ReportResponse{
			RawReport:     encodedReportMetadata,
			ReportContext: []byte{},
			Sigs:          generateRandomSignatures(),
		},
	}

	metadata := createTestRequestMetadata(reportMetadata)
	transmissionID, err := getTransmissionID(metadata.WorkflowExecutionID, reqA)
	require.NoError(t, err)

	require.ElementsMatch(t, []int{0, 1}, []int{
		schedulerA.GetQueuePosition(transmissionID.String()),
		schedulerB.GetQueuePosition(transmissionID.String()),
	})

	var invokeCount atomic.Int64
	sharedForwarder.EXPECT().
		GetTransmissionInfo(mock.Anything, transmissionID).
		RunAndReturn(func(context.Context, contracts.TransmissionID) (contracts.TransmissionInfo, error) {
			if invokeCount.Load() >= 1 {
				return contracts.TransmissionInfo{
					Success:  true,
					State:    contracts.TransmissionStateSucceeded,
					GasLimit: big.NewInt(EnoughReceiverGas),
				}, nil
			}
			return contracts.TransmissionInfo{
				Success: false,
				State:   contracts.TransmissionStateNotAttempted,
			}, nil
		}).
		Maybe()
	sharedForwarder.EXPECT().
		InvokeOnReport(mock.Anything, common.BytesToAddress(receiver), mock.Anything, nonNilPositiveGasCfgMatcher()).
		RunAndReturn(func(context.Context, common.Address, *workflowpb.ReportResponse, *evm.GasConfig) (*evmtypes.TransactionResult, error) {
			callN := invokeCount.Add(1)
			txHash := evmtypes.Hash(test.RandomBytes(32))
			return &evmtypes.TransactionResult{
				TxHash:           txHash,
				TxStatus:         evmtypes.TxSuccess,
				TxIdempotencyKey: fmt.Sprintf("test-idempotency-key-%d", callN),
			}, nil
		}).
		Once()
	sharedForwarder.EXPECT().
		GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return([]*evmtypes.Log{{
			TxHash:      evmtypes.Hash(test.RandomBytes(32)),
			Data:        successLogData(),
			BlockNumber: big.NewInt(100),
		}}, nil).
		Maybe()

	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := serviceA.WriteReport(ctx, metadata, reqA)
		errCh <- err
	}()
	go func() {
		defer wg.Done()
		_, err := serviceB.WriteReport(ctx, metadata, reqB)
		errCh <- err
	}()
	wg.Wait()
	close(errCh)

	for writeErr := range errCh {
		require.NoError(t, writeErr)
	}

	require.EqualValues(t, 1, invokeCount.Load(), "only one node should submit for the same transmissionID")
}

func TestGetTransmissionID(t *testing.T) {
	t.Parallel()
	workflowExecutionID := hex.EncodeToString(test.RandomBytes(32))
	request := &evm.WriteReportRequest{}

	t.Run("Successfully creates transmission ID", func(t *testing.T) {
		reportMetadata := createTestReportMetadata()
		encodedReportMetadata, err := reportMetadata.Encode()
		require.NoError(t, err)

		workflowExecutionID := reportMetadata.ExecutionID
		request = &evm.WriteReportRequest{
			Receiver: test.RandomBytes(20),
			Report: &workflowpb.ReportResponse{
				RawReport: encodedReportMetadata,
			},
		}

		transmissionID, err := getTransmissionID(workflowExecutionID, request)
		require.NoError(t, err)

		expectedReceiver := common.BytesToAddress(request.Receiver)
		expectedWorkflowID, _ := hex.DecodeString(workflowExecutionID)
		expectedReportID, _ := hex.DecodeString(reportMetadata.ReportID)

		require.Equal(t, expectedReceiver, transmissionID.Receiver)
		require.Equal(t, [32]byte(expectedWorkflowID), transmissionID.WorkflowExecutionID)
		require.Equal(t, [2]byte(expectedReportID), transmissionID.ReportID)
	})

	t.Run("Fails when decodeReportMetadata returns error", func(t *testing.T) {
		request.Report = &workflowpb.ReportResponse{RawReport: []byte("invalid report data")}

		_, err := getTransmissionID(workflowExecutionID, request)
		require.Error(t, err)
	})

	t.Run("Fails when workflow execution ID is invalid hex", func(t *testing.T) {
		reportMetadata := createTestReportMetadata()
		encodedReportMetadata, err := reportMetadata.Encode()
		require.NoError(t, err)

		invalidWorkflowExecutionID := "invalid-hex-string"
		request := &evm.WriteReportRequest{
			Receiver: test.RandomBytes(20),
			Report: &workflowpb.ReportResponse{
				RawReport: encodedReportMetadata,
			},
		}

		_, err = getTransmissionID(invalidWorkflowExecutionID, request)
		require.Error(t, err)
	})
}

func toReceiptGasInfo(receipt evmtypes.Receipt) evmtypes.ReceiptGasInfo {
	return evmtypes.ReceiptGasInfo{
		GasUsed:           receipt.GasUsed,
		EffectiveGasPrice: receipt.EffectiveGasPrice,
	}
}

func TestFetchTransactionReceiptAndCreateReplyL1FeeFeatureFlag(t *testing.T) {
	t.Parallel()

	activeFrom := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	activeUntil := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	testCases := []struct {
		name               string
		executionTimestamp time.Time
		expectedGasInfo    evmtypes.ReceiptGasInfo
	}{
		{
			name:               "inactive flag omits L1 fee",
			executionTimestamp: activeFrom.Add(-time.Second),
			expectedGasInfo: evmtypes.ReceiptGasInfo{
				GasUsed:           1000,
				EffectiveGasPrice: big.NewInt(2),
			},
		},
		{
			name:               "active flag includes L1 fee",
			executionTimestamp: activeFrom,
			expectedGasInfo: evmtypes.ReceiptGasInfo{
				GasUsed:           1000,
				EffectiveGasPrice: big.NewInt(2),
				L1Fee:             big.NewInt(500),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			lggr := logger.Test(t)
			mockEVMService := mocks2.NewEVMService(t)
			expectLatestHeader(mockEVMService)
			txHash := evmtypes.Hash(test.RandomBytes(32))
			receipt := evmtypes.Receipt{
				Status:            1,
				TxHash:            txHash,
				GasUsed:           tc.expectedGasInfo.GasUsed,
				EffectiveGasPrice: tc.expectedGasInfo.EffectiveGasPrice,
				L1Fee:             big.NewInt(500),
			}

			mockEVMService.EXPECT().
				GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
				Return(&receipt, nil)
			mockEVMService.EXPECT().
				CalculateTransactionFee(mock.Anything, tc.expectedGasInfo).
				Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(2500)}, nil)

			wr := &WriteReport{
				EVMService: mockEVMService,
				lggr:       logger.Sugared(lggr),
				writeReportL1FeeActive: limits.NewRangeLimiter(settings.Range[commoncfg.Timestamp]{
					Lower: commoncfg.NewTimestamp(activeFrom),
					Upper: commoncfg.NewTimestamp(activeUntil),
				}),
				executionTimestamp: tc.executionTimestamp,
			}

			reply, err := wr.buildSuccessReply(t.Context(), txHash)
			require.NoError(t, err)
			require.Equal(t, pb.NewBigIntFromInt(big.NewInt(2500)), reply.TransactionFee)
		})
	}
}

func TestReplyFromReceiptBlockTimestamp(t *testing.T) {
	t.Parallel()

	activeFrom := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	activeUntil := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	blockNumber := big.NewInt(12345)
	blockHash := evmtypes.Hash(test.RandomBytes(32))
	const blockTimestampSeconds = uint64(1_767_225_600)

	testCases := []struct {
		name               string
		executionTimestamp time.Time
		receiverStatus     evm.ReceiverContractExecutionStatus
		receiptBlockNumber *big.Int
		// setupHeader registers the HeaderByNumber expectation; nil asserts HeaderByNumber is never called.
		setupHeader       func(m *mocks2.EVMService)
		expectedTimestamp *uint64
		// expectedErr, when set, is a substring of the error replyFromReceipt must return.
		expectedErr string
	}{
		{
			name:               "inactive flag omits block timestamp without fetching the header",
			executionTimestamp: activeFrom.Add(-time.Second),
			receiverStatus:     evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS,
			receiptBlockNumber: blockNumber,
			expectedTimestamp:  nil,
		},
		{
			name:               "active flag includes block timestamp in microseconds on success",
			executionTimestamp: activeFrom,
			receiverStatus:     evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS,
			receiptBlockNumber: blockNumber,
			setupHeader: func(m *mocks2.EVMService) {
				m.EXPECT().
					HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: blockNumber}).
					Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: blockNumber, Hash: blockHash, Timestamp: blockTimestampSeconds}}, nil).
					Once()
			},
			expectedTimestamp: new(blockTimestampSeconds * 1_000_000),
		},
		{
			name:               "active flag includes block timestamp on revert",
			executionTimestamp: activeFrom,
			receiverStatus:     evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_REVERTED,
			receiptBlockNumber: blockNumber,
			setupHeader: func(m *mocks2.EVMService) {
				m.EXPECT().
					HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: blockNumber}).
					Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: blockNumber, Hash: blockHash, Timestamp: blockTimestampSeconds}}, nil).
					Once()
			},
			expectedTimestamp: new(blockTimestampSeconds * 1_000_000),
		},
		{
			name:               "header hash mismatch is retried until the header matches the receipt",
			executionTimestamp: activeFrom,
			receiverStatus:     evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS,
			receiptBlockNumber: blockNumber,
			setupHeader: func(m *mocks2.EVMService) {
				m.EXPECT().
					HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: blockNumber}).
					Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: blockNumber, Hash: evmtypes.Hash(test.RandomBytes(32)), Timestamp: blockTimestampSeconds + 12}}, nil).
					Once()
				m.EXPECT().
					HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: blockNumber}).
					Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: blockNumber, Hash: blockHash, Timestamp: blockTimestampSeconds}}, nil).
					Once()
			},
			expectedTimestamp: new(blockTimestampSeconds * 1_000_000),
		},
		{
			name:               "persistent header hash mismatch fails the reply",
			executionTimestamp: activeFrom,
			receiverStatus:     evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS,
			receiptBlockNumber: blockNumber,
			setupHeader: func(m *mocks2.EVMService) {
				m.EXPECT().
					HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: blockNumber}).
					Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: blockNumber, Hash: evmtypes.Hash(test.RandomBytes(32)), Timestamp: blockTimestampSeconds}}, nil)
			},
			expectedErr: "does not match receipt block hash",
		},
		{
			name:               "header lookup failure fails the reply",
			executionTimestamp: activeFrom,
			receiverStatus:     evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS,
			receiptBlockNumber: blockNumber,
			setupHeader: func(m *mocks2.EVMService) {
				m.EXPECT().
					HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: blockNumber}).
					Return(nil, errors.New("rpc unavailable"))
			},
			expectedErr: "rpc unavailable",
		},
		{
			name:               "empty header fails the reply",
			executionTimestamp: activeFrom,
			receiverStatus:     evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS,
			receiptBlockNumber: blockNumber,
			setupHeader: func(m *mocks2.EVMService) {
				m.EXPECT().
					HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: blockNumber}).
					Return(&evmtypes.HeaderByNumberReply{}, nil)
			},
			expectedErr: "empty header returned",
		},
		{
			name:               "zero header timestamp fails the reply",
			executionTimestamp: activeFrom,
			receiverStatus:     evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS,
			receiptBlockNumber: blockNumber,
			setupHeader: func(m *mocks2.EVMService) {
				m.EXPECT().
					HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: blockNumber}).
					Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: blockNumber, Hash: blockHash}}, nil).
					Once()
			},
			expectedErr: "invalid timestamp 0",
		},
		{
			name:               "receipt without block number fails the reply without fetching the header",
			executionTimestamp: activeFrom,
			receiverStatus:     evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS,
			receiptBlockNumber: nil,
			expectedErr:        "receipt has no valid block number",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			lggr := logger.Test(t)
			mockEVMService := mocks2.NewEVMService(t)
			expectLatestHeader(mockEVMService)
			txHash := evmtypes.Hash(test.RandomBytes(32))
			receipt := evmtypes.Receipt{
				Status:            1,
				TxHash:            txHash,
				GasUsed:           1000,
				EffectiveGasPrice: big.NewInt(2),
				BlockHash:         blockHash,
				BlockNumber:       tc.receiptBlockNumber,
			}

			mockEVMService.EXPECT().
				GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
				Return(&receipt, nil)
			mockEVMService.EXPECT().
				CalculateTransactionFee(mock.Anything, mock.Anything).
				Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(2000)}, nil)
			if tc.setupHeader != nil {
				tc.setupHeader(mockEVMService)
			}

			wr := &WriteReport{
				EVMService: mockEVMService,
				lggr:       logger.Sugared(lggr),
				writeReportBlockTimestampActive: limits.NewRangeLimiter(settings.Range[commoncfg.Timestamp]{
					Lower: commoncfg.NewTimestamp(activeFrom),
					Upper: commoncfg.NewTimestamp(activeUntil),
				}),
				executionTimestamp: tc.executionTimestamp,
			}

			// Short timeout so the internal retry loop gives up quickly on the failure cases.
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()

			reply, err := wr.replyFromReceipt(ctx, txHash, tc.receiverStatus, nil)
			if tc.expectedErr != "" {
				require.Nil(t, reply)
				require.ErrorContains(t, err, fmt.Sprintf("failed to get block timestamp for tx hash 0x%x", txHash[:]))
				require.ErrorContains(t, err, tc.expectedErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, reply)
			require.Equal(t, txHash[:], reply.TxHash)
			require.Equal(t, pb.NewBigIntFromInt(big.NewInt(2000)), reply.TransactionFee)
			require.Equal(t, tc.receiverStatus, reply.GetReceiverContractExecutionStatus())
			require.Equal(t, tc.expectedTimestamp, reply.BlockTimestamp)
		})
	}
}

func TestReplyFromReceiptBlockTimestamp_NilLimiterOmitsTimestamp(t *testing.T) {
	t.Parallel()

	mockEVMService := mocks2.NewEVMService(t)

	expectLatestHeader(mockEVMService)
	txHash := evmtypes.Hash(test.RandomBytes(32))
	mockEVMService.EXPECT().
		GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
		Return(&evmtypes.Receipt{Status: 1, TxHash: txHash, GasUsed: 1, EffectiveGasPrice: big.NewInt(1), BlockNumber: big.NewInt(1)}, nil)
	mockEVMService.EXPECT().
		CalculateTransactionFee(mock.Anything, mock.Anything).
		Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(1)}, nil)

	wr := &WriteReport{
		EVMService:         mockEVMService,
		lggr:               logger.Sugared(logger.Test(t)),
		executionTimestamp: time.Now(),
	}

	reply, err := wr.buildSuccessReply(t.Context(), txHash)
	require.NoError(t, err)
	require.Nil(t, reply.BlockTimestamp)
}

// TestWriteReportBlockTimestamp_FeatureFlagWiring exercises the full WriteReport flow with the
// limiter built by initLimiters from the cresettings default, so it covers the wiring from
// FeatureEVMWriteReportBlockTimestampActivePeriod through to the reply.
func TestWriteReportBlockTimestamp_FeatureFlagWiring(t *testing.T) {
	t.Parallel()

	activePeriod := cresettings.Default.PerWorkflow.FeatureEVMWriteReportBlockTimestampActivePeriod.DefaultValue
	activeFrom := time.Unix(int64(activePeriod.Lower), 0).UTC()

	testCases := []struct {
		name               string
		executionTimestamp time.Time
		expectHeaderFetch  bool
	}{
		{
			name:               "execution timestamp before the default active period",
			executionTimestamp: activeFrom.Add(-time.Second),
			expectHeaderFetch:  false,
		},
		{
			name:               "execution timestamp within the default active period",
			executionTimestamp: activeFrom,
			expectHeaderFetch:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			lggr := logger.Test(t)
			evmServiceMock := mocks2.NewEVMService(t)
			expectLatestHeader(evmServiceMock)
			mockForwarderClient := mocks.NewCREForwarderClient(t)
			var peerID p2ptypes.PeerID
			peerID[0] = 0x01
			scheduler := ts.NewTransmissionScheduler(peerID, []p2ptypes.PeerID{peerID}, 10*time.Millisecond, 2, lggr)
			service := createMocksAndCapabilityWithScheduler(t, lggr, evmServiceMock, mockForwarderClient, scheduler)

			mockForwarderClient.On("GetTransmissionInfo", mock.Anything, mock.Anything).Return(contracts.TransmissionInfo{
				Success: true,
				State:   contracts.TransmissionStateSucceeded,
			}, nil).Once()
			txHash := evmtypes.Hash(test.RandomBytes(32))
			expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

			blockNumber := big.NewInt(100)
			blockHash := evmtypes.Hash(test.RandomBytes(32))
			receipt := evmtypes.Receipt{
				Status:            1,
				TxHash:            txHash,
				GasUsed:           1000,
				EffectiveGasPrice: big.NewInt(2),
				BlockHash:         blockHash,
				BlockNumber:       blockNumber,
			}
			evmServiceMock.EXPECT().
				GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
				Return(&receipt, nil)
			evmServiceMock.EXPECT().
				CalculateTransactionFee(mock.Anything, mock.Anything).
				Return(&evmtypes.TransactionFee{TransactionFee: big.NewInt(2000)}, nil)

			const blockTimestampSeconds = uint64(1_767_225_600)
			if tc.expectHeaderFetch {
				evmServiceMock.EXPECT().
					HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: blockNumber}).
					Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: blockNumber, Hash: blockHash, Timestamp: blockTimestampSeconds}}, nil).
					Once()
			}

			fixture := newWriteReportTestFixture(t)
			md := fixture.metadata
			md.ExecutionTimestamp = tc.executionTimestamp

			var expectedTimestamp *uint64
			if tc.expectHeaderFetch {
				expectedTimestamp = new(blockTimestampSeconds * 1_000_000)
			}

			txResult, err := service.WriteReport(t.Context(), md, fixture.request)
			require.NoError(t, err)
			equalWriteReportReply(t, &evm.WriteReportReply{
				TxStatus:                        evm.TxStatus_TX_STATUS_SUCCESS,
				TxHash:                          txHash[:],
				ReceiverContractExecutionStatus: evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS.Enum(),
				TransactionFee:                  pb.NewBigIntFromInt(big.NewInt(2000)),
				BlockTimestamp:                  expectedTimestamp,
			}, txResult.Response)
		})
	}
}

// TestReplyFromReceipt_ReceiptErrorIncludesTxHash verifies the format of the error returned when
// the receipt fetch fails: the message must embed the tx hash as a single 0x-prefixed 64-char
// lowercase hex string and must wrap the underlying RPC error. This guards against a regression
// where the hash was double hex-encoded (e.g. fmt "%x" applied to an already hex-encoded string).
func TestReplyFromReceipt_ReceiptErrorIncludesTxHash(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	mockEVMService := mocks2.NewEVMService(t)
	expectLatestHeader(mockEVMService)

	// Deterministic hash so the exact hex rendering can be asserted.
	var txHash evmtypes.Hash
	for i := range txHash {
		txHash[i] = byte(i)
	}
	expectedHashHex := hex.EncodeToString(txHash[:]) // 64 lowercase hex chars, no 0x prefix

	rpcErr := errors.New("rpc error: code = Unknown desc = RPC call failed: not found")
	mockEVMService.EXPECT().
		GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).
		Return((*evmtypes.Receipt)(nil), rpcErr)

	wr := &WriteReport{
		EVMService: mockEVMService,
		lggr:       logger.Sugared(lggr),
	}

	// Short timeout so the internal retry loop returns the underlying RPC error quickly.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	reply, err := wr.buildSuccessReply(ctx, txHash)
	require.Nil(t, reply)
	require.Error(t, err)

	// Exact format: "failed to get transaction receipt for tx hash 0x<64-hex>: <rpc error>".
	expectedMsg := fmt.Sprintf("failed to get transaction receipt for tx hash 0x%s: %s", expectedHashHex, rpcErr.Error())
	require.Equal(t, expectedMsg, err.Error())

	// The hash is the 64-char hex of the bytes, present exactly once, not double-encoded.
	require.Len(t, expectedHashHex, 64)
	require.Contains(t, err.Error(), "0x"+expectedHashHex)
	doubleEncoded := hex.EncodeToString([]byte(expectedHashHex)) // what "%x" on an already-hex string produced
	require.NotContains(t, err.Error(), doubleEncoded)

	// The underlying RPC error must remain unwrappable.
	require.ErrorIs(t, err, rpcErr)
}

// TestWriteReport_RevertReceiptFetchFailsReturnsUserError verifies the places where a reverted
// transmission has a known user-facing reason, but the reverted reply cannot be built because the
// receipt fetch fails. In all cases the revert reason remains the root user error and the RPC
// failure is retained as secondary context.
func TestWriteReport_RevertReceiptFetchFailsReturnsUserError(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name           string
		setup          func(t *testing.T, evmServiceMock *mocks2.EVMService, mockForwarderClient *mocks.CREForwarderClient, fixture writeReportTestFixture, txHash evmtypes.Hash) error
		run            func(t *testing.T, ctx context.Context, service *EVM, fixture writeReportTestFixture) (capabilities.ResponseMetadata, error)
		expectedReason func(fixture writeReportTestFixture) string
		assertUserErr  func(t *testing.T, service *EVM, err error)
		assertMetadata func(t *testing.T, metadata capabilities.ResponseMetadata)
		assertNoInvoke bool
	}

	writeReportCall := func(t *testing.T, ctx context.Context, service *EVM, fixture writeReportTestFixture) (capabilities.ResponseMetadata, error) {
		t.Helper()

		_, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		return capabilities.ResponseMetadata{}, err
	}

	requireExecuteWriteReportUserError := func(t *testing.T, service *EVM, err error) {
		t.Helper()

		require.Error(t, err)
		require.True(t, service.isUserErrorWriteReport(err))
		capErr := capcommon.GetError(err, service.isUserErrorWriteReport(err))
		require.Equal(t, caperrors.OriginUser, capErr.Origin())
	}

	testCases := []testCase{
		{
			name: "prior invalid receiver",
			setup: func(t *testing.T, evmServiceMock *mocks2.EVMService, mockForwarderClient *mocks.CREForwarderClient, fixture writeReportTestFixture, txHash evmtypes.Hash) error {
				t.Helper()

				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, mock.Anything).
					Return(contracts.TransmissionInfo{
						Success:         false,
						InvalidReceiver: true,
						State:           contracts.TransmissionStateInvalidReceiver,
						GasLimit:        big.NewInt(EnoughReceiverGas),
					}, nil).
					Once()
				expectFailedTransmissionEvent(t, mockForwarderClient, txHash)
				return expectReceiptFetchFailure(t, evmServiceMock, txHash)
			},
			run:            writeReportCall,
			expectedReason: func(fixture writeReportTestFixture) string { return fixture.transmissionID.InvalidReceiverMessage() },
			assertUserErr:  func(t *testing.T, _ *EVM, err error) { requirePublicUserError(t, err) },
			assertNoInvoke: true,
		},
		{
			name: "prior failed transmission with enough gas",
			setup: func(t *testing.T, evmServiceMock *mocks2.EVMService, mockForwarderClient *mocks.CREForwarderClient, fixture writeReportTestFixture, txHash evmtypes.Hash) error {
				t.Helper()

				desiredReceiverGas := uint64(EnoughReceiverGas * 100)
				writeReportGasLimit := contracts.ForwarderGasOverhead(0) + desiredReceiverGas
				fixture.request.GasConfig = &evm.GasConfig{GasLimit: writeReportGasLimit}
				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, mock.Anything).
					Return(contracts.TransmissionInfo{
						Success:         false,
						InvalidReceiver: false,
						State:           contracts.TransmissionStateFailed,
						GasLimit:        new(big.Int).SetUint64(desiredReceiverGas + 1),
					}, nil).
					Once()
				expectFailedTransmissionEvent(t, mockForwarderClient, txHash)
				// Prior tx carried exactly the requested gas limit => genuine revert, no retry.
				evmServiceMock.EXPECT().
					GetTransactionByHash(mock.Anything, evmtypes.GetTransactionByHashRequest{Hash: txHash, IsExternal: false}).
					Return(&evmtypes.Transaction{Gas: writeReportGasLimit}, nil)
				return expectReceiptFetchFailure(t, evmServiceMock, txHash)
			},
			run:            writeReportCall,
			expectedReason: func(writeReportTestFixture) string { return UnknownIssueExecutingReceiverContractMessage },
			assertUserErr:  func(t *testing.T, _ *EVM, err error) { requirePublicUserError(t, err) },
			assertNoInvoke: true,
		},
		{
			name: "new failed transmission after local submit",
			setup: func(t *testing.T, evmServiceMock *mocks2.EVMService, mockForwarderClient *mocks.CREForwarderClient, fixture writeReportTestFixture, txHash evmtypes.Hash) error {
				t.Helper()

				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).
					Return(contracts.TransmissionInfo{
						Success:         false,
						InvalidReceiver: false,
						State:           contracts.TransmissionStateNotAttempted,
					}, nil).
					Once()
				mockForwarderClient.
					On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
					Return(&evmtypes.TransactionResult{
						TxHash:           txHash,
						TxStatus:         evmtypes.TxSuccess,
						TxIdempotencyKey: "failed-idempotency-key",
					}, nil).
					Once()
				mockForwarderClient.
					On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).
					Return(contracts.TransmissionInfo{
						Success:         false,
						InvalidReceiver: false,
						State:           contracts.TransmissionStateFailed,
						GasLimit:        big.NewInt(EnoughReceiverGas),
					}, nil).
					Once()
				return expectReceiptFetchFailure(t, evmServiceMock, txHash)
			},
			run: func(t *testing.T, ctx context.Context, service *EVM, fixture writeReportTestFixture) (capabilities.ResponseMetadata, error) {
				t.Helper()

				reply, responseMetadata, err := service.executeWriteReport(ctx, fixture.request, fixture.metadata, monitoring.TelemetryContext{})
				require.Nil(t, reply)
				return responseMetadata, err
			},
			expectedReason: func(writeReportTestFixture) string { return UnknownIssueExecutingReceiverContractMessage },
			assertUserErr:  requireExecuteWriteReportUserError,
			assertMetadata: func(t *testing.T, metadata capabilities.ResponseMetadata) {
				t.Helper()

				// The fee is derived from the receipt, so a receipt fetch failure means no metering.
				require.Empty(t, metadata.Metering)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			ctx = contexts.WithCRE(ctx, contexts.CRE{Workflow: "wf-id"})

			testLogger := logger.Test(t)
			evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)
			fixture := newWriteReportTestFixture(t)
			txHash := evmtypes.Hash(test.RandomBytes(32))

			rpcErr := tc.setup(t, evmServiceMock, mockForwarderClient, fixture, txHash)
			responseMetadata, err := tc.run(t, ctx, service, fixture)
			tc.assertUserErr(t, service, err)
			requireRevertReplyBuildError(t, err, tc.expectedReason(fixture), txHash, rpcErr)
			if tc.assertMetadata != nil {
				tc.assertMetadata(t, responseMetadata)
			}
			if tc.assertNoInvoke {
				mockForwarderClient.AssertNotCalled(t, "InvokeOnReport", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
			}
		})
	}
}

func createMocksAndCapability(t *testing.T, lggr logger.Logger) (*mocks2.EVMService, *mocks.CREForwarderClient, *EVM) {
	mockEVMService := mocks2.NewEVMService(t)
	expectLatestHeader(mockEVMService)
	mockForwarderClient := mocks.NewCREForwarderClient(t)
	mockEVMService.EXPECT().HeaderByNumber(mock.Anything, mock.Anything).Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: big.NewInt(100)}}, nil).Maybe()

	// Create a test TransmissionScheduler with a minimal DON setup
	// For tests, we use a single-node DON so position is always 0 (no waiting)
	var testPeerID p2ptypes.PeerID
	testPeerID[0] = 0x01
	testDONMembers := []p2ptypes.PeerID{testPeerID}
	transmissionScheduler := ts.NewTransmissionScheduler(
		testPeerID,
		testDONMembers,
		10*time.Millisecond, // Small deltaStage for tests
		2,
		lggr,
	)

	service := &EVM{
		keystoneForwarderAddress: common.BytesToAddress(test.RandomBytes(20)),
		forwarderClient:          mockForwarderClient,
		lggr:                     logger.Sugared(lggr),
		EVMService:               mockEVMService,
		ReceiverGasMinimum:       ConfiguredReceiverGasMinimum,
		forwarderGasOverhead:     contracts.ForwarderGasOverhead(0),
		chainSelector:            1,
		beholderProcessor:        test.NopBeholderProcessor{},
		messageBuilder:           monitoring.NewMessageBuilder(types.ChainInfo{}, capabilities.CapabilityInfo{}, ""),
		transmissionScheduler:    transmissionScheduler,
		txEvents:                 &recordingTxEventEmitter{},
	}
	require.NoError(t, service.initLimiters(limits.Factory{Logger: lggr}))
	t.Cleanup(func() { assert.NoError(t, service.Close()) })
	require.NotNil(t, service.txGasLimit)
	return mockEVMService, mockForwarderClient, service
}

func createMocksAndCapabilityWithScheduler(
	t *testing.T,
	lggr logger.Logger,
	evmService types.EVMService,
	forwarderClient contracts.CREForwarderClient,
	scheduler ts.TransmissionScheduler,
) *EVM {
	t.Helper()

	service := &EVM{
		keystoneForwarderAddress: common.BytesToAddress(test.RandomBytes(20)),
		forwarderClient:          forwarderClient,
		lggr:                     logger.Sugared(lggr),
		EVMService:               evmService,
		ReceiverGasMinimum:       ConfiguredReceiverGasMinimum,
		forwarderGasOverhead:     contracts.ForwarderGasOverhead(0),
		chainSelector:            1,
		beholderProcessor:        test.NopBeholderProcessor{},
		messageBuilder:           monitoring.NewMessageBuilder(types.ChainInfo{}, capabilities.CapabilityInfo{}, ""),
		transmissionScheduler:    scheduler,
	}
	require.NoError(t, service.initLimiters(limits.Factory{Logger: lggr}))
	t.Cleanup(func() { assert.NoError(t, service.Close()) })
	return service
}

func equalWriteReportReply(t *testing.T, expected *evm.WriteReportReply, actual *evm.WriteReportReply) {
	require.Equal(t, expected.TxStatus.Enum(), actual.TxStatus.Enum())
	require.Equal(t, expected.TxHash, actual.TxHash)
	require.Equal(t, expected.TransactionFee, actual.TransactionFee)
	if expected.ReceiverContractExecutionStatus != nil {
		require.NotNil(t, actual.ReceiverContractExecutionStatus)
		require.Equal(t, expected.ReceiverContractExecutionStatus.Enum(), actual.ReceiverContractExecutionStatus.Enum())
	}
	require.Equal(t, expected.ErrorMessage, actual.ErrorMessage)
	require.Equal(t, expected.BlockTimestamp, actual.BlockTimestamp)
}

func generateRandomSignatures() []*workflowpb.AttributedSignature {
	return []*workflowpb.AttributedSignature{
		{Signature: []byte{0x01, 0x02, 0x03, 0x04}},
		{Signature: []byte{0xAA, 0xBB, 0xCC, 0xDD}},
	}
}

func createTestReportMetadata() ocrtypes.Metadata {
	return ocrtypes.Metadata{
		Version:          1,
		ExecutionID:      hex.EncodeToString(test.RandomBytes(32)),
		Timestamp:        1000,
		DONID:            10,
		DONConfigVersion: 2,
		WorkflowID:       hex.EncodeToString(test.RandomBytes(32)),
		WorkflowName:     hex.EncodeToString(test.RandomBytes(10)),
		WorkflowOwner:    hex.EncodeToString(test.RandomBytes(20)),
		ReportID:         hex.EncodeToString(test.RandomBytes(2)),
	}
}

func createTestRequestMetadata(metadata ocrtypes.Metadata) capabilities.RequestMetadata {
	return capabilities.RequestMetadata{
		WorkflowID:               metadata.WorkflowID,
		WorkflowOwner:            metadata.WorkflowOwner,
		WorkflowName:             metadata.WorkflowName,
		WorkflowDonID:            metadata.DONID,
		WorkflowDonConfigVersion: metadata.DONConfigVersion,
		WorkflowExecutionID:      metadata.ExecutionID,
	}
}

func createReportAndMetadataForQueuePosition(t *testing.T, scheduler *ts.TransmissionScheduler, receiver []byte, desiredPosition int) (*workflowpb.ReportResponse, capabilities.RequestMetadata, contracts.TransmissionID) {
	t.Helper()

	for range 1000 {
		reportMetadata := createTestReportMetadata()
		encodedReportMetadata, err := reportMetadata.Encode()
		require.NoError(t, err)

		report := &workflowpb.ReportResponse{
			RawReport:     encodedReportMetadata,
			ReportContext: []byte{},
			Sigs:          generateRandomSignatures(),
		}
		request := &evm.WriteReportRequest{
			Receiver: receiver,
			Report:   report,
		}
		requestMetadata := createTestRequestMetadata(reportMetadata)
		transmissionID, err := getTransmissionID(requestMetadata.WorkflowExecutionID, request)
		require.NoError(t, err)

		if scheduler.GetQueuePosition(transmissionID.String()) == desiredPosition {
			return report, requestMetadata, transmissionID
		}
	}

	require.FailNow(t, "failed to generate metadata for desired queue position", "desiredPosition", desiredPosition)
	return nil, capabilities.RequestMetadata{}, contracts.TransmissionID{}
}

func setupPollTransmissionInfoForQueuePosition(
	t *testing.T,
	queuePosition int,
) (*WriteReport, logger.Logger, *mocks.CREForwarderClient, *evm.WriteReportRequest, contracts.TransmissionID) {
	t.Helper()

	testLogger := logger.Test(t)
	mockForwarderClient := mocks.NewCREForwarderClient(t)

	var testPeerID p2ptypes.PeerID
	testPeerID[0] = 0x01
	var otherPeerID1 p2ptypes.PeerID
	otherPeerID1[0] = 0x02
	var otherPeerID2 p2ptypes.PeerID
	otherPeerID2[0] = 0x03
	var otherPeerID3 p2ptypes.PeerID
	otherPeerID3[0] = 0x04

	scheduler := ts.NewTransmissionScheduler(
		testPeerID,
		[]p2ptypes.PeerID{testPeerID, otherPeerID1, otherPeerID2, otherPeerID3},
		10*time.Millisecond,
		2,
		testLogger,
	)

	wr := &WriteReport{
		forwarderClient:       mockForwarderClient,
		ReceiverGasMinimum:    ConfiguredReceiverGasMinimum,
		forwarderGasOverhead:  contracts.ForwarderGasOverhead(0),
		lggr:                  logger.Sugared(testLogger),
		beholderProcessor:     test.NopBeholderProcessor{},
		messageBuilder:        monitoring.NewMessageBuilder(types.ChainInfo{}, capabilities.CapabilityInfo{}, ""),
		transmissionScheduler: scheduler,
	}

	receiverAddress := testutils.NewAddress()
	signedReport, _, transmissionID := createReportAndMetadataForQueuePosition(
		t,
		&scheduler,
		receiverAddress.Bytes(),
		queuePosition,
	)

	request := &evm.WriteReportRequest{
		Receiver: receiverAddress.Bytes(),
		Report:   signedReport,
	}

	require.Equal(t, queuePosition, scheduler.GetQueuePosition(transmissionID.String()))
	return wr, testLogger, mockForwarderClient, request, transmissionID
}

func TestDecodeReportMetadata(t *testing.T) {
	t.Parallel()

	t.Run("Successfully decode valid report metadata", func(t *testing.T) {
		originalMetadata := createTestReportMetadata()
		encodedData, err := originalMetadata.Encode()
		require.NoError(t, err)

		decodedMetadata, err := capcommon.DecodeReportMetadata(encodedData)
		require.NoError(t, err)
		require.Equal(t, originalMetadata.Version, decodedMetadata.Version)
		require.Equal(t, originalMetadata.ExecutionID, decodedMetadata.ExecutionID)
		require.Equal(t, originalMetadata.ReportID, decodedMetadata.ReportID)
		require.Equal(t, originalMetadata.WorkflowID, decodedMetadata.WorkflowID)
		require.Equal(t, originalMetadata.WorkflowOwner, decodedMetadata.WorkflowOwner)
	})

	t.Run("Fail to decode invalid data", func(t *testing.T) {
		invalidData := []byte("invalid data")
		_, err := capcommon.DecodeReportMetadata(invalidData)
		require.Error(t, err)
		require.Contains(t, err.Error(), "metadata: raw too short")
	})

	t.Run("Fail to decode empty data", func(t *testing.T) {
		emptyData := []byte{}
		_, err := capcommon.DecodeReportMetadata(emptyData)
		require.Error(t, err)
	})
}

func TestExecuteWriteReport_MeteringMetadata(t *testing.T) {
	t.Parallel()

	t.Run("Successful transaction includes metering metadata", func(t *testing.T) {
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).Return(contracts.TransmissionInfo{
			Success:         false,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateNotAttempted,
		}, nil).Once()

		txHash := evmtypes.Hash(test.RandomBytes(32))

		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(&evmtypes.TransactionResult{
				TxHash:           txHash,
				TxStatus:         evmtypes.TxSuccess,
				TxIdempotencyKey: "test-idempotency-key",
			}, nil)

		transmissionInfo := contracts.TransmissionInfo{
			Success:         true,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateSucceeded,
			GasLimit:        big.NewInt(EnoughReceiverGas),
		}
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).Return(transmissionInfo, nil).Once()

		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).Return(&receipt, nil)
		evmServiceMock.EXPECT().CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).Return(&evmtypes.TransactionFee{
			TransactionFee: big.NewInt(2000),
		}, nil)

		ctx := contexts.WithCRE(t.Context(), contexts.CRE{Workflow: "wf-id"})
		reply, responseMetadata, err := service.executeWriteReport(ctx, fixture.request, fixture.metadata, monitoring.TelemetryContext{})
		require.NoError(t, err)
		require.NotNil(t, reply)
		require.Equal(t, evm.TxStatus_TX_STATUS_SUCCESS, reply.TxStatus)

		// Metering is derived from the same receipt fee as the reply.
		evmtest.ValidateMeteringWriteReport(t, responseMetadata, 1, "0.000000000000002", "2000")
	})

	t.Run("Transaction fee calculation failure returns error", func(t *testing.T) {
		// Short timeout so quick retry fails fast in tests
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).Return(contracts.TransmissionInfo{
			Success:         false,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateNotAttempted,
		}, nil).Once()

		txHash := evmtypes.Hash(test.RandomBytes(32))

		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(&evmtypes.TransactionResult{
				TxHash:           txHash,
				TxStatus:         evmtypes.TxSuccess,
				TxIdempotencyKey: "test-idempotency-key",
			}, nil)

		transmissionInfo := contracts.TransmissionInfo{
			Success:         true,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateSucceeded,
			GasLimit:        big.NewInt(EnoughReceiverGas),
		}
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).Return(transmissionInfo, nil).Once()

		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).Return(&receipt, nil)

		// Will be retried until context timeout
		expectedError := "fee calculation failed"
		evmServiceMock.EXPECT().CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).Return(nil, errors.New(expectedError))

		ctx = contexts.WithCRE(ctx, contexts.CRE{Workflow: "wf-id"})
		reply, responseMetadata, err := service.executeWriteReport(ctx, fixture.request, fixture.metadata, monitoring.TelemetryContext{})
		require.Error(t, err)
		require.Contains(t, err.Error(), expectedError)
		require.NotContains(t, err.Error(), "context deadline exceeded")
		require.Nil(t, reply)
		require.Empty(t, responseMetadata.Metering)
	})
}

func TestExecuteWriteReport_TransmissionStates(t *testing.T) {
	t.Parallel()

	t.Run("Already succeeded transmission returns metering metadata from the receipt", func(t *testing.T) {
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		transmissionInfo := contracts.TransmissionInfo{
			Success:         true,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateSucceeded,
		}
		ctx := contexts.WithCRE(t.Context(), contexts.CRE{Workflow: "wf-id"})
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).Return(transmissionInfo, nil)

		txHash := evmtypes.Hash(test.RandomBytes(32))

		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).Return(&receipt, nil)
		evmServiceMock.EXPECT().CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).Return(&evmtypes.TransactionFee{
			TransactionFee: big.NewInt(2000),
		}, nil)

		reply, responseMetadata, err := service.executeWriteReport(ctx, fixture.request, fixture.metadata, monitoring.TelemetryContext{})
		require.NoError(t, err)
		require.NotNil(t, reply)
		require.Equal(t, evm.TxStatus_TX_STATUS_SUCCESS, reply.TxStatus)

		// Nodes that did not transmit still meter the on-chain fee from the receipt.
		evmtest.ValidateMeteringWriteReport(t, responseMetadata, 1, "0.000000000000002", "2000")
	})

	t.Run("GetTransmissionInfo failure returns error with empty metadata", func(t *testing.T) {
		testLogger := logger.Test(t)
		_, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		// Short timeout so quick retry fails fast in tests
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		ctx = contexts.WithCRE(ctx, contexts.CRE{Workflow: "wf-id"})

		// Will be retried until context timeout
		expectedError := "transmission info error"
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).Return(contracts.TransmissionInfo{}, errors.New(expectedError))

		reply, responseMetadata, err := service.executeWriteReport(ctx, fixture.request, fixture.metadata, monitoring.TelemetryContext{})
		require.Error(t, err)
		require.Contains(t, err.Error(), expectedError)
		// Verify we get the original error, not a context timeout
		require.NotContains(t, err.Error(), "context deadline exceeded")
		require.Nil(t, reply)
		require.Empty(t, responseMetadata.Metering)
	})
}

func TestWriteReport_BillingMetadata(t *testing.T) {
	t.Parallel()

	t.Run("Successful WriteReport includes billing metadata", func(t *testing.T) {
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).Return(contracts.TransmissionInfo{
			Success:         false,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateNotAttempted,
		}, nil).Once()

		txHash := evmtypes.Hash(test.RandomBytes(32))

		mockForwarderClient.
			On("InvokeOnReport", mock.Anything, fixture.receiver, fixture.request.Report, nonNilPositiveGasCfgMatcher()).
			Return(&evmtypes.TransactionResult{
				TxHash:           txHash,
				TxStatus:         evmtypes.TxSuccess,
				TxIdempotencyKey: "test-idempotency-key",
			}, nil)

		transmissionInfo := contracts.TransmissionInfo{
			Success:         true,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateSucceeded,
			GasLimit:        big.NewInt(EnoughReceiverGas),
		}
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).Return(transmissionInfo, nil).Once()

		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(3),
		}
		evmServiceMock.EXPECT().GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).Return(&receipt, nil)
		evmServiceMock.EXPECT().CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).Return(&evmtypes.TransactionFee{
			TransactionFee: big.NewInt(3000),
		}, nil)

		result, err := service.WriteReport(t.Context(), fixture.metadata, fixture.request)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.Response)
		require.Equal(t, evm.TxStatus_TX_STATUS_SUCCESS, result.Response.TxStatus)

		meteringData := result.ResponseMetadata.Metering
		require.Len(t, meteringData, 1)
		require.Equal(t, "GAS.1", meteringData[0].SpendUnit)
		require.NotEmpty(t, meteringData[0].SpendValue)
	})

	t.Run("WriteReport with pre-existing successful transaction includes billing metadata", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		evmServiceMock, mockForwarderClient, service := createMocksAndCapability(t, testLogger)

		fixture := newWriteReportTestFixture(t)

		transmissionInfo := contracts.TransmissionInfo{
			Success:         true,
			InvalidReceiver: false,
			State:           contracts.TransmissionStateSucceeded,
		}
		mockForwarderClient.On("GetTransmissionInfo", mock.Anything, fixture.transmissionID).Return(transmissionInfo, nil)

		txHash := evmtypes.Hash(test.RandomBytes(32))

		expectSuccessfulTransmissionEvent(t, mockForwarderClient, txHash)

		receipt := evmtypes.Receipt{
			Status:            uint64(contracts.TransmissionStateSucceeded),
			TxHash:            txHash,
			GasUsed:           1000,
			EffectiveGasPrice: big.NewInt(2),
		}
		evmServiceMock.EXPECT().GetTransactionReceipt(mock.Anything, evmtypes.GeTransactionReceiptRequest{Hash: txHash, IsExternal: false}).Return(&receipt, nil)
		evmServiceMock.EXPECT().CalculateTransactionFee(mock.Anything, toReceiptGasInfo(receipt)).Return(&evmtypes.TransactionFee{
			TransactionFee: big.NewInt(2000),
		}, nil)

		result, err := service.WriteReport(ctx, fixture.metadata, fixture.request)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.Response)
		require.Equal(t, evm.TxStatus_TX_STATUS_SUCCESS, result.Response.TxStatus)

		// Nodes that did not transmit still meter the on-chain fee from the receipt.
		evmtest.ValidateMeteringWriteReport(t, result.ResponseMetadata, 1, "0.000000000000002", "2000")
	})
}

func TestParseReportResult(t *testing.T) {
	t.Parallel()

	t.Run("returns true for success result (0x01)", func(t *testing.T) {
		data := make([]byte, 32)
		data[31] = 0x01

		result, err := parseReportResult(data)
		require.NoError(t, err)
		require.True(t, result)
	})

	t.Run("returns false for failed result (0x00)", func(t *testing.T) {
		data := make([]byte, 32)

		result, err := parseReportResult(data)
		require.NoError(t, err)
		require.False(t, result)
	})

	t.Run("returns error for data shorter than 32 bytes", func(t *testing.T) {
		data := make([]byte, 31)

		_, err := parseReportResult(data)
		require.Error(t, err)
		require.Contains(t, err.Error(), "malformed log data: expected at least 32 bytes, got 31")
	})

	t.Run("returns error for empty data", func(t *testing.T) {
		_, err := parseReportResult([]byte{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "got 0")
	})

	t.Run("handles data longer than 32 bytes", func(t *testing.T) {
		data := make([]byte, 64)
		data[31] = 0x01

		result, err := parseReportResult(data)
		require.NoError(t, err)
		require.True(t, result)
	})

	t.Run("only checks byte 31 for result", func(t *testing.T) {
		// Any non-0x01 value at byte 31 is false
		data := make([]byte, 32)
		data[31] = 0x02

		result, err := parseReportResult(data)
		require.NoError(t, err)
		require.False(t, result)
	})
}

func TestBuildLogDetails(t *testing.T) {
	t.Parallel()

	t.Run("parses single successful log", func(t *testing.T) {
		txHash := evmtypes.Hash(test.RandomBytes(32))
		logs := []*evmtypes.Log{{
			TxHash:      txHash,
			BlockNumber: big.NewInt(100),
			Data:        successLogData(),
		}}

		details, err := buildLogDetails(logs)

		require.NoError(t, err)
		require.Len(t, details, 1)
		require.Equal(t, txHash, details[0].TxHash)
		require.Equal(t, big.NewInt(100), details[0].BlockNumber)
		require.True(t, details[0].IsSuccess)
	})

	t.Run("parses single failed log", func(t *testing.T) {
		txHash := evmtypes.Hash(test.RandomBytes(32))
		logs := []*evmtypes.Log{{
			TxHash:      txHash,
			BlockNumber: big.NewInt(200),
			Data:        failedLogData(),
		}}

		details, err := buildLogDetails(logs)

		require.NoError(t, err)
		require.Len(t, details, 1)
		require.Equal(t, txHash, details[0].TxHash)
		require.False(t, details[0].IsSuccess)
	})

	t.Run("returns error for malformed log data", func(t *testing.T) {
		txHash := evmtypes.Hash(test.RandomBytes(32))
		logs := []*evmtypes.Log{{
			TxHash:      txHash,
			BlockNumber: big.NewInt(100),
			Data:        []byte{0x01}, // Too short
		}}

		_, err := buildLogDetails(logs)

		require.Error(t, err)
		require.Contains(t, err.Error(), "malformed log data")
		require.Contains(t, err.Error(), hex.EncodeToString(txHash[:]))
	})

	t.Run("returns error at first malformed log", func(t *testing.T) {
		goodTxHash := evmtypes.Hash(test.RandomBytes(32))
		badTxHash := evmtypes.Hash(test.RandomBytes(32))
		logs := []*evmtypes.Log{
			{TxHash: goodTxHash, BlockNumber: big.NewInt(100), Data: successLogData()},
			{TxHash: badTxHash, BlockNumber: big.NewInt(101), Data: []byte{}}, // Malformed
		}

		_, err := buildLogDetails(logs)

		require.Error(t, err)
		require.Contains(t, err.Error(), "failed to parse report result for tx")
		require.Contains(t, err.Error(), hex.EncodeToString(badTxHash[:]))
	})

	t.Run("parses multiple logs with mixed results", func(t *testing.T) {
		logs := []*evmtypes.Log{
			{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(100), Data: successLogData()},
			{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(101), Data: failedLogData()},
			{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(102), Data: successLogData()},
		}

		details, err := buildLogDetails(logs)

		require.NoError(t, err)
		require.Len(t, details, 3)
		require.True(t, details[0].IsSuccess)
		require.False(t, details[1].IsSuccess)
		require.True(t, details[2].IsSuccess)
	})

	t.Run("handles empty logs slice", func(t *testing.T) {
		details, err := buildLogDetails([]*evmtypes.Log{})
		require.NoError(t, err)
		require.Empty(t, details)
	})
}

func TestLogDetails_String(t *testing.T) {
	t.Parallel()

	t.Run("single logDetails formats correctly", func(t *testing.T) {
		txHash := evmtypes.Hash(test.RandomBytes(32))
		d := logDetails{
			TxHash:      txHash,
			BlockNumber: big.NewInt(100),
			IsSuccess:   true,
		}

		str := d.String()

		require.Contains(t, str, hex.EncodeToString(txHash[:]))
		require.Contains(t, str, "block=100")
		require.Contains(t, str, "result=success")
	})

	t.Run("failed log shows result=failed", func(t *testing.T) {
		d := logDetails{
			TxHash:      evmtypes.Hash(test.RandomBytes(32)),
			BlockNumber: big.NewInt(200),
			IsSuccess:   false,
		}

		require.Contains(t, d.String(), "result=failed")
	})
}

func TestLogDetailsList_String(t *testing.T) {
	t.Parallel()

	t.Run("formats multiple logs", func(t *testing.T) {
		details := logDetailsList{
			{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(100), IsSuccess: true},
			{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(101), IsSuccess: false},
		}

		str := details.String()

		require.Contains(t, str, "result=success")
		require.Contains(t, str, "result=failed")
		require.Contains(t, str, "block=100")
		require.Contains(t, str, "block=101")
	})

	t.Run("empty list returns []", func(t *testing.T) {
		details := logDetailsList{}
		require.Equal(t, "[]", details.String())
	})
}

func TestTxHashRetriever_GetSuccessfulTransmissionHash(t *testing.T) {
	t.Parallel()

	t.Run("returns hash when single successful log exists", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		mockForwarderClient := mocks.NewCREForwarderClient(t)

		transmissionID := contracts.TransmissionID{
			Receiver:            common.HexToAddress("0x1234"),
			WorkflowExecutionID: [32]byte{1, 2, 3},
			ReportID:            [2]byte{0x00, 0x01},
		}

		txHash := evmtypes.Hash(test.RandomBytes(32))
		logs := []*evmtypes.Log{{
			TxHash:      txHash,
			BlockNumber: big.NewInt(100),
			Data:        successLogData(),
		}}

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, transmissionID.Receiver, transmissionID.WorkflowExecutionID, transmissionID.ReportID).
			Return(logs, nil)

		retriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		result, err := retriever.GetSuccessfulTransmissionHash(ctx)

		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, txHash, *result)
	})

	t.Run("returns first successful hash when multiple logs exist", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		mockForwarderClient := mocks.NewCREForwarderClient(t)

		transmissionID := contracts.TransmissionID{
			Receiver:            common.HexToAddress("0x1234"),
			WorkflowExecutionID: [32]byte{1, 2, 3},
			ReportID:            [2]byte{0x00, 0x01},
		}

		failedTxHash := evmtypes.Hash(test.RandomBytes(32))
		successTxHash := evmtypes.Hash(test.RandomBytes(32))
		logs := []*evmtypes.Log{
			{TxHash: failedTxHash, BlockNumber: big.NewInt(100), Data: failedLogData()},
			{TxHash: successTxHash, BlockNumber: big.NewInt(101), Data: successLogData()},
		}

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(logs, nil)

		retriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		result, err := retriever.GetSuccessfulTransmissionHash(ctx)

		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, successTxHash, *result)
	})

	t.Run("returns error when all logs are failed", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		mockForwarderClient := mocks.NewCREForwarderClient(t)

		transmissionID := contracts.TransmissionID{
			Receiver:            common.HexToAddress("0x1234"),
			WorkflowExecutionID: [32]byte{1, 2, 3},
			ReportID:            [2]byte{0x00, 0x01},
		}

		logs := []*evmtypes.Log{
			{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(100), Data: failedLogData()},
			{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(101), Data: failedLogData()},
		}

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(logs, nil)

		retriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		_, err := retriever.GetSuccessfulTransmissionHash(ctx)

		require.Error(t, err)
		require.Contains(t, err.Error(), "no successful transmission found")
		require.Contains(t, err.Error(), "Found 2 transactions (all failed)")
	})

	t.Run("returns error when log data is malformed", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		mockForwarderClient := mocks.NewCREForwarderClient(t)

		transmissionID := contracts.TransmissionID{
			Receiver:            common.HexToAddress("0x1234"),
			WorkflowExecutionID: [32]byte{1, 2, 3},
			ReportID:            [2]byte{0x00, 0x01},
		}

		logs := []*evmtypes.Log{{
			TxHash:      evmtypes.Hash(test.RandomBytes(32)),
			BlockNumber: big.NewInt(100),
			Data:        []byte{0x01}, // Too short
		}}

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(logs, nil)

		retriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		_, err := retriever.GetSuccessfulTransmissionHash(ctx)

		require.Error(t, err)
		require.Contains(t, err.Error(), "malformed log data")
	})
}

func TestTxHashRetriever_GetFailedTransmissionHash(t *testing.T) {
	t.Parallel()

	t.Run("returns hash when single failed log exists", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		mockForwarderClient := mocks.NewCREForwarderClient(t)

		transmissionID := contracts.TransmissionID{
			Receiver:            common.HexToAddress("0x1234"),
			WorkflowExecutionID: [32]byte{1, 2, 3},
			ReportID:            [2]byte{0x00, 0x01},
		}

		txHash := evmtypes.Hash(test.RandomBytes(32))
		logs := []*evmtypes.Log{{
			TxHash:      txHash,
			BlockNumber: big.NewInt(100),
			Data:        failedLogData(),
		}}

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, transmissionID.Receiver, transmissionID.WorkflowExecutionID, transmissionID.ReportID).
			Return(logs, nil)

		retriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		result, err := retriever.GetFailedTransmissionHash(ctx)

		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, txHash, *result)
	})

	t.Run("returns earliest hash by block number when multiple failed logs exist", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		mockForwarderClient := mocks.NewCREForwarderClient(t)

		transmissionID := contracts.TransmissionID{
			Receiver:            common.HexToAddress("0x1234"),
			WorkflowExecutionID: [32]byte{1, 2, 3},
			ReportID:            [2]byte{0x00, 0x01},
		}

		earliestTxHash := evmtypes.Hash(test.RandomBytes(32))
		laterTxHash := evmtypes.Hash(test.RandomBytes(32))
		logs := []*evmtypes.Log{
			{TxHash: laterTxHash, BlockNumber: big.NewInt(200), Data: failedLogData()},
			{TxHash: earliestTxHash, BlockNumber: big.NewInt(100), Data: failedLogData()},
		}

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(logs, nil)

		retriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		result, err := retriever.GetFailedTransmissionHash(ctx)

		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, earliestTxHash, *result)
	})

	t.Run("returns error when any log is successful", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		mockForwarderClient := mocks.NewCREForwarderClient(t)

		transmissionID := contracts.TransmissionID{
			Receiver:            common.HexToAddress("0x1234"),
			WorkflowExecutionID: [32]byte{1, 2, 3},
			ReportID:            [2]byte{0x00, 0x01},
		}

		logs := []*evmtypes.Log{
			{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(100), Data: failedLogData()},
			{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(101), Data: successLogData()},
		}

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(logs, nil)

		retriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		_, err := retriever.GetFailedTransmissionHash(ctx)

		require.Error(t, err)
		require.ErrorIs(t, err, ErrUnexpectedSuccessfulTransmission)
	})

	t.Run("returns error when log data is malformed", func(t *testing.T) {
		ctx := t.Context()
		testLogger := logger.Test(t)
		mockForwarderClient := mocks.NewCREForwarderClient(t)

		transmissionID := contracts.TransmissionID{
			Receiver:            common.HexToAddress("0x1234"),
			WorkflowExecutionID: [32]byte{1, 2, 3},
			ReportID:            [2]byte{0x00, 0x01},
		}

		logs := []*evmtypes.Log{{
			TxHash:      evmtypes.Hash(test.RandomBytes(32)),
			BlockNumber: big.NewInt(100),
			Data:        []byte{}, // Empty, malformed
		}}

		mockForwarderClient.EXPECT().
			GetReportProcessedEvents(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			Return(logs, nil)

		retriever := newTestTxHashRetriever(t, mockForwarderClient, testLogger, transmissionID)
		_, err := retriever.GetFailedTransmissionHash(ctx)

		require.Error(t, err)
		require.Contains(t, err.Error(), "malformed log data")
	})
}

func expectLatestHeader(evmService *mocks2.EVMService) {
	evmService.EXPECT().
		HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: big.NewInt(rpc.LatestBlockNumber.Int64())}).
		Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: big.NewInt(1000)}}, nil).
		Maybe()
}

func newTestTxHashRetriever(t *testing.T, forwarderClient contracts.CREForwarderClient, lggr logger.Logger, transmissionID contracts.TransmissionID) TxHashRetriever {
	t.Helper()
	evmService := mocks2.NewEVMService(t)
	expectLatestHeader(evmService)
	retriever, err := NewTxHashRetriever(t.Context(), evmService, forwarderClient, lggr, transmissionID, time.Time{}, DefaultLookbackBlocks, 0)
	require.NoError(t, err)
	return retriever
}

func TestAnchoredLookbackBlocks(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)

	tests := []struct {
		name               string
		executionTimestamp time.Time
		minBlockTime       time.Duration
		want               int64
	}{
		{"skew margin only", now, 2 * time.Second, 5},
		{"rounds up partial block", now.Add(-time.Second), 2 * time.Second, 6},
		{"slow chain", now.Add(-50 * time.Second), 12 * time.Second, 5},
		{"node clock far behind execution timestamp", now.Add(30 * time.Second), 12 * time.Second, 0},
		{"capped at max request timeout", now.Add(-time.Hour), 250 * time.Millisecond, 960},
		{"zero minBlockTime", now, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, anchoredLookbackBlocks(now, tc.executionTimestamp, tc.minBlockTime))
		})
	}
}

func TestGetAnchoredFromBlock(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                    string
		forwarderLookbackBlocks int64
		minBlockTime            time.Duration
		executionTimestamp      time.Time
		latest                  int64
		want                    int64
	}{
		{"static forwarderLookbackBlocks when minBlockTime unset", 10, 0, time.Now(), 100, 90},
		{"static forwarderLookbackBlocks when execution timestamp is zero", 10, 12 * time.Second, time.Time{}, 100, 90},
		{"derived from execution timestamp when minBlockTime set", 10, 12 * time.Second, time.Now().Add(-55 * time.Second), 1000, 994},
		{"floored at genesis", 10, 0, time.Now(), 5, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			evmService := mocks2.NewEVMService(t)
			evmService.EXPECT().
				HeaderByNumber(mock.Anything, evmtypes.HeaderByNumberRequest{Number: big.NewInt(rpc.LatestBlockNumber.Int64())}).
				Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: big.NewInt(tc.latest)}}, nil).
				Once()

			fromBlock, err := (&TxHashRetriever{lggr: logger.Test(t), evmService: evmService}).getAnchoredFromBlock(t.Context(), tc.executionTimestamp, tc.forwarderLookbackBlocks, tc.minBlockTime)
			require.NoError(t, err)
			require.Equal(t, big.NewInt(tc.want), fromBlock)
		})
	}

	t.Run("errors when latest header is nil", func(t *testing.T) {
		t.Parallel()
		evmService := mocks2.NewEVMService(t)
		evmService.EXPECT().
			HeaderByNumber(mock.Anything, mock.Anything).
			Return(&evmtypes.HeaderByNumberReply{}, nil).
			Once()

		_, err := (&TxHashRetriever{lggr: logger.Test(t), evmService: evmService}).getAnchoredFromBlock(t.Context(), time.Now(), 10, 0)
		require.ErrorContains(t, err, "header is nil")
	})
}

func TestTxHashRetriever_UsesAnchoredFromBlock(t *testing.T) {
	t.Parallel()
	transmissionID := contracts.TransmissionID{
		Receiver:            common.HexToAddress("0x1234"),
		WorkflowExecutionID: [32]byte{1, 2, 3},
		ReportID:            [2]byte{0x00, 0x01},
	}
	evmService := mocks2.NewEVMService(t)
	evmService.EXPECT().
		HeaderByNumber(mock.Anything, mock.Anything).
		Return(&evmtypes.HeaderByNumberReply{Header: &evmtypes.Header{Number: big.NewInt(1000)}}, nil).
		Once()
	mockForwarderClient := mocks.NewCREForwarderClient(t)
	mockForwarderClient.EXPECT().
		GetReportProcessedEvents(mock.Anything, big.NewInt(990), transmissionID.Receiver, transmissionID.WorkflowExecutionID, transmissionID.ReportID).
		Return([]*evmtypes.Log{{TxHash: evmtypes.Hash(test.RandomBytes(32)), BlockNumber: big.NewInt(995), Data: successLogData()}}, nil).
		Twice()

	retriever, err := NewTxHashRetriever(t.Context(), evmService, mockForwarderClient, logger.Test(t), transmissionID, time.Now(), 10, 0)
	require.NoError(t, err)
	for range 2 {
		_, err = retriever.GetSuccessfulTransmissionHash(t.Context())
		require.NoError(t, err)
	}
}
