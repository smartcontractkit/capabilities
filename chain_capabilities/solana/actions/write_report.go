package actions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/gagliardetto/solana-go"
	computebudget "github.com/gagliardetto/solana-go/programs/compute-budget"
	"github.com/gagliardetto/solana-go/rpc"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	solcap "github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/chain-capabilities/solana"
	commoncfg "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	soltypes "github.com/smartcontractkit/chainlink-common/pkg/types/chains/solana"
	"github.com/smartcontractkit/chainlink-protos/cre/go/sdk"
	eventspb "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"

	ocrtypes "github.com/smartcontractkit/chainlink-common/pkg/capabilities/consensus/ocr3/types"

	capcommon "github.com/smartcontractkit/capabilities/chain_capabilities/common"
	"github.com/smartcontractkit/capabilities/chain_capabilities/common/gasmeter"
	ts "github.com/smartcontractkit/capabilities/chain_capabilities/common/transmission_schedule"
	"github.com/smartcontractkit/capabilities/chain_capabilities/common/txevents"
	"github.com/smartcontractkit/capabilities/chain_capabilities/solana/metering"
	"github.com/smartcontractkit/capabilities/chain_capabilities/solana/monitoring"
)

type TransmissionState uint8

const (
	TransmissionStateNotAttempted TransmissionState = iota
	TransmissionStateSucceeded
	TransmissionStateFailed
)

type TransmissionInfo struct {
	State     TransmissionState
	Signature solana.Signature
}
type TransmissionInfoProvider interface {
	GetTransmissionInfo(ctx context.Context, transmissionID [32]byte) (TransmissionInfo, error)
}

type CREForwarderClient interface {
	// ExpectedReportInstruction deterministically builds the report instruction for the request (no RPC),
	// used to verify that an onchain attempt is the transaction this request would have produced.
	ExpectedReportInstruction(receiver solana.PublicKey, meta []*solcap.AccountMeta, report *sdk.ReportResponse) (*solana.GenericInstruction, error)
	InvokeOnReport(ctx context.Context, receiver solana.PublicKey, meta []*solcap.AccountMeta, report *sdk.ReportResponse, gasConfig *solcap.ComputeConfig) (*soltypes.SubmitTransactionReply, error)
}

type WriteReport struct {
	types.SolanaService
	forwarderClient          CREForwarderClient
	transmissionInfoProvider TransmissionInfoProvider
	ReceiverGasMinimum       uint64
	chainSelector            uint64

	lggr              logger.Logger
	beholderProcessor beholder.ProtoProcessor
	messageBuilder    *monitoring.MessageBuilder

	txComputeLimit        limits.BoundLimiter[uint32]
	reportSizeLimit       limits.BoundLimiter[commoncfg.Size]
	transmissionScheduler ts.TransmissionScheduler

	gasMeter *gasmeter.Meter

	// executed is set once the execution state account proved the report succeeded onchain during this
	// execution. It is sticky: a later read from a lagging RPC must never undo it, and we never submit after it.
	executed bool
	// txReporter emits ChainTransactionObserved for the transaction this write bills.
	// Nil when transaction events are disabled.
	txReporter *txevents.Reporter
}

func (s *Solana) WriteReport(
	ctx context.Context,
	metadata capabilities.RequestMetadata,
	input *solcap.WriteReportRequest) (*capabilities.ResponseAndMetadata[*solcap.WriteReportReply], caperrors.Error) {
	ctx = metadata.ContextWithCRE(ctx)

	telemetryContext := monitoring.TelemetryContext{TsStart: time.Now().UnixMilli(), RequestMetadata: metadata}
	// 1. Validate inputs
	err := s.validateInputsAndReportMetadata(ctx, metadata, input)
	if err != nil {
		// Since we check if the receiver is executable during inputs validation, it's possible we failed the rpc call to get receiver's account info
		if !errors.Is(err, ErrRPC) {
			return nil, NewUserError(err)
		}

		return nil, GetError(err, false)
	}

	report, billingMetadata, err := s.executeWriteReport(ctx, input, metadata, telemetryContext)
	if err != nil {
		return nil, GetError(err, s.isUserErrorWriteReport(err))
	}

	responseAndMetadata := capabilities.ResponseAndMetadata[*solcap.WriteReportReply]{
		Response:         report,
		ResponseMetadata: billingMetadata,
	}

	return &responseAndMetadata, nil
}

const UnknownIssueExecutingReceiverContractMessage = "unknown issue execution receiver contract"

