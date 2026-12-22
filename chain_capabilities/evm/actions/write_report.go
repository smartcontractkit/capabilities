package actions

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/chain-capabilities/evm"
	commoncfg "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	eventspb "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	evmtypes "github.com/smartcontractkit/chainlink-common/pkg/types/chains/evm"
	"github.com/smartcontractkit/chainlink-protos/cre/go/values/pb"

	capcommon "github.com/smartcontractkit/capabilities/chain_capabilities/common"
	"github.com/smartcontractkit/capabilities/chain_capabilities/common/gasmeter"
	ts "github.com/smartcontractkit/capabilities/chain_capabilities/common/transmission_schedule"
	"github.com/smartcontractkit/capabilities/chain_capabilities/common/txevents"

	"github.com/smartcontractkit/capabilities/chain_capabilities/evm/internal/contracts"
	"github.com/smartcontractkit/capabilities/chain_capabilities/evm/metering"
	"github.com/smartcontractkit/capabilities/chain_capabilities/evm/monitoring"
)

const UnknownIssueExecutingReceiverContractMessage = "receiver contract execution failure"

const microsecondsPerSecond = uint64(time.Second / time.Microsecond)

// ErrUnexpectedSuccessfulTransmission indicates we expected a failed transmission but found a successful one
var ErrUnexpectedSuccessfulTransmission = errors.New("unexpected successful transmission")

type WriteReport struct {
	types.EVMService
	forwarderClient      contracts.CREForwarderClient
	ReceiverGasMinimum   uint64
	forwarderGasOverhead uint64
	disableGasLimitCheck bool
	chainSelector        uint64

	forwarderLookbackBlocks int64
	minBlockTime            time.Duration

	lggr              logger.SugaredLogger
	beholderProcessor beholder.ProtoProcessor
	messageBuilder    *monitoring.MessageBuilder

	txGasLimit                      limits.BoundLimiter[uint64]
	reportSizeLimit                 limits.BoundLimiter[commoncfg.Size]
	writeReportL1FeeActive          limits.RangeLimiter[commoncfg.Timestamp]
	writeReportBlockTimestampActive limits.RangeLimiter[commoncfg.Timestamp]
	transmissionScheduler           ts.TransmissionScheduler
	executionTimestamp              time.Time

	gasMeter *gasmeter.Meter

	// txReporter emits ChainTransactionObserved for the transaction this write bills.
	// Nil when transaction events are disabled.
	txReporter *txevents.Reporter
}

func (e *EVM) WriteReport(ctx context.Context, metadata capabilities.RequestMetadata, input *evm.WriteReportRequest) (*capabilities.ResponseAndMetadata[*evm.WriteReportReply], caperrors.Error) {
	ctx = metadata.ContextWithCRE(ctx)
	telemetryContext := monitoring.TelemetryContext{TsStart: time.Now().UnixMilli(), RequestMetadata: metadata}
	monitoring.EmitInitiated(ctx, e.lggr, e.beholderProcessor, e.messageBuilder.BuildWriteReportInitiated(telemetryContext, input))
	if err := e.validateInputsAndReportMetadata(metadata, input); err != nil {
		capError := caperrors.NewPublicUserError(err, caperrors.InvalidArgument)
		monitoring.LogAndEmitError(ctx, e.lggr, e.beholderProcessor, e.messageBuilder.BuildWriteReportError(telemetryContext, input, "Failed to WriteReport, user error due to invalid request", capError))
		return nil, capError
	}

	report, billingMetadata, err := e.executeWriteReport(ctx, input, metadata, telemetryContext)
	if err != nil {
		isUserError := e.isUserErrorWriteReport(err)
		capError := capcommon.GetError(err, isUserError)
		monitoring.LogAndEmitError(ctx, e.lggr, e.beholderProcessor,
			e.messageBuilder.BuildWriteReportError(telemetryContext, input, "Failed to WriteReport while checking if the report exists or trying to publish on chain", capError))
		return nil, capError
	}

	monitoring.LogAndEmitSuccess(ctx, "Successfully executed WriteReport", e.lggr, e.beholderProcessor, e.messageBuilder.BuildWriteReportSuccess(telemetryContext, input))
	responseAndMetadata := capabilities.ResponseAndMetadata[*evm.WriteReportReply]{
		Response:         report,
		ResponseMetadata: billingMetadata,
	}
	return &responseAndMetadata, nil
}

func (e *EVM) executeWriteReport(ctx context.Context, request *evm.WriteReportRequest, metadata capabilities.RequestMetadata, telemetryContext monitoring.TelemetryContext) (*evm.WriteReportReply, capabilities.ResponseMetadata, error) {
	lggr := e.messageBuilder.RequestLggr(e.lggr, telemetryContext)
	wr := &WriteReport{
		EVMService:           e.EVMService,
		forwarderClient:      e.forwarderClient,
		ReceiverGasMinimum:   e.ReceiverGasMinimum,
		forwarderGasOverhead: e.forwarderGasOverhead,
		disableGasLimitCheck: e.disableGasLimitCheck,
		chainSelector:        e.chainSelector,

		forwarderLookbackBlocks: e.forwarderLookbackBlocks,
		minBlockTime:            e.minBlockTime,

		lggr:              lggr,
		beholderProcessor: e.beholderProcessor,
		messageBuilder:    e.messageBuilder,

		txGasLimit:                      e.txGasLimit,
		reportSizeLimit:                 e.reportSizeLimit,
		writeReportL1FeeActive:          e.writeReportL1FeeActive,
		writeReportBlockTimestampActive: e.writeReportBlockTimestampActive,
		transmissionScheduler:           e.transmissionScheduler,
		executionTimestamp:              metadata.ExecutionTimestamp,
		gasMeter:                        e.gasMeter,
		txReporter:                      txevents.NewReporter(e.txEvents, e.chainSelector, metadata, lggr),
	}

	return wr.executeWriteReport(ctx, request, metadata, telemetryContext)
}

