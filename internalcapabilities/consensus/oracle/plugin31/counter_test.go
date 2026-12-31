package plugin31

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

// testState is the replicated key value state of one plugin instance.
type testState map[string][]byte

func (s testState) Read(key []byte) ([]byte, error) { return s[string(key)], nil }

func (s testState) Write(key, value []byte) error {
	s[string(key)] = value
	return nil
}

func (s testState) Delete(key []byte) error {
	delete(s, string(key))
	return nil
}

func TestCounterPluginCountsEveryRound(t *testing.T) {
	p := counterPlugin{}
	state := testState{}

	for want := uint64(1); want <= 3; want++ {
		precursor, err := p.StateTransition(t.Context(), want, ocrtypes.AttributedQuery{}, nil, state, nil)
		require.NoError(t, err)
		assert.Equal(t, binary.BigEndian.AppendUint64(nil, want), []byte(precursor))

		reports, err := p.Reports(t.Context(), want, precursor)
		require.NoError(t, err)
		require.Len(t, reports, 1)
		assert.Equal(t, ocrtypes.Report(precursor), reports[0].ReportWithInfo.Report)
		assert.Equal(t, "evm", reports[0].ReportWithInfo.Info.KeyBundle())
	}
}

func TestCounterPluginQuorum(t *testing.T) {
	p := counterPlugin{n: 4, f: 1}
	ao := ocrtypes.AttributedObservation{Observer: commontypes.OracleID(0)}
	reached, err := p.ObservationQuorum(t.Context(), 0, ocrtypes.AttributedQuery{},
		[]ocrtypes.AttributedObservation{ao}, nil, nil)
	require.NoError(t, err)
	assert.False(t, reached, "one observation is not 2f+1 of 4")

	aos := []ocrtypes.AttributedObservation{
		ao, {Observer: commontypes.OracleID(1)}, {Observer: commontypes.OracleID(2)},
	}
	reached, err = p.ObservationQuorum(t.Context(), 0, ocrtypes.AttributedQuery{}, aos, nil, nil)
	require.NoError(t, err)
	assert.True(t, reached, "three observations are 2f+1 of 4")
}

func TestLoggingTransmitterLogsTheCount(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	tr := &LoggingTransmitter{Lggr: logger.NewWithCores(core)}

	require.NoError(t, tr.Transmit(t.Context(), ocrtypes.ConfigDigest{}, 7,
		ocr3types.ReportWithInfo[ReportInfo]{
			Report: binary.BigEndian.AppendUint64(nil, 3),
			Info:   ReportInfo{},
		}, []ocrtypes.AttributedOnchainSignature{{Signer: commontypes.OracleID(1)}, {Signer: commontypes.OracleID(2)}}))

	entries := logs.FilterMessage("Transmitting the counter's report").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	assert.Equal(t, uint64(7), fields["seqNr"])
	assert.Equal(t, uint64(3), fields["count"])
	assert.Equal(t, int64(2), fields["signatures"])

	account, err := tr.FromAccount(context.Background())
	require.NoError(t, err)
	assert.Empty(t, account)
}