func (s *Solana) executeWriteReport(ctx context.Context, request *solcap.WriteReportRequest, metadata capabilities.RequestMetadata, telemetryContext monitoring.TelemetryContext) (*solcap.WriteReportReply, capabilities.ResponseMetadata, error) {
	lggr := s.messageBuilder.RequestLggr(s.lggr, telemetryContext)
	wr := &WriteReport{
		SolanaService:            s.SolanaService,
		forwarderClient:          s.forwarderClient,
		transmissionInfoProvider: s.transmissionInfoProvider,
		chainSelector:            s.chainSelector,
		txComputeLimit:           s.txComputeLimit,
		reportSizeLimit:          s.reportSizeLimit,
		lggr:                     lggr,
		beholderProcessor:        s.beholderProcessor,
		messageBuilder:           s.messageBuilder,
		transmissionScheduler:    s.transmissionScheduler,
		gasMeter:                 s.gasMeter,
		txReporter:               txevents.NewReporter(s.txEvents, s.chainSelector, metadata, lggr),
	}

	return wr.executeWriteReport(ctx, request, telemetryContext, metadata)
}

func (wr *WriteReport) executeWriteReport(
	ctx context.Context,
	request *solcap.WriteReportRequest,
	telemetryContext monitoring.TelemetryContext,
	metadata capabilities.RequestMetadata,
) (*solcap.WriteReportReply, capabilities.ResponseMetadata, error) {
	ctx = contexts.WithChainSelector(ctx, wr.chainSelector)
	receiver := solana.PublicKey(request.Receiver)
	transmissionID, err := extractTransmissionID(receiver, request.GetReport())
	if err != nil {
		return nil, capabilities.ResponseMetadata{}, err
	}

	userProvidedComputeLimit := request.ComputeConfig != nil && request.ComputeConfig.ComputeLimit != 0
	if request.ComputeConfig == nil || request.ComputeConfig.ComputeLimit == 0 {
		request.ComputeConfig = &solcap.ComputeConfig{}
		limit, limErr := wr.txComputeLimit.Limit(ctx)
		if limErr != nil {
			return nil, capabilities.ResponseMetadata{}, limErr
		}
		request.ComputeConfig.ComputeLimit = limit
	} else {
		err = wr.txComputeLimit.Check(ctx, request.ComputeConfig.ComputeLimit)
		if err != nil {
			return nil, capabilities.ResponseMetadata{}, fmt.Errorf("%s provided compute config exceeds limit (computeLimit=%d): %w", capcommon.UserError, request.ComputeConfig.ComputeLimit, err)
		}
	}

	transmissionIDStr := hex.EncodeToString(transmissionID[:])
	queuePosition := wr.transmissionScheduler.GetQueuePosition(transmissionIDStr)
	wr.lggr = logger.With(wr.lggr, "queuePosition", queuePosition)

	var transmissionInfo TransmissionInfo
	var prior *priorTxLimit
	if queuePosition <= 0 {
		transmissionInfo, err = capcommon.WithQuickRetry(ctx, wr.lggr, func(ctx context.Context) (TransmissionInfo, error) {
			return wr.transmissionInfoProvider.GetTransmissionInfo(ctx, transmissionID)
		})
		if errors.Is(err, ErrExecutionStateWithoutLog) {
			transmissionInfo, err = wr.waitForExecutedLog(ctx, transmissionID)
		}
	} else {
		transmissionInfo, prior, err = wr.pollTransmissionInfo(ctx, request, transmissionID, queuePosition)
	}

	if err != nil {
		return nil, capabilities.ResponseMetadata{}, fmt.Errorf("failed to get transmission info: %w", err)
	}

	switch transmissionInfo.State {
	case TransmissionStateNotAttempted:
		wr.lggr.Infow(
			"transmission not attempted - submitting",
			"receiver", receiver.String(),
		)

	case TransmissionStateSucceeded:
		wr.lggr.Infow(
			"returning without a transmission attempt - report already onchain",
			"signature", transmissionInfo.Signature.String(),
		)
		return wr.successWriteReportReply(&transmissionInfo.Signature), wr.meteringFromTxSignature(ctx, telemetryContext, request, transmissionInfo.Signature, transmissionOutcomeFromState(transmissionInfo.State)), nil

	case TransmissionStateFailed:
		decision := wr.assessFailedTransmission(ctx, request, transmissionInfo, telemetryContext, userProvidedComputeLimit, prior)
		if !decision.retry {
			wr.lggr.Infow(
				"returning without a transmission attempt - transmission already attempted and failed with sufficient compute budget",
				"signature", transmissionInfo.Signature.String(),
				"priorTxComputeUnitLimit", decision.priorTxComputeUnitLimit,
				"requestedComputeUnitLimit", request.ComputeConfig.GetComputeLimit(),
			)
			return wr.failedWriteReportReply(&transmissionInfo.Signature, new(UnknownIssueExecutingReceiverContractMessage)), wr.meteringFromTxSignature(ctx, telemetryContext, request, transmissionInfo.Signature, transmissionOutcomeFromState(transmissionInfo.State)), nil
		}
		wr.lggr.Infow(
			"prior transmission attempt failed with a lower compute unit limit than requested - retrying",
			"signature", transmissionInfo.Signature.String(),
			"priorTxComputeUnitLimit", decision.priorTxComputeUnitLimit,
			"requestedComputeUnitLimit", request.ComputeConfig.GetComputeLimit(),
		)

	default:
		return wr.fatalWriteReportReply(fmt.Sprintf("unexpected transmission state: %d", transmissionInfo.State)), capabilities.ResponseMetadata{}, nil
	}

	if err := wr.reportSizeLimit.Check(ctx, commoncfg.SizeOf(request.Report.RawReport)); err != nil {
		return nil, capabilities.ResponseMetadata{}, fmt.Errorf("%s report size exceeds limit: %w", capcommon.UserError, err)
	}

	if wr.executed {
		return nil, capabilities.ResponseMetadata{}, errors.New("refusing to submit: report is already executed onchain")
	}

	wr.lggr.Debugw("Submitting transaction for report", "executionID", metadata.WorkflowExecutionID)
	_, err = wr.forwarderClient.InvokeOnReport(
		ctx,
		receiver,
		request.GetRemainingAccounts(),
		request.GetReport(),
		request.GetComputeConfig(),
	)
	if err != nil {
		wr.lggr.Errorw("Transaction failed", "error", err.Error())
		return nil, capabilities.ResponseMetadata{}, err
	}

	var last TransmissionInfo
	last, err = capcommon.WithPollingRetry(ctx, wr.lggr, func(c context.Context) (TransmissionInfo, error) {
		ti, tiErr := wr.transmissionInfoProvider.GetTransmissionInfo(c, transmissionID)
		if tiErr != nil {
			return TransmissionInfo{}, tiErr
		}
		// If still NotAttempted, execution state account may not be committed yet.
		if ti.State == TransmissionStateNotAttempted {
			return TransmissionInfo{}, errors.New("tx submitted but execution state not yet visible on-chain, retrying")
		}
		return ti, nil
	})

	if err != nil {
		return nil, capabilities.ResponseMetadata{}, fmt.Errorf("failed getting transmission info after submitting report, %w", err)
	}

	meteringMetadata := wr.meteringFromTxSignature(ctx, telemetryContext, request, last.Signature, transmissionOutcomeFromState(last.State))

	switch last.State {
	case TransmissionStateSucceeded:
		wr.lggr.Infow("WriteReport succeeded", "executionID", metadata.WorkflowExecutionID, "signature", last.Signature.String())
		return wr.successWriteReportReply(&last.Signature), meteringMetadata, nil

	case TransmissionStateFailed:
		wr.lggr.Errorw("WriteReport failed (receiver execution reverted)", "executionID", metadata.WorkflowExecutionID, "signature", last.Signature.String())
		return wr.failedWriteReportReply(&last.Signature, new(UnknownIssueExecutingReceiverContractMessage)), meteringMetadata, nil

	default:
		return wr.fatalWriteReportReply(fmt.Sprintf("transmission state not expected after submit: %d", last.State)), meteringMetadata, nil
	}
}

