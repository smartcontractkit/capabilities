package actions

import (
	"fmt"

	"github.com/gagliardetto/solana-go"

	soltypes "github.com/smartcontractkit/chainlink-common/pkg/types/chains/solana"
)

// firstVersionWithInlineConfig is the first transaction version whose compute unit limit lives in an
// inline transaction config; ComputeBudget instructions are no-ops there, so they must not be trusted.
const firstVersionWithInlineConfig soltypes.TransactionVersion = 1

func verifyPriorTxMatchesExpected(msg soltypes.Message, loaded soltypes.LoadedAddresses, expected *solana.GenericInstruction) error {
	keys := make([]solana.PublicKey, 0, len(msg.AccountKeys)+len(loaded.Writable)+len(loaded.ReadOnly))
	for _, k := range msg.AccountKeys {
		keys = append(keys, solana.PublicKey(k))
	}
	for _, k := range loaded.Writable {
		keys = append(keys, solana.PublicKey(k))
	}
	for _, k := range loaded.ReadOnly {
		keys = append(keys, solana.PublicKey(k))
	}

	// The node submits the report as a single-instruction v1 transaction (the compute limit is an inline config)
	if len(msg.Instructions) != 1 {
		return fmt.Errorf("transaction has %d instructions, expected exactly 1", len(msg.Instructions))
	}
	actual := &msg.Instructions[0]
	if int(actual.ProgramIDIndex) >= len(msg.AccountKeys) {
		return fmt.Errorf("instruction program id index %d out of range", actual.ProgramIDIndex)
	}
	if !keys[actual.ProgramIDIndex].Equals(expected.ProgramID()) {
		return fmt.Errorf("instruction program %s is not the forwarder", keys[actual.ProgramIDIndex])
	}

	expectedAccounts := expected.Accounts()
	if len(actual.Accounts) != len(expectedAccounts) {
		return fmt.Errorf("instruction has %d accounts, expected %d", len(actual.Accounts), len(expectedAccounts))
	}
	for i, idx := range actual.Accounts {
		if int(idx) >= len(keys) {
			return fmt.Errorf("account %d: index %d out of range", i, idx)
		}
		want := expectedAccounts[i]
		isSigner, isWritable := accountFlags(msg, loaded, int(idx))
		if want.IsSigner {
			// the transmitter: any funded signer, only its flags are checked
			if !isSigner || isWritable != want.IsWritable {
				return fmt.Errorf("account %d: transmitter flags differ", i)
			}
			continue
		}
		if !keys[idx].Equals(want.PublicKey) {
			return fmt.Errorf("account %d: key %s differs from expected %s", i, keys[idx], want.PublicKey)
		}
		if isSigner || isWritable != want.IsWritable {
			return fmt.Errorf("account %d (%s): flags differ (signer=%t writable=%t), expected writable=%t", i, keys[idx], isSigner, isWritable, want.IsWritable)
		}
	}
	return nil
}

// accountFlags derives signer/writable flags for the account at idx of the full key list
// (static keys, then loaded writable, then loaded readonly) from the message header.
func accountFlags(msg soltypes.Message, loaded soltypes.LoadedAddresses, idx int) (isSigner, isWritable bool) {
	numStatic := len(msg.AccountKeys)
	h := msg.Header
	numSigners := int(h.NumRequiredSignatures)
	switch {
	case idx < numSigners:
		return true, idx < numSigners-int(h.NumReadonlySignedAccounts)
	case idx < numStatic:
		return false, idx < numStatic-int(h.NumReadonlyUnsignedAccounts)
	default:
		return false, idx-numStatic < len(loaded.Writable)
	}
}
