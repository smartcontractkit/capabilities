package actions

import (
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
	computebudget "github.com/gagliardetto/solana-go/programs/compute-budget"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	solcap "github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/chain-capabilities/solana"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	soltypes "github.com/smartcontractkit/chainlink-common/pkg/types/chains/solana"
	"github.com/smartcontractkit/chainlink-common/pkg/types/mocks"

	"github.com/smartcontractkit/capabilities/chain_capabilities/solana/monitoring"
)

var (
	testForwarderProgram = solana.PublicKey{0xF0}
	testTransmitter      = solana.PublicKey{0xA1}
	testReceiver         = solana.PublicKey{0xB2}
	testStateAccount     = solana.PublicKey{0xC3}
	testReadOnlyAccount  = solana.PublicKey{0xD4}
)

// testExpectedReportIx is a stand-in for the instruction the forwarder client would build:
// transmitter (signer), a writable and a read-only account.
func testExpectedReportIx() *solana.GenericInstruction {
	return solana.NewInstruction(
		testForwarderProgram,
		solana.AccountMetaSlice{
			{PublicKey: testTransmitter, IsSigner: true, IsWritable: true},
			{PublicKey: testStateAccount, IsWritable: true},
			{PublicKey: testReadOnlyAccount},
			{PublicKey: testReceiver},
		},
		[]byte("report-instruction-data"),
	)
}

// txReplyForInstruction renders ix (plus extra) as a v1 transaction in the shape GetTransaction
// returns it; limit, if set, is the inline compute unit limit (v1 has no ComputeBudget instruction).
func txReplyForInstruction(ix solana.Instruction, limit *uint32, extra ...solana.Instruction) *soltypes.GetTransactionReply {
	ixs := []solana.Instruction{ix}
	ixs = append(ixs, extra...)
	tx, err := solana.NewTransaction(ixs, solana.Hash{},
		solana.TransactionPayer(testTransmitter),
		solana.TransactionMessageVersion(solana.MessageVersionLegacy))
	if err != nil {
		panic(err)
	}

	msg := soltypes.Message{
		Header: soltypes.MessageHeader{
			NumRequiredSignatures:       tx.Message.Header.NumRequiredSignatures,
			NumReadonlySignedAccounts:   tx.Message.Header.NumReadonlySignedAccounts,
			NumReadonlyUnsignedAccounts: tx.Message.Header.NumReadonlyUnsignedAccounts,
		},
	}
	for _, k := range tx.Message.AccountKeys {
		msg.AccountKeys = append(msg.AccountKeys, soltypes.PublicKey(k))
	}
	for _, c := range tx.Message.Instructions {
		cix := soltypes.CompiledInstruction{ProgramIDIndex: c.ProgramIDIndex, Data: c.Data}
		cix.Accounts = append(cix.Accounts, c.Accounts...)
		msg.Instructions = append(msg.Instructions, cix)
	}
	msg.TransactionConfig = soltypes.TransactionConfig{ComputeUnitLimit: limit}
	return &soltypes.GetTransactionReply{
		Version:     firstVersionWithInlineConfig,
		Meta:        &soltypes.TransactionMeta{Fee: 5000},
		Transaction: &soltypes.TransactionResultEnvelope{AsParsedTransaction: &soltypes.Transaction{Message: msg}},
	}
}

// legacyTxReply renders the report instruction led by SetComputeUnitLimit as a legacy transaction,
// the shape sent by nodes that have not moved to v1 yet.
func legacyTxReply(limit uint32, extra ...solana.Instruction) *soltypes.GetTransactionReply {
	cb := computebudget.NewSetComputeUnitLimitInstruction(limit).Build()
	reply := txReplyForInstruction(testExpectedReportIx(), nil, append([]solana.Instruction{cb}, extra...)...)
	reply.Version = soltypes.LegacyTransactionVersion
	reply.Transaction.AsParsedTransaction.Message.TransactionConfig = soltypes.TransactionConfig{}
	return reply
}