func (s *Solana) isUserErrorWriteReport(err error) bool {
	return strings.HasPrefix(err.Error(), capcommon.UserError)
}

func (s *Solana) validateInputsAndReportMetadata(ctx context.Context, requestMetadata capabilities.RequestMetadata, request *solcap.WriteReportRequest) error {
	if request == nil {
		return errors.New("nil WriteReportRequest")
	}
	if request.Report == nil {
		return errors.New("nil SignedReport in WriteReportRequest")
	}
	if len(request.Receiver) != solana.PublicKeyLength {
		return fmt.Errorf("received public key is not 32 bytes long. key in hex: %s", hex.EncodeToString(request.Receiver))
	}
	if key := solana.PublicKey(request.Receiver); key.IsZero() {
		return fmt.Errorf("receiver public key is empty")
	}
	if len(request.Report.Sigs) == 0 {
		return fmt.Errorf("no signatures provided")
	}
	if len(request.Report.Sigs) > maxOracles {
		return fmt.Errorf("too many signatures: got %d, max %d", len(request.Report.Sigs), maxOracles)
	}
	for i, sig := range request.Report.Sigs {
		if len(sig.Signature) != signatureLen {
			return fmt.Errorf("signature %d has invalid length: got %d, want %d", i, len(sig.Signature), signatureLen)
		}
	}
	if len(request.Report.ReportContext) != reportContextLen {
		return fmt.Errorf("report context has invalid length: got %d, want %d", len(request.Report.ReportContext), reportContextLen)
	}

	if err := capcommon.ValidateReportMetadata(requestMetadata, request.Report.RawReport); err != nil {
		return err
	}

	if err := s.validateWriteReportPayload(ctx, request.Receiver, request.RemainingAccounts, request.Report.RawReport); err != nil {
		return fmt.Errorf("report payload is invalid: %w", err)
	}
	return nil
}

