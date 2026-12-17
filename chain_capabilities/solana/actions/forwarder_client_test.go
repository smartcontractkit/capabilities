package actions

import (
	"testing"

	"github.com/gagliardetto/solana-go"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	soltypes "github.com/smartcontractkit/chainlink-common/pkg/types/chains/solana"
	"github.com/smartcontractkit/chainlink-common/pkg/types/mocks"

	capcommon "github.com/smartcontractkit/capabilities/chain_capabilities/common"
)

func TestForwarderClient_InvokeOnReport_TooManyAddresses(t *testing.T) {
	t.Parallel()

	forwarderState := solana.PublicKey{0xC3}
	svc := mocks.NewSolanaService(t)
	svc.On("GetAccountInfoWithOpts", mock.Anything, mock.Anything).
		Return(&soltypes.GetAccountInfoReply{Value: &soltypes.Account{}}, nil)

	fc := &forwarderClient{
		SolanaService:      mocks.WrapSolanaService(svc),
		lggr:               logger.Test(t),
		forwarderProgramID: solana.PublicKey{0xF0},
		forwarderState:     forwarderState,
		transmitter:        solana.PublicKey{0xA1},
	}

	// meta[0] and meta[1] are the forwarder state and authority, already part of the instruction;
	// the rest are appended. 70 appended accounts push the V1 message past 64 addresses.
	meta := createTestRemainingAccounts(forwarderState, 71)
	req := buildWriteReportReq(t, forwarderState, createTestReportMetadata(), solana.PublicKey{0xB2})

	_, err := fc.InvokeOnReport(t.Context(), solana.PublicKey{0xB2}, meta, req.Report, nil)
	require.Error(t, err)
	require.ErrorContains(t, err, capcommon.UserError)
	require.ErrorContains(t, err, "too many addresses")
}