func replyMessage(r *soltypes.GetTransactionReply) soltypes.Message {
	return r.Transaction.AsParsedTransaction.Message
}

func TestVerifyPriorTxMatchesExpected(t *testing.T) {
	t.Parallel()
	limit := uint32(300_000)

	t.Run("exact match passes, also with a different transmitter", func(t *testing.T) {
		t.Parallel()
		reply := txReplyForInstruction(testExpectedReportIx(), &limit)
		require.NoError(t, verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx()))

		// swap the transmitter key for a throwaway one
		other := solana.PublicKey{0x99}
		for i, k := range reply.Transaction.AsParsedTransaction.Message.AccountKeys {
			if solana.PublicKey(k) == testTransmitter {
				reply.Transaction.AsParsedTransaction.Message.AccountKeys[i] = soltypes.PublicKey(other)
			}
		}
		require.NoError(t, verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx()))
	})

	t.Run("read-only flag on a writable receiver account is rejected", func(t *testing.T) {
		t.Parallel()
		ix := testExpectedReportIx()
		ix.AccountValues[1].IsWritable = false
		reply := txReplyForInstruction(ix, &limit)
		err := verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx())
		require.ErrorContains(t, err, "flags differ")
	})

	t.Run("trailing extra instruction is rejected", func(t *testing.T) {
		t.Parallel()
		extra := solana.NewInstruction(solana.SystemProgramID, solana.AccountMetaSlice{}, []byte{0xFF})
		reply := txReplyForInstruction(testExpectedReportIx(), &limit, extra)
		err := verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx())
		require.ErrorContains(t, err, "more than one instruction")
	})

	t.Run("different instruction data (e.g. another signature set) still matches", func(t *testing.T) {
		t.Parallel()
		ix := testExpectedReportIx()
		ix.DataBytes = []byte("same report, different signatures")
		reply := txReplyForInstruction(ix, &limit)
		require.NoError(t, verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx()))
	})

	t.Run("v1: ComputeBudget instruction next to the report is rejected", func(t *testing.T) {
		t.Parallel()
		cb := computebudget.NewSetComputeUnitLimitInstruction(limit).Build()
		reply := txReplyForInstruction(testExpectedReportIx(), nil, cb)
		err := verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx())
		require.ErrorContains(t, err, "contains a ComputeBudget instruction")
	})

	t.Run("legacy: ComputeBudget instructions next to the report are accepted", func(t *testing.T) {
		t.Parallel()
		reply := legacyTxReply(limit)
		require.NoError(t, verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx()))
	})

	t.Run("legacy: another non-ComputeBudget instruction is rejected", func(t *testing.T) {
		t.Parallel()
		extra := solana.NewInstruction(solana.SystemProgramID, solana.AccountMetaSlice{}, []byte{0xFF})
		reply := legacyTxReply(limit, extra)
		err := verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx())
		require.ErrorContains(t, err, "more than one instruction")
	})

	t.Run("different account key is rejected", func(t *testing.T) {
		t.Parallel()
		ix := testExpectedReportIx()
		ix.AccountValues[3].PublicKey = solana.PublicKey{0x77}
		reply := txReplyForInstruction(ix, &limit)
		err := verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx())
		require.ErrorContains(t, err, "differs from expected")
	})

	t.Run("different program is rejected", func(t *testing.T) {
		t.Parallel()
		ix := solana.NewInstruction(solana.PublicKey{0x55}, testExpectedReportIx().AccountValues, testExpectedReportIx().DataBytes)
		reply := txReplyForInstruction(ix, &limit)
		err := verifyPriorTxMatchesExpected(reply.Version, replyMessage(reply), reply.Meta.LoadedAddresses, testExpectedReportIx())
		require.ErrorContains(t, err, "not the forwarder")
	})

	t.Run("no instructions is rejected", func(t *testing.T) {
		t.Parallel()
		msg := soltypes.Message{AccountKeys: soltypes.PublicKeySlice{soltypes.PublicKey(testTransmitter)}}
		require.ErrorContains(t, verifyPriorTxMatchesExpected(firstVersionWithInlineConfig, msg, soltypes.LoadedAddresses{}, testExpectedReportIx()), "no report instruction")
	})
}

