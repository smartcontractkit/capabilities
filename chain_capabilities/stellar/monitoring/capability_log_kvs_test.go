package monitoring

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
)

func TestMessageBuilder_CapabilityLogKVs(t *testing.T) {
	mb := NewMessageBuilder(
		types.ChainInfo{FamilyName: "stellar", ChainID: "chain-1", NetworkName: "mainnet", NetworkNameFull: "stellar-mainnet"},
		capabilities.CapabilityInfo{ID: "stellar:ChainSelector:1@1.0.0"},
		"node-address",
	)

	t.Run("a logger built with the fields puts them on every line", func(t *testing.T) {
		lggr, observed := logger.TestObserved(t, zapcore.InfoLevel)
		logger.With(lggr, mb.CapabilityLogKVs()...).Infow("Capability Succeeded", "method", "WriteReport")

		entries := observed.All()
		require.Len(t, entries, 1)
		fields := entries[0].ContextMap()
		require.Equal(t, "stellar", fields["chain_family_name"])
		require.Equal(t, "chain-1", fields["chain_id"])
		require.Equal(t, "mainnet", fields["network_name"])
		require.Equal(t, "stellar-mainnet", fields["network_name_full"])
		require.Equal(t, "stellar:ChainSelector:1@1.0.0", fields["capability_id"])
		require.Equal(t, "WriteReport", fields["method"])
	})

	t.Run("an unset value is reported as unknown", func(t *testing.T) {
		empty := NewMessageBuilder(types.ChainInfo{}, capabilities.CapabilityInfo{}, "")
		require.Contains(t, empty.CapabilityLogKVs(), "unknown")
	})

	t.Run("a nil builder adds no fields", func(t *testing.T) {
		var nilBuilder *MessageBuilder
		require.Empty(t, nilBuilder.CapabilityLogKVs())
	})
}