func (e *WriteReport) executeWriteReport(ctx context.Context, request *evm.WriteReportRequest, metadata capabilities.RequestMetadata, telemetryContext monitoring.TelemetryContext) (*evm.WriteReportReply, capabilities.ResponseMetadata, error) {
	transmissionID, err := getTransmissionID(metadata.WorkflowExecutionID, request)
	if err != nil {
		return nil, capabilities.ResponseMetadata{}, err
	}
	e.lggr = e.lggr.With(transmissionID.LogAttrs()...)

	ctx = contexts.WithChainSelector(ctx, e.chainSelector)
	if request.GasConfig == nil || request.GasConfig.GasLimit == 0 {
		request.GasConfig = &evm.GasConfig{}
		request.GasConfig.GasLimit, err = e.txGasLimit.Limit(ctx)
		if err != nil {
			return nil, capabilities.ResponseMetadata{}, err
		}
	} else {
		err = e.txGasLimit.Check(ctx, request.GasConfig.GasLimit)
		if err != nil {
			return nil, capabilities.ResponseMetadata{}, fmt.Errorf("%s gas limit exceeds configured limit (gasLimit=%d): %w", capcommon.UserError, request.GasConfig.GasLimit, err)
		}
	}

	queuePosition := e.getQueuePosition(transmissionID)
	e.lggr = e.lggr.With("queuePosition", queuePosition)
	txHashRetriever, err := NewTxHashRetriever(ctx, e.EVMService, e.forwarderClient, e.lggr, transmissionID, e.executionTimestamp, e.forwarderLookbackBlocks, e.minBlockTime)
	if err != nil {
		return nil, capabilities.ResponseMetadata{}, err
	}
	transmissionInfo, err := e.pollTransmissionInfo(ctx, request, telemetryContext, transmissionID, queuePosition, txHashRetriever)
	if err != nil {
		return nil, capabilities.ResponseMetadata{}, fmt.Errorf("failed to get transmission info: %w", err)
	}

	e.lggr.Infow("Checking transmission status", transmissionInfo.LogAttrs()...)
	switch transmissionInfo.State {
	case contracts.TransmissionStateNotAttempted:
		e.lggr.Infow("Transmission not attempted - attempting to push to txmgr")
	case contracts.TransmissionStateSucceeded:
		txHash, err := txHashRetriever.GetSuccessfulTransmissionHash(ctx)
		if err != nil {
			e.lggr.Errorw("Returning without a transmission attempt - prior transmission succeeded, but failed to retrieve its tx hash", "error", err.Error())
			return nil, capabilities.ResponseMetadata{}, err
		}

		e.lggr.Infow("Returning without a transmission attempt - prior transmission succeeded", "txHash", common.Bytes2Hex(txHash[:]))
		reply, err := e.buildSuccessReply(ctx, *txHash)
		if err != nil {
			return nil, capabilities.ResponseMetadata{}, err
		}
		return reply, e.meteringFromReply(ctx, metadata, reply, transmissionOutcomeFromState(contracts.TransmissionStateSucceeded)), nil
	case contracts.TransmissionStateInvalidReceiver:
		txHash, err := txHashRetriever.GetFailedTransmissionHash(ctx)
		if err != nil {
			if errors.Is(err, ErrUnexpectedSuccessfulTransmission) {
				monitoring.LogAndEmitError(ctx, e.lggr, e.beholderProcessor, e.messageBuilder.BuildWriteReportInvalidTransmissionState(telemetryContext, request, transmissionInfo, "WriteReport unexpected successful transmission", err.Error()))
			} else {
				e.lggr.Errorw("Returning without a transmission attempt - prior transmission marked receiver invalid, but failed to retrieve its tx hash")
			}
			return nil, capabilities.ResponseMetadata{}, err
		}

		e.lggr.Infow("Returning without a transmission attempt - prior transmission marked receiver invalid", "txHash", common.Bytes2Hex(txHash[:]))
		reply, err := e.buildRevertReplyFromTx(ctx, *txHash, transmissionInfo, transmissionID)
		if err != nil {
			// Surface the known revert reason so the user learns their receiver is invalid even
			// though the receipt/fee lookup failed (e.g. flaky RPC), as a user error.
			return nil, capabilities.ResponseMetadata{}, revertReplyBuildError(transmissionInfo, transmissionID, err)
		}
		return reply, e.meteringFromReply(ctx, metadata, reply, transmissionOutcomeFromState(transmissionInfo.State)), nil
	case contracts.TransmissionStateFailed:
		decision, err := e.assessFailedTransmission(ctx, request, transmissionInfo, txHashRetriever, telemetryContext)
		if err != nil {
			return nil, capabilities.ResponseMetadata{}, err
		}
		if !decision.retry {
			e.lggr.Infow("Returning without a transmission attempt - prior transmission failed with sufficient gas",
				"requestedGasLimit", request.GasConfig.GetGasLimit(),
				"priorTxGasLimit", decision.priorTxGas,
				"transmissionReceiverGasBudget", transmissionInfo.GasLimit,
			)
			reply, err := e.buildRevertReplyFromTx(ctx, decision.priorTxHash, transmissionInfo, transmissionID)
			if err != nil {
				// The receiver reverted despite sufficient gas (user contract fault); surface the
				// reason even if the receipt/fee lookup failed, as a user error.
				return nil, capabilities.ResponseMetadata{}, revertReplyBuildError(transmissionInfo, transmissionID, err)
			}
			return reply, e.meteringFromReply(ctx, metadata, reply, transmissionOutcomeFromState(transmissionInfo.State)), nil
		}
		monitoring.LogAndEmitSuccess(ctx, "Retrying a failed transmission after prior attempt had insufficient receiver gas", e.lggr, e.beholderProcessor,
			e.messageBuilder.BuildWriteReportInsufficientGasRetry(telemetryContext, request, request.GasConfig.GetGasLimit(), transmissionInfo.GasLimit, queuePosition))
	default:
		errorMsg := getInvalidStateErrorMessage(transmissionInfo.State)
		monitoring.LogAndEmitError(ctx, e.lggr, e.beholderProcessor, e.messageBuilder.BuildWriteReportInvalidTransmissionState(telemetryContext, request, transmissionInfo, "WriteReport invalid transmission state", errorMsg))
		return nil, capabilities.ResponseMetadata{}, errors.New(errorMsg)
	}

	err = e.reportSizeLimit.Check(ctx, commoncfg.SizeOf(request.Report.RawReport))
	if err != nil {
		return nil, capabilities.ResponseMetadata{}, fmt.Errorf("%s report size exceeds limit: %w", capcommon.UserError, err)
	}

	e.lggr.Debugw("Submitting transaction")
	transactionResult, err := e.forwarderClient.InvokeOnReport(ctx, transmissionID.Receiver, request.Report, request.GasConfig)
	if err != nil {
		e.lggr.Errorw("Transaction failed", "error", err.Error())
		return nil, capabilities.ResponseMetadata{}, err
	}

	newTransmissionInfo, err := capcommon.WithPollingRetry(ctx, e.lggr, func(ctx context.Context) (contracts.TransmissionInfo, error) {
		readTransmissionInfo, readTransmissionErr := e.forwarderClient.GetTransmissionInfo(ctx, transmissionID)
		if readTransmissionErr != nil {
			return contracts.TransmissionInfo{}, readTransmissionErr
		}
		if readTransmissionInfo.State != contracts.TransmissionStateNotAttempted {
			return readTransmissionInfo, nil
		}
		return contracts.TransmissionInfo{}, errors.New("transaction successfully executed but not yet seeing the transmission info updated, retrying getting transmission info")
	})

	if err != nil {
		return nil, capabilities.ResponseMetadata{}, fmt.Errorf("failed getting transmission info after node submitted the report on chain, %w", err)
	}

	e.lggr.Infow("Got final transmission status", newTransmissionInfo.LogAttrs()...)

	switch newTransmissionInfo.State {
	case contracts.TransmissionStateSucceeded:
		txHash, err := txHashRetriever.GetSuccessfulTransmissionHash(ctx)
		if err != nil {
			return nil, capabilities.ResponseMetadata{}, err
		}
		switch transactionResult.TxStatus {
		case evmtypes.TxReverted:
			// Report for this transaction has already been submitted and we sent a duplicate tx onchain which is fine, but wastes ethereum gas
			monitoring.LogAndEmitSuccess(ctx, "Made a new transmission attempt - transmission succeeded, but it reverted due to being a duplicate", e.lggr, e.beholderProcessor, e.messageBuilder.BuildWriteReportDuplicateTx(telemetryContext, request, common.Bytes2Hex(transactionResult.TxHash[:]), common.Bytes2Hex((txHash)[:])))
		case evmtypes.TxFatal:
			e.lggr.Debugw("Made a new transmission attempt - transmission succeeded, but can't find the tx locally")
		case evmtypes.TxSuccess:
			// Expected happy path — nothing extra to log.
		}
		e.lggr.Infow("Made a new transmission attempt - transmission succeeded", "txIdempotencyKey", transactionResult.TxIdempotencyKey, "txHash", common.Bytes2Hex((txHash)[:]))
		reply, err := e.buildSuccessReply(ctx, *txHash)
		if err != nil {
			return nil, capabilities.ResponseMetadata{}, err
		}
		return reply, e.meteringFromReply(ctx, metadata, reply, transmissionOutcomeFromState(newTransmissionInfo.State)), nil
	case contracts.TransmissionStateFailed, contracts.TransmissionStateInvalidReceiver:
		txHash := &transactionResult.TxHash
		// if this is a re-attempt find the original failed tx hash
		if queuePosition > 0 {
			originalTxHash, err := txHashRetriever.GetFailedTransmissionHash(ctx)
			if err != nil {
				if errors.Is(err, ErrUnexpectedSuccessfulTransmission) {
					monitoring.LogAndEmitError(ctx, e.lggr, e.beholderProcessor, e.messageBuilder.BuildWriteReportInvalidTransmissionState(telemetryContext, request, transmissionInfo, "WriteReport unexpected successful transmission", err.Error()))
				} else {
					e.lggr.Errorw("Made a new transmission attempt - transmission failed, unable to retrieve the first transmission tx hash", "error", err.Error(), "originalTxGasLimit", transmissionInfo.GasLimit, "transmissionState", newTransmissionInfo.State.String(), "txHash", common.Bytes2Hex(txHash[:]))
				}
				return nil, capabilities.ResponseMetadata{}, err
			}
			txHash = originalTxHash
		}
		e.lggr.Errorw("Made a new transmission attempt - transmission failed", "txHash", common.Bytes2Hex(txHash[:]), "transmissionState", newTransmissionInfo.State.String())

		reply, err := e.buildRevertReplyFromTx(ctx, *txHash, newTransmissionInfo, transmissionID)
		if err != nil {
			// Surface the known revert reason (invalid receiver / contract execution failure) so the
			// user learns the cause even if the receipt/fee lookup failed, as a user error.
			return nil, capabilities.ResponseMetadata{}, revertReplyBuildError(newTransmissionInfo, transmissionID, err)
		}
		return reply, e.meteringFromReply(ctx, metadata, reply, transmissionOutcomeFromState(newTransmissionInfo.State)), nil
	default:
		errorMsg := getInvalidStateErrorMessage(newTransmissionInfo.State)
		monitoring.LogAndEmitError(ctx, e.lggr, e.beholderProcessor, e.messageBuilder.BuildWriteReportInvalidTransmissionState(telemetryContext, request, newTransmissionInfo, fmt.Sprintf("WriteReport invalid transmission state with tx status: %d", transactionResult.TxStatus), errorMsg))
		return nil, capabilities.ResponseMetadata{}, errors.New(errorMsg)
	}
}