// ErrRPC marks a validation failure caused by an unreachable RPC rather than by the request itself.
var ErrRPC = errors.New("rpc call failed")

// validateReportPayload performs most of onchain
// 1. validates that remaining accounts hash matches
// 2. validates that there is enough remainings accounts
// 3. validates that passed  forwarderState aligned with capability config
// 4. validates that the receiver is valid address, exists and is executable solana program
func (s *Solana) validateWriteReportPayload(ctx context.Context, receiver []byte, remainings []*solcap.AccountMeta, rawReport []byte) error {
	err := validateRemainingAccountsHash(remainings, rawReport)
	if err != nil {
		return fmt.Errorf("failed to validate remaining account hash: %w", err)
	}
	if len(remainings) < 2 {
		return fmt.Errorf("expected accounts meta length > 2, got: %d", len(remainings))
	}
	if err := validateRemainingAccountMetas(remainings); err != nil {
		return err
	}
	forwarderState := solana.PublicKey(remainings[0].GetPublicKey())
	if !forwarderState.Equals(s.forwarderState) {
		return fmt.Errorf("forwarder state from remainings accounts list %s doesn't match configured forwarder state %s", forwarderState, s.forwarderState)
	}
	if len(receiver) != solana.PublicKeyLength {
		return fmt.Errorf("received public key is not 32 bytes long. key in hex: %s", hex.EncodeToString(receiver))
	}

	var acc *soltypes.GetAccountInfoReply
	acc, err = capcommon.WithQuickRetry(ctx, s.lggr, func(ctx context.Context) (*soltypes.GetAccountInfoReply, error) {
		acc, err := s.SolanaService.GetAccountInfoWithOpts(ctx, soltypes.GetAccountInfoRequest{
			Account: soltypes.PublicKey(receiver),
			Opts: &soltypes.GetAccountInfoOpts{
				Commitment: soltypes.CommitmentProcessed,
			},
		})
		if errors.Is(err, rpc.ErrNotFound) {
			// We handle nil account later, no need to retry if acc is missing
			return nil, nil
		}
		return acc, err
	})

	if err != nil {
		return fmt.Errorf("%w: failed to get receiver's account: %w", ErrRPC, err)
	}

	if acc == nil || acc.Value == nil {
		return errors.New("receiver account does not exist")
	}

	if !acc.Value.Executable {
		return errors.New("receiver account is non-executable")
	}

	return nil
}

// validateRemainingAccountsHash verifies that the SHA-256 account hash embedded in the
// raw report's ForwarderReport section matches the remaining accounts supplied in the request.
//
// This mirrors the on-chain verification in the keystone-forwarder program (lib.rs):
//   - The forwarder deserializes ForwarderReport from rawReport[METADATA_LENGTH..] (Borsh)
//   - It computes SHA-256 over the concatenated 32-byte keys of all CPI accounts
//     (forwarder_state || forwarder_authority || remaining_accounts…)
//   - It rejects the transaction if the computed hash ≠ forwarder_report.account_hash
//
// The remaining accounts passed here include forwarder_state and forwarder_authority
// as the first two entries, matching the on-chain account_infos ordering.
func validateRemainingAccountsHash(remainings []*solcap.AccountMeta, rawReport []byte) error {
	if len(remainings) == 0 {
		return nil
	}

	const accountHashSize = 32
	minLen := ocrtypes.MetadataLen + accountHashSize
	if len(rawReport) < minLen {
		return fmt.Errorf("raw report too short to contain account hash: got %d bytes, need at least %d", len(rawReport), minLen)
	}

	reportHash := rawReport[ocrtypes.MetadataLen : ocrtypes.MetadataLen+accountHashSize]

	var buf []byte
	for _, acc := range remainings {
		buf = append(buf, acc.GetPublicKey()...)
	}
	computed := sha256.Sum256(buf)

	if !bytes.Equal(computed[:], reportHash) {
		return fmt.Errorf("remaining account hash mismatch: computed %x, report contains %x", computed[:], reportHash)
	}

	return nil
}

var (
	reportIDOffset    = 107
	reportIDSize      = 2
	executionIDOffset = 1
	executionIDSize   = 32
)