func TestAssessFailedTransmission_PriorTxVerification(t *testing.T) {
	t.Parallel()

	const requested = uint32(250_000)
	failedSig := solana.Signature{5, 5, 5}
	request := &solcap.WriteReportRequest{Receiver: testReceiver[:], ComputeConfig: &solcap.ComputeConfig{ComputeLimit: requested}}
	info := TransmissionInfo{State: TransmissionStateFailed, Signature: failedSig}
	high := uint32(1_400_000)

	newWR := func(t *testing.T, reply *soltypes.GetTransactionReply) *WriteReport {
		t.Helper()
		svc := mocks.NewSolanaService(t)
		svc.On("GetTransaction", mock.Anything, mock.Anything).Return(reply, nil)
		fwd := NewCREForwarderClient_mock(t)
		fwd.On("ExpectedReportInstruction", mock.Anything, mock.Anything, mock.Anything).Return(testExpectedReportIx(), nil)
		return &WriteReport{
			SolanaService:     mocks.WrapSolanaService(svc),
			forwarderClient:   fwd,
			lggr:              logger.Test(t),
			beholderProcessor: NopBeholderProcessor{},
			messageBuilder:    monitoring.NewMessageBuilder(types.ChainInfo{}, capabilities.CapabilityInfo{}, ""),
		}
	}

	t.Run("crafted failing tx advertising a high limit is not final (read-only flags)", func(t *testing.T) {
		t.Parallel()
		ix := testExpectedReportIx()
		ix.AccountValues[1].IsWritable = false
		d := newWR(t, txReplyForInstruction(ix, &high)).assessFailedTransmission(t.Context(), request, info, monitoring.TelemetryContext{}, false, nil)
		require.True(t, d.retry)
	})

	t.Run("crafted failing tx advertising a high limit is not final (trailing failing ix)", func(t *testing.T) {
		t.Parallel()
		extra := solana.NewInstruction(solana.SystemProgramID, solana.AccountMetaSlice{}, []byte{0xFF})
		d := newWR(t, txReplyForInstruction(testExpectedReportIx(), &high, extra)).assessFailedTransmission(t.Context(), request, info, monitoring.TelemetryContext{}, false, nil)
		require.True(t, d.retry)
	})

	t.Run("matching tx with sufficient limit is final", func(t *testing.T) {
		t.Parallel()
		d := newWR(t, txReplyForInstruction(testExpectedReportIx(), &high)).assessFailedTransmission(t.Context(), request, info, monitoring.TelemetryContext{}, false, nil)
		require.False(t, d.retry)
	})

	t.Run("legacy tx from a not-yet-migrated node: limit is read from the ComputeBudget instruction", func(t *testing.T) {
		t.Parallel()
		d := newWR(t, legacyTxReply(300_000)).assessFailedTransmission(t.Context(), request, info, monitoring.TelemetryContext{}, false, nil)
		require.False(t, d.retry)

		d = newWR(t, legacyTxReply(100_000)).assessFailedTransmission(t.Context(), request, info, monitoring.TelemetryContext{}, false, nil)
		require.True(t, d.retry)
	})

	v1Reply := func(limit *uint32) *soltypes.GetTransactionReply {
		return txReplyForInstruction(testExpectedReportIx(), limit)
	}

	t.Run("V1 tx: inline limit is used, ComputeBudget instructions are ignored", func(t *testing.T) {
		t.Parallel()
		enough, low := uint32(300_000), uint32(100_000)
		d := newWR(t, v1Reply(&enough)).assessFailedTransmission(t.Context(), request, info, monitoring.TelemetryContext{}, false, nil)
		require.False(t, d.retry)

		d = newWR(t, v1Reply(&low)).assessFailedTransmission(t.Context(), request, info, monitoring.TelemetryContext{}, false, nil)
		require.True(t, d.retry)

		// spoof: advertises a high limit via a no-op ComputeBudget instruction, inline config is unset
		spoof := txReplyForInstruction(testExpectedReportIx(), nil, computebudget.NewSetComputeUnitLimitInstruction(high).Build())
		d = newWR(t, spoof).assessFailedTransmission(t.Context(), request, info, monitoring.TelemetryContext{}, false, nil)
		require.True(t, d.retry)
	})

	t.Run("inline limit is authoritative when the reply carries no version", func(t *testing.T) {
		t.Parallel()
		low := uint32(100_000)
		reply := legacyTxReply(high)
		reply.Version = 0 // the version is dropped over the wire
		reply.Transaction.AsParsedTransaction.Message.TransactionConfig = soltypes.TransactionConfig{ComputeUnitLimit: &low}
		d := newWR(t, reply).assessFailedTransmission(t.Context(), request, info, monitoring.TelemetryContext{}, false, nil)
		require.True(t, d.retry)
	})
}