// getQueuePosition returns this node's position in the transmission queue, or -1 if not in DON or scheduler not configured
func (e *WriteReport) getQueuePosition(transmissionID contracts.TransmissionID) int {
	position := e.transmissionScheduler.GetQueuePosition(transmissionID.String())
	if position < 0 {
		e.lggr.Warnw("Node not found in DON, proceeding without scheduling")
	}
	return position
}

// pollTransmissionInfo returns final state of the transmission at this point of the transmission schedule, taking into account previous nodes in the queue.
func (e *WriteReport) pollTransmissionInfo(
	ctx context.Context,
	request *evm.WriteReportRequest,
	telemetryContext monitoring.TelemetryContext,
	transmissionID contracts.TransmissionID,
	queuePosition int,
	txHashRetriever TxHashRetriever,
) (lastValidInfo contracts.TransmissionInfo, err error) {
	if queuePosition <= 0 {
		transmissionInfo, err := capcommon.WithQuickRetry(ctx, e.lggr, func(ctx context.Context) (contracts.TransmissionInfo, error) {
			return e.forwarderClient.GetTransmissionInfo(ctx, transmissionID)
		})
		if err != nil {
			return contracts.TransmissionInfo{}, err
		}
		// If we're first in queue (or unscheduled), proceed with the current state.
		// This supports pre-existing transmissions without blocking.
		return transmissionInfo, nil
	}

	delay := time.Duration(queuePosition) * e.transmissionScheduler.DeltaStage
	e.lggr.Infow("Polling until slot or state change", "delay", delay, "deltaStage", e.transmissionScheduler.DeltaStage)

	// setup timer so that we can poll until delta stage and alert if this early returned to have some metric for delta stage tweaks
	attempt := 0
	stageTimer := time.NewTimer(delay)
	deltaStagePassed := false
	hadSuccessfulPoll := false
	defer func() {
		stageTimer.Stop()
		if ctx.Err() != nil {
			e.lggr.Infow("Timed out before a valid transmission state was found")
		}

		if !deltaStagePassed && hadSuccessfulPoll {
			monitoring.LogAndEmitSuccess(
				ctx,
				"Transmission found before delta stage has passed",
				e.lggr,
				e.beholderProcessor,
				e.messageBuilder.BuildWriteReportSuccessfulEarlyReturn(telemetryContext),
			)
		}
	}()

	for {
		if info, err := e.forwarderClient.GetTransmissionInfo(ctx, transmissionID); err != nil {
			e.lggr.Debugw("GetTransmissionInfo failed during polling", "error", err, "attempt", attempt)
		} else {
			hadSuccessfulPoll = true
			lastValidInfo = info
			switch lastValidInfo.State {
			case contracts.TransmissionStateSucceeded, contracts.TransmissionStateInvalidReceiver:
				return lastValidInfo, nil
			case contracts.TransmissionStateFailed:
				priorTxHash, count, err := txHashRetriever.GetFailedTransmissionHashWithCount(ctx)
				if err != nil {
					e.lggr.Debugw("Failed to get tx hash and attempt count during polling", "error", err)
				} else if count >= queuePosition {
					e.lggr.Infow("Stopping poll - all prior nodes in queue finished their transmission attempts",
						"queuePosition", queuePosition,
						"failedAttemptCount", count,
					)
					return lastValidInfo, nil
				} else if e.priorAttemptHadSufficientGas(ctx, request, *priorTxHash) {
					// A retry would not deliver more gas than the failed attempt had, so none of the
					// previous nodes will resend this transmission and we can stop polling early.
					// The authoritative decision is made after polling (see assessFailedTransmission).
					return lastValidInfo, nil
				}
			case contracts.TransmissionStateNotAttempted:
			default:
				monitoring.LogAndEmitError(
					ctx,
					e.lggr,
					e.beholderProcessor,
					e.messageBuilder.BuildWriteReportInvalidTransmissionState(
						telemetryContext,
						request,
						lastValidInfo,
						"Unexpected transmission state; continuing to poll",
						getInvalidStateErrorMessage(lastValidInfo.State),
					),
				)
			}
		}

		// up to 3.2s wait
		wait := min((100*time.Millisecond)<<min(attempt, 5), 2*time.Second)
		attempt++

		select {
		case <-ctx.Done():
			hadSuccessfulPoll = false
			return contracts.TransmissionInfo{}, fmt.Errorf("timed out waiting for transmission info")
		case <-stageTimer.C:
			deltaStagePassed = true
			// if it's not attempted, check one last time to avoid a 2s gap where the previous node might've gotten a tx through
			if lastValidInfo.State == contracts.TransmissionStateNotAttempted {
				if finalInfo, finalErr := e.forwarderClient.GetTransmissionInfo(ctx, transmissionID); finalErr == nil {
					hadSuccessfulPoll = true
					lastValidInfo = finalInfo
				} else {
					e.lggr.Debugw("Final GetTransmissionInfo at delta stage boundary failed", "error", finalErr)
				}
			}

			if !hadSuccessfulPoll {
				e.lggr.Errorw("All GetTransmissionInfo polls failed during delta stage window, cannot determine transmission state")
				return contracts.TransmissionInfo{}, fmt.Errorf("all GetTransmissionInfo polls failed during delta stage window")
			}
			e.lggr.Infow("Delta Stage has passed returning transmission info", lastValidInfo.LogAttrs()...)
			return lastValidInfo, nil
		case <-time.After(wait):
		}
	}
}

