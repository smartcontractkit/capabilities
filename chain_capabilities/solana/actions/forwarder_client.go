package actions

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/gagliardetto/solana-go"

	capcommon "github.com/smartcontractkit/capabilities/chain_capabilities/common"

	solcap "github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/chain-capabilities/solana"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	soltypes "github.com/smartcontractkit/chainlink-common/pkg/types/chains/solana"
	"github.com/smartcontractkit/chainlink-protos/cre/go/sdk"

	ocr3types "github.com/smartcontractkit/chainlink-common/pkg/capabilities/consensus/ocr3/types"
	ks_forwarder "github.com/smartcontractkit/chainlink-solana/contracts/generated/keystone_forwarder"
)

// Payload boundary constants aligned with the on-chain keystone-forwarder program.
const (
	maxOracles       = 16
	reportContextLen = 96
	signatureLen     = 65
)

type forwarderClient struct {
	types.SolanaService
	lggr               logger.Logger
	forwarderProgramID solana.PublicKey
	forwarderState     solana.PublicKey
	transmitter        solana.PublicKey
}

func newForwarderClient(solService types.SolanaService, lggr logger.Logger, forwarderProgramID, forwarderState, transmitter solana.PublicKey) CREForwarderClient {
	ks_forwarder.ProgramID = forwarderProgramID
	return &forwarderClient{
		lggr:               lggr,
		SolanaService:      solService,
		forwarderProgramID: forwarderProgramID,
		forwarderState:     forwarderState,
		transmitter:        transmitter,
	}
}

func (fc *forwarderClient) ExpectedReportInstruction(receiver solana.PublicKey, meta []*solcap.AccountMeta, report *sdk.ReportResponse) (*solana.GenericInstruction, error) {
	reportMetadata, _, err := ocr3types.Decode(report.RawReport)
	if err != nil {
		return nil, fmt.Errorf("failed to decode report metadata: %w", err)
	}
	configPDA, err := getConfigPDA(fc.forwarderState, reportMetadata.DONID, reportMetadata.DONConfigVersion, fc.forwarderProgramID)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate oracle config PDA: %w", err)
	}
	return fc.buildReportInstruction(configPDA, receiver, meta, report)
}

func (fc *forwarderClient) buildReportInstruction(configPDA, receiver solana.PublicKey, meta []*solcap.AccountMeta, report *sdk.ReportResponse) (*solana.GenericInstruction, error) {
	transmisisonID, err := extractTransmissionID(receiver, report)
	if err != nil {
		return nil, fmt.Errorf("failed to extract transmissionID: %w", err)
	}
	executionState, err := fc.deriveExecutionState(transmisisonID)
	if err != nil {
		return nil, fmt.Errorf("failed to derive execution state: %w", err)
	}
	authority, err := fc.deriveForwarderAuthority(receiver)
	if err != nil {
		return nil, fmt.Errorf("failed to derive forwarder authority: %w", err)
	}

	payload, err := toPayload(report)
	if err != nil {
		return nil, fmt.Errorf("failed to build report payload: %w", err)
	}

	ix, err := ks_forwarder.NewReportInstruction(
		payload,
		fc.forwarderState,
		configPDA,
		fc.transmitter,
		authority,
		executionState,
		receiver,
		solana.SystemProgramID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to build report instruction: %w", err)
	}

	// meta[0] - forwarderState, meta[1] - forwarderAuthority are already included in the instruction
	converted, convErr := convertMetaPB(meta)
	if convErr != nil {
		return nil, fmt.Errorf("invalid remaining account metas: %w", convErr)
	}
	if len(converted) < 2 {
		return nil, fmt.Errorf("expected at least 2 account metas (forwarder state and authority), got %d", len(converted))
	}
	genericIX, ok := ix.(*solana.GenericInstruction)
	if !ok {
		return nil, fmt.Errorf("expected *solana.GenericInstruction from NewReportInstruction, got %T", ix)
	}
	genericIX.AccountValues = append(genericIX.AccountValues, converted[2:]...)
	return genericIX, nil
}