// A v1 message carries its limit only in the inline TransactionConfig; there is no ComputeBudget
// instruction, so the legacy scan finds nothing and fetchPriorTx must read the inline value.
func TestFetchPriorTx_V1InlineLimitWithoutComputeBudgetIx(t *testing.T) {
	t.Parallel()

	inline := uint32(321_000)
	reply := txReplyForInstruction(testExpectedReportIx(), &inline)

	_, found, err := computeUnitLimitFromMessage(replyMessage(reply))
	require.NoError(t, err)
	require.False(t, found, "no ComputeBudget instruction is present")

	svc := mocks.NewSolanaService(t)
	svc.On("GetTransaction", mock.Anything, mock.Anything).Return(reply, nil)
	fwd := NewCREForwarderClient_mock(t)
	fwd.On("ExpectedReportInstruction", mock.Anything, mock.Anything, mock.Anything).Return(testExpectedReportIx(), nil)
	wr := &WriteReport{SolanaService: mocks.WrapSolanaService(svc), forwarderClient: fwd, lggr: logger.Test(t)}

	request := &solcap.WriteReportRequest{Receiver: testReceiver[:]}
	prior, err := wr.fetchPriorTx(t.Context(), request, solana.Signature{1})
	require.NoError(t, err)
	require.Empty(t, prior.mismatch)
	require.True(t, prior.found)
	require.Equal(t, inline, prior.limit)
}

func TestPollTransmissionInfo_ForeignFailureDoesNotEndWait(t *testing.T) {
	t.Parallel()

	wr, mockTrInfo := setupSolanaPollTransmissionInfo(t)
	wr.transmissionScheduler.DeltaStage = 200 * time.Millisecond

	// a crafted failing attempt: advertises a high limit but flips a receiver account to read-only
	ix := testExpectedReportIx()
	ix.AccountValues[1].IsWritable = false
	high := uint32(1_400_000)
	svc := mocks.NewSolanaService(t)
	svc.On("GetTransaction", mock.Anything, mock.Anything).Return(txReplyForInstruction(ix, &high), nil)
	fwd := NewCREForwarderClient_mock(t)
	fwd.On("ExpectedReportInstruction", mock.Anything, mock.Anything, mock.Anything).Return(testExpectedReportIx(), nil)
	wr.SolanaService = mocks.WrapSolanaService(svc)
	wr.forwarderClient = fwd

	mockTrInfo.EXPECT().GetTransmissionInfo(mock.Anything, mock.Anything).
		Return(TransmissionInfo{State: TransmissionStateFailed, Signature: solana.Signature{1}}, nil).Maybe()

	request := &solcap.WriteReportRequest{Receiver: testReceiver[:], ComputeConfig: &solcap.ComputeConfig{ComputeLimit: 250_000}}
	start := time.Now()
	info, prior, err := wr.pollTransmissionInfo(t.Context(), request, [32]byte{}, 1)
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond, "must wait for own slot instead of aborting early")
	require.Equal(t, TransmissionStateFailed, info.State)
	require.NotEmpty(t, prior.mismatch)
}