func getInvalidStateErrorMessage(state contracts.TransmissionState) string {
	return fmt.Sprintf("unexpected transmission state: %v", state)
}

// failedTransmissionDecision is the outcome of assessing a failed transmission: either the
// failure is genuine (retry=false, priorTxHash identifies the failed attempt) or a retry can
// deliver more receiver gas than the failed attempt got (retry=true).
type failedTransmissionDecision struct {
	retry bool
	// priorTxHash is the failed attempt's tx hash, set when retry=false.
	priorTxHash evmtypes.Hash
	// priorTxGas is the failed attempt tx's onchain gas limit; 0 when it was not fetched
	// (gas limit check disabled, or the tx could not be read).
	priorTxGas uint64
}

// assessFailedTransmission decides whether a failed transmission should be retried.
//
// The verdict answers one question: would our resubmission deliver more receiver gas than
// the failed attempt got? A retry sends the identical report through the identical forwarder,
// and every honest node sends the same gas limit, so the answer reduces to comparing the prior
// tx's actual onchain gas limit (consensus data the previous submitter cannot misreport) with
// the request's gas limit. Retry only if the prior tx used less. Any inequality — lower or
// higher — is anomalous and emits a warn log plus a gas mismatch metric.
//
// If the prior tx's gas limit cannot be read, we retry: the resubmission carries at least the
// gas the failed attempt had, at the cost of a possibly redundant transaction. With
// disableGasLimitCheck (chains that don't honor a per-tx gas limit) the failed attempt is
// treated as having had sufficient gas and is never retried.
func (e *WriteReport) assessFailedTransmission(ctx context.Context, request *evm.WriteReportRequest, transmissionInfo contracts.TransmissionInfo, txHashRetriever TxHashRetriever, telemetryContext monitoring.TelemetryContext) (failedTransmissionDecision, error) {
	priorTxHash, err := txHashRetriever.GetFailedTransmissionHash(ctx)
	if err != nil {
		if errors.Is(err, ErrUnexpectedSuccessfulTransmission) {
			monitoring.LogAndEmitError(ctx, e.lggr, e.beholderProcessor, e.messageBuilder.BuildWriteReportInvalidTransmissionState(telemetryContext, request, transmissionInfo, "WriteReport unexpected successful transmission", err.Error()))
		} else {
			e.lggr.Errorw("Failed to retrieve the prior failed transmission's tx hash", "error", err.Error(), "transmissionReceiverGasBudget", transmissionInfo.GasLimit)
		}
		return failedTransmissionDecision{}, err
	}

	if e.disableGasLimitCheck {
		return failedTransmissionDecision{priorTxHash: *priorTxHash}, nil
	}

	priorTxGas, gasErr := e.fetchTxGasLimit(ctx, *priorTxHash)
	if gasErr != nil {
		e.lggr.Warnw("Failed to fetch the prior failed transmission tx's gas limit, retrying the transmission", "error", gasErr, "txHash", common.Bytes2Hex(priorTxHash[:]))
		return failedTransmissionDecision{retry: true, priorTxHash: *priorTxHash}, nil
	}

	requestedGasLimit := request.GasConfig.GetGasLimit()
	if priorTxGas != requestedGasLimit {
		e.warnGasMismatch(ctx, telemetryContext, request, *priorTxHash, requestedGasLimit, priorTxGas)
	}
	return failedTransmissionDecision{
		retry:       priorTxGas < requestedGasLimit,
		priorTxHash: *priorTxHash,
		priorTxGas:  priorTxGas,
	}, nil
}