// transmissionID derivation logic is aligned with fowarder program
func extractTransmissionID(receiver solana.PublicKey, report *sdk.ReportResponse) ([32]byte, error) {
	var data []byte
	rawReport := report.RawReport
	if len(rawReport) < reportIDOffset+reportIDSize {
		return [32]byte{}, fmt.Errorf("invalid len of raw report: %d", len(rawReport))
	}

	// 1. add receiver
	data = append(data, receiver.Bytes()...)

	// 2. add executionID
	executionID := rawReport[executionIDOffset : executionIDOffset+executionIDSize]
	data = append(data, executionID...)

	// 3. add reportID
	reportID := rawReport[reportIDOffset : reportIDOffset+reportIDSize]
	data = append(data, reportID...)

	return sha256.Sum256(data), nil
}

type failedTransmissionDecision struct {
	retry                   bool
	priorTxComputeUnitLimit uint32
}

// assessFailedTransmission decides whether a failed transmission should be retried: retry iff
// the prior tx is not the transaction this request would produce, or its onchain compute unit
// limit is lower than requested (or missing entirely).
func (wr *WriteReport) assessFailedTransmission(
	ctx context.Context,
	request *solcap.WriteReportRequest,
	transmissionInfo TransmissionInfo,
	telemetryContext monitoring.TelemetryContext,
	userProvidedComputeLimit bool,
	prior *priorTxLimit, // nil when this node did not poll
) failedTransmissionDecision {
	requestedComputeLimit := request.ComputeConfig.GetComputeLimit()

	if prior == nil || prior.sig != transmissionInfo.Signature {
		var err error
		prior, err = wr.fetchPriorTx(ctx, request, transmissionInfo.Signature)
		if err != nil {
			wr.lggr.Warnw("Failed to fetch the prior failed transmission tx - retrying",
				"error", err.Error(),
				"signature", transmissionInfo.Signature.String(),
				"requestedComputeUnitLimit", requestedComputeLimit,
			)
			return failedTransmissionDecision{retry: true}
		}
	}
	priorTxComputeLimit := prior.limit

	if prior.mismatch != "" {
		wr.lggr.Warnw("Prior failed transmission tx is not the transaction this request would produce - ignoring it and retrying",
			"signature", transmissionInfo.Signature.String(),
			"mismatch", prior.mismatch,
		)
		return failedTransmissionDecision{retry: true}
	}

	if !prior.found {
		wr.lggr.Warnw("Prior transmission tx has no compute unit limit - retrying",
			"signature", transmissionInfo.Signature.String(),
			"requestedComputeUnitLimit", requestedComputeLimit,
		)
		monitoring.EmitInitiated(ctx, wr.lggr, wr.beholderProcessor,
			wr.messageBuilder.BuildWriteReportComputeLimitMismatch(telemetryContext, request, transmissionInfo.Signature.String(), requestedComputeLimit, 0))
		return failedTransmissionDecision{retry: true}
	}

	if userProvidedComputeLimit && priorTxComputeLimit != requestedComputeLimit {
		wr.lggr.Warnw("Compute limit mismatch: prior transmission tx compute unit limit does not match the requested compute limit",
			"signature", transmissionInfo.Signature.String(),
			"priorTxComputeUnitLimit", priorTxComputeLimit,
			"requestedComputeUnitLimit", requestedComputeLimit,
		)
		monitoring.EmitInitiated(ctx, wr.lggr, wr.beholderProcessor,
			wr.messageBuilder.BuildWriteReportComputeLimitMismatch(telemetryContext, request, transmissionInfo.Signature.String(), requestedComputeLimit, priorTxComputeLimit))
	}

	return failedTransmissionDecision{
		retry:                   priorTxComputeLimit < requestedComputeLimit,
		priorTxComputeUnitLimit: priorTxComputeLimit,
	}
}