func (fc *forwarderClient) InvokeOnReport(ctx context.Context, receiver solana.PublicKey, meta []*solcap.AccountMeta,
	report *sdk.ReportResponse, gasConfig *solcap.ComputeConfig) (*soltypes.SubmitTransactionReply, error) {
	reportMetadata, _, err := ocr3types.Decode(report.RawReport)
	if err != nil {
		return nil, fmt.Errorf("failed to decode report metadata: %w", err)
	}

	var configPDA solana.PublicKey
	configPDA, err = capcommon.WithQuickRetry(ctx, fc.lggr, func(ctx context.Context) (solana.PublicKey, error) {
		return fc.getOracleConfigPDA(ctx, reportMetadata.DONID, reportMetadata.DONConfigVersion)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get oracle config PDA: %w", err)
	}

	ix, err := fc.buildReportInstruction(configPDA, receiver, meta, report)
	if err != nil {
		return nil, err
	}

	// Encode as a v1 (SIMD-0385) transaction. The node's SubmitTransaction routes v1 encodings
	// to EnqueueV1, which sets the inline compute budget. The blockhash is filled in later.
	tx, err := solana.NewTransaction(
		[]solana.Instruction{ix},
		solana.Hash{},
		solana.TransactionPayer(fc.transmitter),
		solana.TransactionMessageVersion(solana.MessageVersionV1),
	)
	if err != nil {
		// Sanitizer failures (e.g. too many addresses for a V1 message) are caused by the
		// caller-supplied account metas, so surface them as user errors.
		if solana.IsSanitizeError(err) {
			return nil, fmt.Errorf("%s failed to create report transaction: %w", capcommon.UserError, err)
		}
		return nil, fmt.Errorf("failed to create report transaction: %w", err)
	}

	encodedTX, bErr := tx.ToBase64()
	if bErr != nil {
		return nil, fmt.Errorf("failed to encode tx to string: %w", bErr)
	}

	var resolvedComputeConfig *soltypes.ComputeConfig
	if gasConfig != nil {
		resolvedComputeConfig = &soltypes.ComputeConfig{
			ComputeLimit: &gasConfig.ComputeLimit,
		}
	}

	reply, sendErr := fc.SubmitTransaction(ctx, soltypes.SubmitTransactionRequest{
		EncodedTransaction: encodedTX,
		Receiver:           soltypes.PublicKey(receiver),
		Cfg:                resolvedComputeConfig,
	})
	if sendErr != nil {
		return nil, fmt.Errorf("failed to submit transactions: %w", sendErr)
	}

	return reply, nil
}

func (fc *forwarderClient) deriveForwarderAuthority(receiverProgram solana.PublicKey) (solana.PublicKey, error) {
	seeds := [][]byte{
		[]byte("forwarder"),
		fc.forwarderState[:],
		receiverProgram[:],
	}
	ret, _, err := solana.FindProgramAddress(seeds, fc.forwarderProgramID)

	return ret, err
}

func (fc *forwarderClient) getOracleConfigPDA(ctx context.Context, workflowDonID, configVersion uint32) (solana.PublicKey, error) {
	oracleConfigPDA, err := getConfigPDA(fc.forwarderState, workflowDonID, configVersion, fc.forwarderProgramID)
	if err != nil {
		return solana.PublicKey{}, fmt.Errorf("failed to calculate oracle config PDA: %w", err)
	}

	oracleConfigAccount, err := fc.GetAccountInfoWithOpts(ctx, soltypes.GetAccountInfoRequest{
		Account: soltypes.PublicKey(oracleConfigPDA),
		Opts: &soltypes.GetAccountInfoOpts{
			Commitment: soltypes.CommitmentProcessed,
		},
	})
	if err != nil {
		return oracleConfigPDA, fmt.Errorf("error fetching config PDA account %v; err: %w", oracleConfigPDA, err)
	}

	if oracleConfigAccount.Value == nil {
		return oracleConfigPDA, fmt.Errorf("config PDA account does not exist %v", oracleConfigPDA)
	}

	return oracleConfigPDA, nil
}

func toPayload(report *sdk.ReportResponse) ([]byte, error) {
	if len(report.Sigs) > maxOracles {
		return nil, fmt.Errorf("signature count %d exceeds max %d", len(report.Sigs), maxOracles)
	}
	for i, sig := range report.Sigs {
		if len(sig.Signature) != signatureLen {
			return nil, fmt.Errorf("signature %d length %d, want %d", i, len(sig.Signature), signatureLen)
		}
	}
	if len(report.ReportContext) != reportContextLen {
		return nil, fmt.Errorf("report context length %d, want %d", len(report.ReportContext), reportContextLen)
	}

	ret := make([]byte, 0, 1+len(report.Sigs)*signatureLen+len(report.RawReport)+reportContextLen)

	// 1. data_size ret[0]
	if len(report.Sigs) > 255 {
		return nil, fmt.Errorf("too many signatures: %d, max 255", len(report.Sigs))
	}
	ret = append(ret, byte(len(report.Sigs))) //nolint:gosec // G115: bounds-checked above

	// 2. add N signatures
	for _, sig := range report.Sigs {
		ret = append(ret, sig.Signature...)
	}

	// 3. add raw report
	ret = append(ret, report.RawReport...)

	// 4. add context
	ret = append(ret, report.ReportContext...)

	return ret, nil
}

func getConfigPDA(statePubkey solana.PublicKey, donID uint32, configVersion uint32, programID solana.PublicKey) (solana.PublicKey, error) {
	configID := getConfigID(donID, configVersion)
	reqIDBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(reqIDBytes, configID)

	seeds := [][]byte{
		[]byte("config"),
		statePubkey.Bytes(),
		reqIDBytes,
	}

	addr, _, err := solana.FindProgramAddress(seeds, programID)
	return addr, err
}

func getConfigID(donID uint32, configVersion uint32) uint64 {
	return (uint64(donID) << 32) | uint64(configVersion)
}

// validateRemainingAccountMetas ensures each account meta has a 32-byte public key so that
// solana.PublicKey conversion cannot panic on short input.
func validateRemainingAccountMetas(accounts []*solcap.AccountMeta) error {
	for i, acc := range accounts {
		if acc == nil {
			return fmt.Errorf("remaining account %d: nil account meta", i)
		}
		pk := acc.GetPublicKey()
		if len(pk) != solana.PublicKeyLength {
			return fmt.Errorf("remaining account %d: public key must be exactly %d bytes, got %d (hex: %s)", i, solana.PublicKeyLength, len(pk), hex.EncodeToString(pk))
		}
	}
	return nil
}

func convertMetaPB(m []*solcap.AccountMeta) ([]*solana.AccountMeta, error) {
	if err := validateRemainingAccountMetas(m); err != nil {
		return nil, err
	}
	ret := make([]*solana.AccountMeta, 0, len(m))
	for _, acc := range m {
		ret = append(ret, &solana.AccountMeta{
			PublicKey:  solana.PublicKey(acc.PublicKey),
			IsWritable: acc.IsWritable,
		})
	}
	return ret, nil
}

func (fc *forwarderClient) deriveExecutionState(transmissionID [32]byte) (solana.PublicKey, error) {
	return deriveExecutionStatePDA(fc.forwarderProgramID, fc.forwarderState, transmissionID)
}

// deriveExecutionStatePDA derives the forwarder's execution state account of a transmission.
// The forwarder creates it only when the report is executed successfully, so its existence proves success.
func deriveExecutionStatePDA(programID, forwarderState solana.PublicKey, transmissionID [32]byte) (solana.PublicKey, error) {
	seeds := [][]byte{
		[]byte("execution_state"),
		forwarderState.Bytes(),
		transmissionID[:],
	}

	ret, _, err := solana.FindProgramAddress(seeds, programID)

	return ret, err
}