// priorAttemptHadSufficientGas reports whether the failed prior tx was sent with at least the
// requested gas limit, i.e. a retry would not deliver more gas. Used only as the polling
// early-exit heuristic, so it makes a single read attempt and reports false on any failure.
// With the gas limit check disabled the prior attempt is assumed to have had enough gas.
func (e *WriteReport) priorAttemptHadSufficientGas(ctx context.Context, request *evm.WriteReportRequest, priorTxHash evmtypes.Hash) bool {
	if e.disableGasLimitCheck {
		return true
	}
	tx, err := e.GetTransactionByHash(ctx, evmtypes.GetTransactionByHashRequest{Hash: priorTxHash, IsExternal: false})
	if err != nil {
		e.lggr.Debugw("Failed to fetch the prior failed transmission tx during polling", "error", err, "txHash", common.Bytes2Hex(priorTxHash[:]))
		return false
	}
	return tx.Gas >= request.GasConfig.GetGasLimit()
}

// warnGasMismatch reports a prior tx whose onchain gas limit differs from the requested one.
func (e *WriteReport) warnGasMismatch(ctx context.Context, telemetryContext monitoring.TelemetryContext, request *evm.WriteReportRequest, txHash evmtypes.Hash, requestedGasLimit, actualTxGasLimit uint64) {
	e.lggr.Warnw("Gas mismatch: prior transmission tx gas limit does not match the requested gas limit",
		"txHash", common.Bytes2Hex(txHash[:]),
		"priorTxGasLimit", actualTxGasLimit,
		"requestedGasLimit", requestedGasLimit,
	)
	monitoring.EmitInitiated(ctx, e.lggr, e.beholderProcessor,
		e.messageBuilder.BuildWriteReportGasMismatch(telemetryContext, request, common.Bytes2Hex(txHash[:]), requestedGasLimit, actualTxGasLimit))
}

// fetchTxGasLimit reads a transaction's gas limit from chain.
func (e *WriteReport) fetchTxGasLimit(ctx context.Context, txHash evmtypes.Hash) (uint64, error) {
	tx, err := capcommon.WithQuickRetry(ctx, e.lggr, func(ctx context.Context) (*evmtypes.Transaction, error) {
		return e.GetTransactionByHash(ctx, evmtypes.GetTransactionByHashRequest{
			Hash:       txHash,
			IsExternal: false, // gas limit is needed for the retry decision, not user output
		})
	})
	if err != nil {
		return 0, err
	}
	return tx.Gas, nil
}

func getTransmissionID(workflowExecutionID string, request *evm.WriteReportRequest) (contracts.TransmissionID, error) {
	rawExecutionID, reportID, err := capcommon.ParseTransmissionComponents(workflowExecutionID, request.Report.RawReport)
	if err != nil {
		return contracts.TransmissionID{}, err
	}

	return contracts.TransmissionID{
		Receiver:            common.BytesToAddress(request.Receiver),
		WorkflowExecutionID: rawExecutionID,
		ReportID:            reportID,
	}, nil
}

func (e *WriteReport) buildSuccessReply(ctx context.Context, txHash evmtypes.Hash) (*evm.WriteReportReply, error) {
	return e.replyFromReceipt(ctx, txHash, evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_SUCCESS, nil)
}

func (e *WriteReport) buildRevertReplyFromTx(ctx context.Context, txHash evmtypes.Hash, transmissionInfo contracts.TransmissionInfo, transmissionID contracts.TransmissionID) (*evm.WriteReportReply, error) {
	errorMessage := revertReason(transmissionInfo, transmissionID)
	return e.replyFromReceipt(ctx, txHash, evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_REVERTED, &errorMessage)
}

// revertReason returns the user-facing explanation for why a transmission reverted, derived from
// its state. It is reused both for the reply's ErrorMessage and to enrich the returned error when
// the reply cannot be built, so the user learns the cause (e.g. an invalid receiver contract) even
// if the receipt/fee lookup itself failed.
func revertReason(transmissionInfo contracts.TransmissionInfo, transmissionID contracts.TransmissionID) string {
	if transmissionInfo.State == contracts.TransmissionStateInvalidReceiver {
		return transmissionID.InvalidReceiverMessage()
	}
	return UnknownIssueExecutingReceiverContractMessage
}

// revertReplyBuildError is returned when a reverted transmission's reply could not be built. It
// frames the revert reason as the root cause of the failed write, and surfaces the secondary error
// hit while fetching more details (e.g. the receipt) so it is not lost. Classified as a user error.
func revertReplyBuildError(transmissionInfo contracts.TransmissionInfo, transmissionID contracts.TransmissionID, err error) error {
	return fmt.Errorf("%s %s: this is the root cause, but an additional error occurred while fetching more info: %w", capcommon.UserError, revertReason(transmissionInfo, transmissionID), err)
}