// fetchPriorTx loads a failed attempt from chain and checks that it is the transaction this request
// would have produced; the result's mismatch is non-empty when it is not. The compute unit limit is
// only meaningful (found) when it matches.
func (wr *WriteReport) fetchPriorTx(ctx context.Context, request *solcap.WriteReportRequest, sig solana.Signature) (*priorTxLimit, error) {
	reply, err := capcommon.WithQuickRetry(ctx, wr.lggr, func(ctx context.Context) (*soltypes.GetTransactionReply, error) {
		return wr.GetTransaction(ctx, soltypes.GetTransactionRequest{Signature: soltypes.Signature(sig)})
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get transaction: %w", err)
	}
	if reply == nil || reply.Transaction == nil || reply.Transaction.AsParsedTransaction == nil {
		return nil, errors.New("transaction response is missing the parsed transaction")
	}
	msg := reply.Transaction.AsParsedTransaction.Message

	if len(request.Receiver) != solana.PublicKeyLength {
		return nil, fmt.Errorf("invalid receiver length %d", len(request.Receiver))
	}
	expected, err := wr.forwarderClient.ExpectedReportInstruction(solana.PublicKey(request.Receiver), request.GetRemainingAccounts(), request.GetReport())
	if err != nil {
		return nil, fmt.Errorf("failed to build expected report instruction: %w", err)
	}
	var loaded soltypes.LoadedAddresses
	if reply.Meta != nil {
		loaded = reply.Meta.LoadedAddresses
	}
	if mismatchErr := verifyPriorTxMatchesExpected(reply.Version, msg, loaded, expected); mismatchErr != nil {
		return &priorTxLimit{sig: sig, mismatch: mismatchErr.Error()}, nil
	}

	// GetTransaction replies currently carry no transaction version over the wire, so an inline compute
	// unit limit also identifies v1. When present it is authoritative: ComputeBudget instructions are
	// no-ops in v1 transactions.
	cfg := msg.TransactionConfig.ComputeUnitLimit
	if cfg != nil || reply.Version >= firstVersionWithInlineConfig {
		// An unset limit means 0 compute units in v1.
		limit := uint32(0)
		if cfg != nil {
			limit = min(*cfg, computebudget.MAX_COMPUTE_UNIT_LIMIT)
		}
		return &priorTxLimit{sig: sig, limit: limit, found: true}, nil
	}
	limit, found, err := computeUnitLimitFromMessage(msg)
	if err != nil {
		return nil, err
	}
	return &priorTxLimit{sig: sig, limit: limit, found: found}, nil
}

// priorTxLimit is a failed attempt's verification result and compute limit.
type priorTxLimit struct {
	sig      solana.Signature
	limit    uint32
	found    bool
	mismatch string // non-empty when the attempt is not the transaction this request would produce
}

// computeUnitLimitFromMessage returns the tx's SetComputeUnitLimit value clamped to the
// runtime cap, or found=false when absent. Only valid for legacy/v0 transactions: for v1 the
// node's GetTransaction conversion copies the inline TransactionConfig into the Message and
// ComputeBudget instructions are no-ops, so callers must read the inline config instead.
func computeUnitLimitFromMessage(msg soltypes.Message) (uint32, bool, error) {
	for _, ix := range msg.Instructions {
		// Program ids cannot come from address lookup tables; static keys suffice.
		if int(ix.ProgramIDIndex) >= len(msg.AccountKeys) {
			return 0, false, fmt.Errorf("instruction program id index %d out of range, %d account keys", ix.ProgramIDIndex, len(msg.AccountKeys))
		}
		if !solana.PublicKey(msg.AccountKeys[ix.ProgramIDIndex]).Equals(solana.ComputeBudget) {
			continue
		}
		decoded, decErr := computebudget.DecodeInstruction(nil, ix.Data)
		if decErr != nil {
			// Unknown or malformed compute budget instruction; keep scanning.
			continue
		}
		if setLimit, ok := decoded.Impl.(*computebudget.SetComputeUnitLimit); ok {
			return min(setLimit.Units, computebudget.MAX_COMPUTE_UNIT_LIMIT), true, nil
		}
	}
	return 0, false, nil
}

// pollTransmissionInfo waits for the node's transmission slot then returns the current state.
// If another node transmits successfully before our slot, returns early. A failed attempt ends the wait
// only if it is verifiably the transaction this request would produce (see verifyPriorTxMatchesExpected)
// and carried a sufficient compute unit limit; anything else is ignored, since anyone can send a
// crafted failing transaction for a known report.
func (wr *WriteReport) pollTransmissionInfo(
	ctx context.Context,
	request *solcap.WriteReportRequest,
	transmissionID [32]byte,
	queuePosition int,
) (lastValid TransmissionInfo, prior *priorTxLimit, err error) {
	delay := time.Duration(queuePosition) * wr.transmissionScheduler.DeltaStage
	wr.lggr.Infow("Polling until slot or state change", "delay", delay, "deltaStage", wr.transmissionScheduler.DeltaStage)

	attempt := 0
	stageTimer := time.NewTimer(delay)
	deltaStagePassed := false
	hadSuccessfulPoll := false
	defer func() {
		stageTimer.Stop()
		if !deltaStagePassed && hadSuccessfulPoll {
			wr.lggr.Infow("Transmission found before delta stage has passed")
		}
	}()

	for {
		if info, pollErr := wr.transmissionInfoProvider.GetTransmissionInfo(ctx, transmissionID); pollErr != nil {
			wr.lggr.Debugw("GetTransmissionInfo failed during polling", "error", pollErr, "attempt", attempt)
			if errors.Is(pollErr, ErrExecutionStateWithoutLog) {
				info, waitErr := wr.waitForExecutedLog(ctx, transmissionID)
				return info, nil, waitErr
			}
		} else {
			hadSuccessfulPoll = true
			lastValid = info
			switch lastValid.State {
			case TransmissionStateSucceeded:
				return lastValid, nil, nil
			case TransmissionStateFailed:
				// If the failed attempt had a sufficient compute limit, failure is on the user's side - return signature to workflow
				// Otherwise, wait for success or our turn.
				// If the first tx fails due to a low limit and the following tx fails on the user's side, we accept increased latency to reduce code complexity.
				if prior == nil || prior.sig != lastValid.Signature {
					fetched, fetchErr := wr.fetchPriorTx(ctx, request, lastValid.Signature)
					if fetchErr != nil {
						wr.lggr.Debugw("Failed to fetch the prior failed transmission tx during polling", "error", fetchErr, "signature", lastValid.Signature.String())
						return lastValid, nil, nil
					}
					prior = fetched
					if prior.mismatch == "" && prior.found && prior.limit >= request.ComputeConfig.GetComputeLimit() {
						return lastValid, prior, nil
					}
				}
			case TransmissionStateNotAttempted:
			default:
				wr.lggr.Warnw("Unexpected transmission state during polling, continuing", "state", lastValid.State)
			}
		}

		wait := min((100*time.Millisecond)<<min(attempt, 5), 2*time.Second)
		attempt++

		select {
		case <-ctx.Done():
			hadSuccessfulPoll = false
			return TransmissionInfo{}, nil, fmt.Errorf("timed out waiting for transmission info")
		case <-stageTimer.C:
			deltaStagePassed = true
			if lastValid.State == TransmissionStateNotAttempted {
				if finalInfo, finalErr := wr.transmissionInfoProvider.GetTransmissionInfo(ctx, transmissionID); finalErr == nil {
					hadSuccessfulPoll = true
					lastValid = finalInfo
				} else {
					wr.lggr.Debugw("Final GetTransmissionInfo at stage boundary failed", "error", finalErr)
					if errors.Is(finalErr, ErrExecutionStateWithoutLog) {
						info, waitErr := wr.waitForExecutedLog(ctx, transmissionID)
						return info, nil, waitErr
					}
				}
			}
			if !hadSuccessfulPoll {
				wr.lggr.Errorw("All GetTransmissionInfo polls failed during delta stage window, cannot determine transmission state")
				return TransmissionInfo{}, nil, fmt.Errorf("all GetTransmissionInfo polls failed during delta stage window")
			}
			wr.lggr.Infow("Delta stage has passed, returning transmission info")
			return lastValid, prior, nil
		case <-time.After(wait):
		}
	}
}

// waitForExecutedLog is called once the execution state account proves the report was executed onchain.
// The transmission is final, so we never submit: we only wait for the ReportProcessed log, which holds the
// signature needed for the reply and metering. It waits until ctx is done.
func (wr *WriteReport) waitForExecutedLog(ctx context.Context, transmissionID [32]byte) (TransmissionInfo, error) {
	wr.executed = true
	wr.lggr.Infow("Report already executed onchain, waiting for ReportProcessed log")
	for attempt := 0; ; attempt++ {
		info, err := wr.transmissionInfoProvider.GetTransmissionInfo(ctx, transmissionID)
		switch {
		case err == nil && info.State == TransmissionStateSucceeded:
			return info, nil
		case err == nil:
			// A lagging RPC may not see the execution state we already saw: the provider then falls back to logs
			// and reports not attempted or failed. The report is executed, so keep waiting for the success log.
			wr.lggr.Warnw("Ignoring non-success transmission state of an already executed report", "state", info.State, "attempt", attempt)
			err = ErrExecutionStateWithoutLog
		case !errors.Is(err, ErrExecutionStateWithoutLog):
			wr.lggr.Debugw("GetTransmissionInfo failed while waiting for ReportProcessed log", "error", err, "attempt", attempt)
		}
		select {
		case <-ctx.Done():
			return TransmissionInfo{}, fmt.Errorf("timed out waiting for ReportProcessed log of an executed report: %w", err)
		case <-time.After(min((100*time.Millisecond)<<min(attempt, 5), 2*time.Second)):
		}
	}
}

// meteringFromTxSignature returns billing metadata carrying the fee paid by the given on-chain
// transaction, so that every node reports the gas spent, regardless of which node transmitted.
// A fee lookup failure is surfaced via monitoring and yields empty metadata instead of
// failing the reply.
func (wr *WriteReport) meteringFromTxSignature(ctx context.Context, telemetryContext monitoring.TelemetryContext, request *solcap.WriteReportRequest, sig solana.Signature, outcome eventspb.TransmissionOutcome) capabilities.ResponseMetadata {
	charged, err := capcommon.WithQuickRetry(ctx, wr.lggr, func(ctx context.Context) (feeAndStatus, error) {
		fee, txStatus, feeErr := wr.getFeeAndStatus(ctx, sig)
		return feeAndStatus{fee: fee, status: txStatus}, feeErr
	})
	if err != nil {
		monitoring.LogAndEmitError(ctx, wr.lggr, wr.beholderProcessor, wr.messageBuilder.BuildWriteReportTxFeeCalculationError(telemetryContext, request, sig, err.Error()))
		return capabilities.ResponseMetadata{}
	}
	wr.gasMeter.Emit(ctx, telemetryContext.RequestMetadata, sig.String(), new(big.Int).SetUint64(charged.fee))
	wr.txReporter.Charged(ctx, sig.String(), charged.status, outcome)
	return metering.GetResponseMetadataWriteReport(charged.fee, wr.chainSelector)
}

type feeAndStatus struct {
	fee    uint64
	status eventspb.TxStatus
}

// payerOutflowLamports returns the total lamports the fee payer (account index 0) spent on the
// transaction: the execution fee plus rent deposited for accounts created by it (e.g. the
// execution state account and any accounts created by the receiver). It falls back to Meta.Fee
// when balance data is unavailable.
func payerOutflowLamports(meta *soltypes.TransactionMeta) uint64 {
	if len(meta.PreBalances) == 0 || len(meta.PreBalances) != len(meta.PostBalances) {
		return meta.Fee
	}
	pre, post := meta.PreBalances[0], meta.PostBalances[0]
	if pre <= post || pre-post < meta.Fee {
		return meta.Fee
	}
	return pre - post
}

func (wr *WriteReport) getFeeAndStatus(ctx context.Context, sig solana.Signature) (uint64, eventspb.TxStatus, error) {
	tx, err := wr.GetTransaction(ctx, soltypes.GetTransactionRequest{Signature: soltypes.Signature(sig)})
	if err != nil {
		return 0, eventspb.TxStatus_TX_STATUS_UNSPECIFIED, fmt.Errorf("failed to get transaction: %w", err)
	}
	if tx == nil {
		return 0, eventspb.TxStatus_TX_STATUS_UNSPECIFIED, errors.New("failed to get transaction fee: empty transaction response")
	}
	if tx.Meta == nil {
		return 0, eventspb.TxStatus_TX_STATUS_UNSPECIFIED, errors.New("failed to get transaction fee: empty transaction meta")
	}

	feeInLamports := payerOutflowLamports(tx.Meta)
	status := eventspb.TxStatus_TX_STATUS_SUCCESS
	if tx.Meta.Err != "" {
		status = eventspb.TxStatus_TX_STATUS_REVERTED
	}

	wr.lggr.Debugw("WriteReport fee", "feeInLamports", feeInLamports, "baseFeeInLamports", tx.Meta.Fee, "txStatus", status.String())
	return feeInLamports, status, nil
}

func (wr *WriteReport) successWriteReportReply(sig *solana.Signature) *solcap.WriteReportReply {
	r := &solcap.WriteReportReply{}
	r.TxStatus = solcap.TxStatus_TX_STATUS_SUCCESS
	r.TxSignature = sig[:]

	return r
}

func (wr *WriteReport) failedWriteReportReply(sig *solana.Signature, msg *string) *solcap.WriteReportReply {
	r := &solcap.WriteReportReply{}
	r.TxSignature = sig[:]
	r.TxStatus = solcap.TxStatus_TX_STATUS_ABORTED
	r.ErrorMessage = msg

	return r
}

func (wr *WriteReport) fatalWriteReportReply(message string) *solcap.WriteReportReply {
	r := &solcap.WriteReportReply{}
	r.TxStatus = solcap.TxStatus_TX_STATUS_FATAL
	r.ErrorMessage = new(message)

	return r
}

// transmissionOutcomeFromState maps the forwarder's transmission state to the event outcome.
func transmissionOutcomeFromState(state TransmissionState) eventspb.TransmissionOutcome {
	switch state {
	case TransmissionStateSucceeded:
		return eventspb.TransmissionOutcome_TRANSMISSION_OUTCOME_SUCCEEDED
	case TransmissionStateFailed:
		return eventspb.TransmissionOutcome_TRANSMISSION_OUTCOME_RECEIVER_REVERTED
	case TransmissionStateNotAttempted:
		return eventspb.TransmissionOutcome_TRANSMISSION_OUTCOME_NOT_ATTEMPTED
	default:
		return eventspb.TransmissionOutcome_TRANSMISSION_OUTCOME_UNSPECIFIED
	}
}