func (e *WriteReport) replyFromReceipt(ctx context.Context, txHash evmtypes.Hash, receiverStatus evm.ReceiverContractExecutionStatus, errorMessage *string) (*evm.WriteReportReply, error) {
	txReceipt, err := capcommon.WithQuickRetry(ctx, e.lggr, func(ctx context.Context) (*evmtypes.Receipt, error) {
		return e.GetTransactionReceipt(ctx, evmtypes.GeTransactionReceiptRequest{
			Hash:       txHash,
			IsExternal: false, // since we do not run consensus on the receipt itself, it's fine to skip additional versions for external receipts.
		})
	})
	if err != nil {
		// txHash is the final hash carried by this reply (set as reply.TxHash below), so it is safe
		// to surface here: it lets users locate the tx on-chain when the RPC is flaky, and lets us
		// filter logs per node by hash. Callers add the user-facing reason (e.g. invalid receiver).
		return nil, fmt.Errorf("failed to get transaction receipt for tx hash 0x%x: %w", txHash[:], err)
	}
	receiptGasInfo := evmtypes.ReceiptGasInfo{
		GasUsed:           txReceipt.GasUsed,
		EffectiveGasPrice: txReceipt.EffectiveGasPrice,
	}
	if e.includeL1FeeInReceiptFee(ctx) {
		receiptGasInfo.L1Fee = txReceipt.L1Fee
	} else {
		e.lggr.Debugw("WriteReport L1 fee feature flag is inactive; omitting L1 fee from transaction fee calculation")
	}

	transactionFee, err := capcommon.WithQuickRetry(ctx, e.lggr, func(ctx context.Context) (*evmtypes.TransactionFee, error) {
		return e.CalculateTransactionFee(ctx, receiptGasInfo)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to calculate transaction fee for tx hash 0x%x: %w", txHash[:], err)
	}
	message := errorMessage
	if receiverStatus == evm.ReceiverContractExecutionStatus_RECEIVER_CONTRACT_EXECUTION_STATUS_REVERTED && errorMessage == nil {
		message = new(UnknownIssueExecutingReceiverContractMessage)
	}

	txStatus := evm.TxStatus_TX_STATUS_SUCCESS
	if txReceipt.Status == 0 {
		txStatus = evm.TxStatus_TX_STATUS_REVERTED
	}

	blockTimestamp, err := e.maybeBlockTimestamp(ctx, txReceipt)
	if err != nil {
		return nil, fmt.Errorf("failed to get block timestamp for tx hash 0x%x: %w", txHash[:], err)
	}

	logAttrs := []any{
		"txHash", hex.EncodeToString(txHash[:]),
		"txStatus", txReceipt.Status,
		"transactionFeeWei", transactionFee.TransactionFee.String(),
		"receiverStatus", receiverStatus,
		"errorMessage", message,
	}
	if blockTimestamp != nil {
		logAttrs = append(logAttrs, "blockTimestamp", *blockTimestamp)
	}
	e.lggr.Infow("Successfully fetched tx receipt", logAttrs...)

	return &evm.WriteReportReply{
		TxHash:                          (txHash)[:],
		TxStatus:                        txStatus,
		TransactionFee:                  pb.NewBigIntFromInt(transactionFee.TransactionFee),
		ReceiverContractExecutionStatus: &receiverStatus,
		ErrorMessage:                    message,
		BlockTimestamp:                  blockTimestamp,
	}, nil
}

// maybeBlockTimestamp returns the tx's block timestamp in microseconds, or nil if the feature is
// inactive. Lookup failures are errors so a node never replies without the field.
func (e *WriteReport) maybeBlockTimestamp(ctx context.Context, txReceipt *evmtypes.Receipt) (*uint64, error) {
	if !e.includeBlockTimestampInReply(ctx) {
		e.lggr.Debugw("WriteReport block timestamp feature flag is inactive; omitting block_timestamp from reply")
		return nil, nil
	}

	if txReceipt.BlockNumber == nil || txReceipt.BlockNumber.Sign() <= 0 {
		return nil, fmt.Errorf("receipt has no valid block number: %v", txReceipt.BlockNumber)
	}

	header, err := capcommon.WithQuickRetry(ctx, e.lggr, func(ctx context.Context) (*evmtypes.Header, error) {
		reply, err := e.HeaderByNumber(ctx, evmtypes.HeaderByNumberRequest{Number: txReceipt.BlockNumber})
		if err != nil {
			return nil, err
		}
		if reply == nil || reply.Header == nil {
			return nil, errors.New("empty header returned")
		}
		// The header is fetched by number, so a different hash means it is another block at this
		// height (RPC lag or reorg); retry rather than return that block's timestamp.
		if reply.Header.Hash != (evmtypes.Hash{}) && txReceipt.BlockHash != (evmtypes.Hash{}) && reply.Header.Hash != txReceipt.BlockHash {
			return nil, fmt.Errorf("header hash 0x%x does not match receipt block hash 0x%x", reply.Header.Hash[:], txReceipt.BlockHash[:])
		}
		return reply.Header, nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get block header %s: %w", txReceipt.BlockNumber.String(), err)
	}
	if header.Timestamp == 0 || header.Timestamp > math.MaxUint64/microsecondsPerSecond {
		return nil, fmt.Errorf("invalid timestamp %d in block header %s", header.Timestamp, txReceipt.BlockNumber.String())
	}
	return new(header.Timestamp * microsecondsPerSecond), nil
}

func (e *WriteReport) includeBlockTimestampInReply(ctx context.Context) bool {
	if e.writeReportBlockTimestampActive == nil {
		return false
	}
	if e.executionTimestamp.IsZero() {
		e.lggr.Errorw("ExecutionTimestamp is zero")
	}
	return e.writeReportBlockTimestampActive.Check(ctx, commoncfg.NewTimestamp(e.executionTimestamp)) == nil
}

// meteringFromReply returns billing metadata carrying the on-chain transaction fee contained
// in the reply, so that every node reports the gas spent on chain, regardless of which node
// transmitted. Deriving it from the reply guarantees the metered fee matches the reply's
// TransactionFee. An absent fee yields empty metadata.
func (e *WriteReport) meteringFromReply(ctx context.Context, metadata capabilities.RequestMetadata, reply *evm.WriteReportReply, outcome eventspb.TransmissionOutcome) capabilities.ResponseMetadata {
	feeInWei := pb.NewIntFromBigInt(reply.TransactionFee)
	if feeInWei == nil {
		e.lggr.Warnw("Transaction fee unavailable in reply; skipping metering", "txHash", hex.EncodeToString(reply.TxHash))
		return capabilities.ResponseMetadata{}
	}
	e.gasMeter.Emit(ctx, metadata, hex.EncodeToString(reply.TxHash), feeInWei)
	e.txReporter.Charged(ctx, hexutil.Encode(reply.TxHash), txStatusFromReply(reply.TxStatus), outcome)
	return metering.GetResponseMetadataWriteReport(feeInWei, e.chainSelector)
}

// transmissionOutcomeFromState maps the forwarder's transmission state to the event outcome.
func transmissionOutcomeFromState(state contracts.TransmissionState) eventspb.TransmissionOutcome {
	switch state {
	case contracts.TransmissionStateSucceeded:
		return eventspb.TransmissionOutcome_TRANSMISSION_OUTCOME_SUCCEEDED
	case contracts.TransmissionStateFailed:
		return eventspb.TransmissionOutcome_TRANSMISSION_OUTCOME_RECEIVER_REVERTED
	case contracts.TransmissionStateInvalidReceiver:
		return eventspb.TransmissionOutcome_TRANSMISSION_OUTCOME_INVALID_RECEIVER
	case contracts.TransmissionStateNotAttempted:
		return eventspb.TransmissionOutcome_TRANSMISSION_OUTCOME_NOT_ATTEMPTED
	default:
		return eventspb.TransmissionOutcome_TRANSMISSION_OUTCOME_UNSPECIFIED
	}
}

func txStatusFromReply(s evm.TxStatus) eventspb.TxStatus {
	switch s {
	case evm.TxStatus_TX_STATUS_SUCCESS:
		return eventspb.TxStatus_TX_STATUS_SUCCESS
	case evm.TxStatus_TX_STATUS_REVERTED:
		return eventspb.TxStatus_TX_STATUS_REVERTED
	default:
		return eventspb.TxStatus_TX_STATUS_UNSPECIFIED
	}
}

func (e *WriteReport) includeL1FeeInReceiptFee(ctx context.Context) bool {
	if e.writeReportL1FeeActive == nil {
		return false
	}
	if e.executionTimestamp.IsZero() {
		e.lggr.Errorw("ExecutionTimestamp is zero")
	}
	return e.writeReportL1FeeActive.Check(ctx, commoncfg.NewTimestamp(e.executionTimestamp)) == nil
}

func (e *EVM) validateInputsAndReportMetadata(requestMetadata capabilities.RequestMetadata, request *evm.WriteReportRequest) error {
	if request == nil {
		return errors.New("nil WriteReportRequest")
	}
	if request.Report == nil {
		return errors.New("nil SignedReport in WriteReportRequest")
	}
	if len(request.Receiver) != common.AddressLength {
		return fmt.Errorf("received address is not 20 bytes long. Address in HEX: %s", hex.EncodeToString(request.Receiver))
	}
	if len(request.Report.Sigs) == 0 {
		return fmt.Errorf("no signatures provided")
	}

	if err := capcommon.ValidateReportMetadata(requestMetadata, request.Report.RawReport); err != nil {
		return err
	}

	if request.GasConfig != nil && request.GasConfig.GasLimit != 0 && request.GasConfig.GasLimit < e.ReceiverGasMinimum+e.forwarderGasOverhead {
		return fmt.Errorf("gas limit is %d, which is lower than minimum gas limit of: %d, for unbounded gas leave the gas limit as nil or 0", request.GasConfig.GasLimit, e.ReceiverGasMinimum+e.forwarderGasOverhead)
	}

	return nil
}

func (e *EVM) isUserErrorWriteReport(err error) bool {
	return strings.HasPrefix(err.Error(), capcommon.UserError)
}

// Helper to retrieve TX Hash based on log event executed after processing a report.
const (
	DefaultLookbackBlocks = 100
	// anchoredLookbackClockSkew covers a cap node clock running behind the DON-agreed execution timestamp.
	anchoredLookbackClockSkew = 10 * time.Second
	// maxAnchoredLookbackAge is the maximum capability call request timeout; lookups after it have no caller waiting.
	maxAnchoredLookbackAge = 240 * time.Second

	failedToRetrieveTxHashErrorMessage = "failed to retrieve tx hash for report"
)

type TxHashRetriever struct {
	transmissionID          contracts.TransmissionID
	keystoneForwarderClient contracts.CREForwarderClient
	anchoredFromBlock       *big.Int
	lggr                    logger.Logger
	evmService              types.EVMService
}

func NewTxHashRetriever(ctx context.Context, evmService types.EVMService, forwarderClient contracts.CREForwarderClient, lggr logger.Logger,
	transmissionID contracts.TransmissionID, executionTimestamp time.Time, forwarderLookbackBlocks int64, minBlockTime time.Duration) (TxHashRetriever, error) {
	txHashRetriever := TxHashRetriever{lggr: lggr, keystoneForwarderClient: forwarderClient, transmissionID: transmissionID, evmService: evmService}
	anchoredFromBlock, err := txHashRetriever.getAnchoredFromBlock(ctx, executionTimestamp, forwarderLookbackBlocks, minBlockTime)
	if err != nil {
		return TxHashRetriever{}, err
	}
	txHashRetriever.anchoredFromBlock = anchoredFromBlock
	return txHashRetriever, nil
}

// getAnchoredFromBlock returns the fixed block a request's ReportProcessed lookups start from:
// derived from executionTimestamp when minBlockTime is set, else forwarderLookbackBlocks behind latest.
func (thr *TxHashRetriever) getAnchoredFromBlock(ctx context.Context,
	executionTimestamp time.Time, forwarderLookbackBlocks int64, minBlockTime time.Duration) (*big.Int, error) {
	latest, err := capcommon.WithQuickRetry(ctx, thr.lggr, func(ctx context.Context) (*evmtypes.HeaderByNumberReply, error) {
		return thr.evmService.HeaderByNumber(ctx, evmtypes.HeaderByNumberRequest{Number: big.NewInt(rpc.LatestBlockNumber.Int64())})
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get latest block for anchored fromBlock: %w", err)
	}
	if latest.Header == nil {
		return nil, errors.New("failed to get latest block for anchored fromBlock: header is nil")
	}

	deriveFromExecutionTimestamp := minBlockTime > 0 && !executionTimestamp.IsZero()
	lookbackBlocks := forwarderLookbackBlocks
	if deriveFromExecutionTimestamp {
		lookbackBlocks = anchoredLookbackBlocks(time.Now(), executionTimestamp, minBlockTime)
	}
	anchoredFromBlock := new(big.Int).Sub(latest.Header.Number, big.NewInt(lookbackBlocks))
	if anchoredFromBlock.Sign() == -1 {
		anchoredFromBlock = big.NewInt(0)
	}

	logAttrs := []any{"anchoredFromBlock", anchoredFromBlock.String(), "latest", latest.Header.Number.String(), "lookbackBlocks", lookbackBlocks, "executionTimestamp", executionTimestamp}
	if deriveFromExecutionTimestamp {
		thr.lggr.Infow("ReportProcessed fromBlock derived from execution timestamp", logAttrs...)
	} else {
		thr.lggr.Infow("ReportProcessed fromBlock from static forwarderLookbackBlocks", logAttrs...)
	}
	return anchoredFromBlock, nil
}

// anchoredLookbackBlocks returns how many blocks behind latest the request's first transmission can be:
// ceil(clamp(now - executionTimestamp + anchoredLookbackClockSkew, 0, maxAnchoredLookbackAge) / minBlockTime).
func anchoredLookbackBlocks(now, executionTimestamp time.Time, minBlockTime time.Duration) int64 {
	if minBlockTime <= 0 {
		return 0
	}
	// now - (executionTimestamp - skew): covers a cap node clock running behind DON time.
	age := now.Sub(executionTimestamp) + anchoredLookbackClockSkew
	// Cap node clock is behind DON time by more than the skew.
	age = max(age, 0)
	// Requests older than the max capability request timeout have no caller waiting.
	age = min(age, maxAnchoredLookbackAge)

	return int64(math.Ceil(float64(age) / float64(minBlockTime)))
}

// parseReportResult extracts the boolean result from the log data.
// The ReportProcessed event has a non-indexed `result` bool parameter.
// Returns an error if the log data is malformed.
func parseReportResult(logData []byte) (bool, error) {
	if len(logData) < 32 {
		return false, fmt.Errorf("malformed log data: expected at least 32 bytes, got %d", len(logData))
	}
	return logData[31] == 0x01, nil
}

// logDetails holds parsed information about a ReportProcessed log
type logDetails struct {
	TxHash      evmtypes.Hash
	BlockNumber *big.Int
	IsSuccess   bool
}

func (d logDetails) String() string {
	resultStr := "success"
	if !d.IsSuccess {
		resultStr = "failed"
	}
	blockStr := "<nil>"
	if d.BlockNumber != nil {
		blockStr = d.BlockNumber.String()
	}
	return fmt.Sprintf("hash=%s block=%s result=%s",
		hex.EncodeToString(d.TxHash[:]), blockStr, resultStr)
}

// logDetailsList is a slice of logDetails with a custom String method for logging
type logDetailsList []logDetails

func (l logDetailsList) String() string {
	if len(l) == 0 {
		return "[]"
	}
	parts := make([]string, len(l))
	for i, d := range l {
		parts[i] = d.String()
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// buildLogDetails parses logs and returns detailed information about each.
// Returns an error immediately if any log has malformed data.
func buildLogDetails(logs []*evmtypes.Log) (logDetailsList, error) {
	details := make(logDetailsList, len(logs))
	for i, log := range logs {
		if log == nil {
			return nil, fmt.Errorf("nil log at index %d", i)
		}
		if log.BlockNumber == nil {
			return nil, fmt.Errorf("nil BlockNumber for tx %s", hex.EncodeToString(log.TxHash[:]))
		}
		result, err := parseReportResult(log.Data)
		if err != nil {
			return nil, fmt.Errorf("failed to parse report result for tx %s: %w", hex.EncodeToString(log.TxHash[:]), err)
		}
		details[i] = logDetails{
			TxHash:      log.TxHash,
			BlockNumber: log.BlockNumber,
			IsSuccess:   result,
		}
	}
	return details, nil
}

// fetchAndParseLogs retrieves ReportProcessed logs with retry logic and parses them into logDetails.
// Returns an error if no logs are found or if any log data is malformed.
func (thr *TxHashRetriever) fetchAndParseLogs(ctx context.Context) (logDetailsList, error) {
	logs, err := capcommon.WithPollingRetry(ctx, thr.lggr, func(ctx context.Context) ([]*evmtypes.Log, error) {
		retrievedLogs, retrieveErr := thr.keystoneForwarderClient.GetReportProcessedEvents(ctx, thr.anchoredFromBlock, thr.transmissionID.Receiver, thr.transmissionID.WorkflowExecutionID, thr.transmissionID.ReportID)
		if retrieveErr != nil {
			return nil, retrieveErr
		}
		if len(retrievedLogs) == 0 {
			return nil, errors.New("no logs found yet, retrying")
		}
		return retrievedLogs, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", failedToRetrieveTxHashErrorMessage, err)
	}

	if len(logs) == 0 {
		return nil, fmt.Errorf("no logs found for transmission: %s", thr.transmissionID.String())
	}

	details, err := buildLogDetails(logs)
	if err != nil {
		return nil, fmt.Errorf("malformed log data for transmission %s: %w", thr.transmissionID.String(), err)
	}

	return details, nil
}

// GetSuccessfulTransmissionHash finds and returns the hash of a successful transmission.
// If multiple logs exist, it searches for one with IsSuccess=true.
// Returns an error if no successful transmission is found or if any log data is malformed.
func (thr *TxHashRetriever) GetSuccessfulTransmissionHash(ctx context.Context) (*evmtypes.Hash, error) {
	details, err := thr.fetchAndParseLogs(ctx)
	if err != nil {
		return nil, err
	}

	for _, d := range details {
		if d.IsSuccess {
			return &d.TxHash, nil
		}
	}

	thr.lggr.Errorw("No successful transmission found", append(thr.transmissionID.LogAttrs(), "txCount", len(details), "transactions", details.String())...)
	return nil, fmt.Errorf("no successful transmission found for: %s. Found %d transactions (all failed): %s",
		thr.transmissionID.String(), len(details), details)
}

// GetFailedTransmissionHash finds and returns the hash of the earliest failed transmission.
// Returns the oldest log (by block number) for consensus consistency across nodes.
// Returns an error if any log has IsSuccess=true (unexpected success) or if any log data is malformed.
func (thr *TxHashRetriever) GetFailedTransmissionHash(ctx context.Context) (*evmtypes.Hash, error) {
	details, count, err := thr.GetFailedTransmissionHashWithCount(ctx)
	if err != nil {
		return nil, err
	}
	_ = count // Count is available but not needed for this method
	return details, nil
}

// GetFailedTransmissionHashWithCount finds and returns the hash of the earliest failed transmission along with the total count.
// Returns the oldest log (by block number) for consensus consistency across nodes.
// Returns an error if any log has IsSuccess=true (unexpected success) or if any log data is malformed.
func (thr *TxHashRetriever) GetFailedTransmissionHashWithCount(ctx context.Context) (*evmtypes.Hash, int, error) {
	details, err := thr.fetchAndParseLogs(ctx)
	if err != nil {
		return nil, 0, err
	}

	for _, d := range details {
		if d.IsSuccess {
			return nil, len(details), fmt.Errorf("%w for: %s, successful tx hash: %s",
				ErrUnexpectedSuccessfulTransmission, thr.transmissionID.String(), hex.EncodeToString(d.TxHash[:]))
		}
	}

	earliestIdx := 0
	for i, d := range details {
		if d.BlockNumber.Cmp(details[earliestIdx].BlockNumber) < 0 {
			earliestIdx = i
		}
	}

	lggrKeyValues := append([]any{
		"txCount", len(details),
		"selectedTxHash", hex.EncodeToString(details[earliestIdx].TxHash[:]),
	}, thr.transmissionID.LogAttrs()...)
	thr.lggr.Debugw("Returning earliest failed transmission", lggrKeyValues...)

	return &details[earliestIdx].TxHash, len(details), nil
}
