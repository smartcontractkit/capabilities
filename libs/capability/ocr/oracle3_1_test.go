package ocr

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	libocr "github.com/smartcontractkit/libocr/offchainreporting2plus"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

// TestEmbeddedOracles3_1ReachConsensus runs OCR 3.1 oracles on the in-process network. Their plugin sends blobs, which
// travel as requests and responses, and keeps a counter in its key value state, which is in Pebble.
func TestEmbeddedOracles3_1ReachConsensus(t *testing.T) {
	t.Parallel()
	inproc := newNetwork()
	oracles := testOracles3_1ReachConsensus(t, func(id int) Network {
		network, err := embeddedNetwork(inproc, id)
		require.NoError(t, err)
		return network
	})

	for _, oracle := range oracles {
		dir := oracle.(*dirOracle).dir
		require.DirExists(t, dir)
		require.NoError(t, oracle.Close())
		assert.NoDirExists(t, dir, "Close removes the oracle's key value database")
	}
}

// testOracles3_1ReachConsensus runs a DON of testInstances OCR 3.1 oracles, each over the networking network returns
// for it, until every one transmits a count it read from its state. The oracles are closed when the test ends.
func testOracles3_1ReachConsensus(t *testing.T, network func(id int) Network) []libocr.Oracle {
	t.Helper()
	reg := testRegistry3_1(t)
	transmitted := make(chan transmission, 100)
	oracles := make([]libocr.Oracle, testInstances)
	for id := range testInstances {
		lggr := logger.Test(t)
		oracle, err := NewRegistryOracle3_1(t.Context(), libocr.OCR3_1OracleArgs2[echoInfo]{
			LocalConfig:            testLocalConfig(),
			ReportingPluginFactory: counterPluginFactory{},
			ContractTransmitter:    &recordingTransmitter{id: id, transmitted: transmitted},
			Database:               NewMemoryDB(fmt.Sprint(id), lggr),
			Logger:                 logger.NewOCRWrapper(lggr, true, func(string) {}),
			MetricsRegisterer:      prometheus.NewRegistry(),
		}, network(id), testEmbeddedClient(t, id), reg, "test@1.0.0", 0)
		require.NoError(t, err)
		require.NoError(t, oracle.Start())
		// Closing an oracle the test already closed only errors.
		t.Cleanup(func() { _ = oracle.Close() })
		oracles[id] = oracle
	}

	counted := map[int]bool{}
	timeout := time.After(30 * time.Second)
	for len(counted) < testInstances {
		select {
		case tr := <-transmitted:
			require.Len(t, tr.report, 8)
			assert.GreaterOrEqual(t, tr.signatures, 2, "a report is attested by more than f oracles")
			// The count is the number of state transitions, so a count above one was read from the state.
			if binary.BigEndian.Uint64(tr.report) > 1 {
				counted[tr.id] = true
			}
		case <-timeout:
			require.FailNow(t, "timed out waiting for every instance to transmit a count read from its state",
				"counted: %v", counted)
		}
	}

	return oracles
}

func TestNewRegistryOracle3_1NeedsOCR31Networking(t *testing.T) {
	t.Parallel()
	_, err := NewRegistryOracle3_1(t.Context(), libocr.OCR3_1OracleArgs2[echoInfo]{}, Network{},
		testEmbeddedClient(t, 0), testRegistry3_1(t), "test@1.0.0", 0)
	require.ErrorContains(t, err, "no OCR 3.1 networking")
}

func TestNewRegistryOracle3_1NeedsTheConfig(t *testing.T) {
	t.Parallel()
	network, err := embeddedNetwork(newNetwork(), 0)
	require.NoError(t, err)
	config, err := embeddedConfig(testInstances)
	require.NoError(t, err)

	_, err = NewRegistryOracle3_1(t.Context(), libocr.OCR3_1OracleArgs2[echoInfo]{}, network, testEmbeddedClient(t, 0),
		&fakeRegistry{configs: map[string]ocrtypes.ContractConfig{capabilitiespb.OCR3ConfigDefaultKey: config}}, "test@1.0.0", 0)
	require.ErrorContains(t, err, "no OCR config with key "+ocr3_1ConfigKey, "an OCR3 config is not enough")
}

// testRegistry3_1 holds the OCR3 and OCR 3.1 configs of an embedded run of testInstances.
func testRegistry3_1(t *testing.T) *fakeRegistry {
	t.Helper()
	config, err := embeddedConfig(testInstances)
	require.NoError(t, err)
	config3_1, err := embeddedConfig3_1(testInstances)
	require.NoError(t, err)
	return &fakeRegistry{configs: map[string]ocrtypes.ContractConfig{
		capabilitiespb.OCR3ConfigDefaultKey: config, ocr3_1ConfigKey: config3_1}}
}

var (
	counterKey  = []byte("count")
	counterBlob = []byte("blob")
)

type counterPluginFactory struct{}

func (counterPluginFactory) NewReportingPlugin(_ context.Context, config ocr3types.ReportingPluginConfig,
	_ ocr3_1types.BlobBroadcastFetcher) (ocr3_1types.ReportingPlugin[echoInfo], ocr3_1types.ReportingPluginInfo, error) {
	return counterPlugin{}, ocr3_1types.ReportingPluginInfo1{
		Name: "counter",
		Limits: ocr3_1types.ReportingPluginLimits{
			MaxObservationBytes:                             ocr3_1types.BlobHandleMarshalledBytesUpperBound(config.N, config.F),
			MaxReportsPlusPrecursorBytes:                    8,
			MaxReportBytes:                                  8,
			MaxReportCount:                                  1,
			MaxKeyValueModifiedKeys:                         1,
			MaxKeyValueModifiedKeysPlusValuesBytes:          len(counterKey) + 8,
			MaxBlobPayloadBytes:                             len(counterBlob),
			MaxPerOracleUnexpiredBlobCumulativePayloadBytes: 100 * len(counterBlob),
			MaxPerOracleUnexpiredBlobCount:                  100,
		},
	}, nil
}

// counterPlugin observes a blob, which every oracle fetches, and reports how many state transitions it has made.
type counterPlugin struct{}

func (counterPlugin) Query(context.Context, uint64, ocr3_1types.KeyValueStateReader, ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Query, error) {
	return nil, nil
}

func (counterPlugin) Observation(ctx context.Context, seqNr uint64, _ ocrtypes.AttributedQuery,
	_ ocr3_1types.KeyValueStateReader, blobs ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Observation, error) {
	handle, err := blobs.BroadcastBlob(ctx, counterBlob, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: seqNr + 2})
	if err != nil {
		return nil, err
	}

	return handle.MarshalBinary()
}

func (counterPlugin) ValidateObservation(ctx context.Context, _ uint64, _ ocrtypes.AttributedQuery,
	ao ocrtypes.AttributedObservation, _ ocr3_1types.KeyValueStateReader, blobs ocr3_1types.BlobFetcher) error {
	var handle ocr3_1types.BlobHandle
	if err := handle.UnmarshalBinary(ao.Observation); err != nil {
		return err
	}

	payload, err := blobs.FetchBlob(ctx, handle)
	if err != nil {
		return err
	}

	if !bytes.Equal(payload, counterBlob) {
		return fmt.Errorf("blob is %q, not %q", payload, counterBlob)
	}

	return nil
}

func (counterPlugin) ObservationQuorum(_ context.Context, _ uint64, _ ocrtypes.AttributedQuery,
	aos []ocrtypes.AttributedObservation, _ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobFetcher) (bool, error) {
	return len(aos) >= 3, nil
}

func (counterPlugin) StateTransition(_ context.Context, _ uint64, _ ocrtypes.AttributedQuery,
	_ []ocrtypes.AttributedObservation, state ocr3_1types.KeyValueStateReadWriter, _ ocr3_1types.BlobFetcher) (ocr3_1types.ReportsPlusPrecursor, error) {
	value, err := state.Read(counterKey)
	if err != nil {
		return nil, err
	}

	var count uint64
	if value != nil {
		if len(value) != 8 {
			return nil, errors.New("the stored count is not 8 bytes")
		}

		count = binary.BigEndian.Uint64(value)
	}

	next := binary.BigEndian.AppendUint64(nil, count+1)
	if err = state.Write(counterKey, next); err != nil {
		return nil, err
	}

	return next, nil
}

func (counterPlugin) Committed(context.Context, uint64, ocr3_1types.KeyValueStateReader) error {
	return nil
}

func (counterPlugin) Reports(_ context.Context, _ uint64, precursor ocr3_1types.ReportsPlusPrecursor) ([]ocr3types.ReportPlus[echoInfo], error) {
	return []ocr3types.ReportPlus[echoInfo]{{ReportWithInfo: ocr3types.ReportWithInfo[echoInfo]{
		Report: ocrtypes.Report(precursor),
		Info:   echoInfo{keyBundle: "evm", value: "count"},
	}}}, nil
}

func (counterPlugin) ShouldAcceptAttestedReport(context.Context, uint64, ocr3types.ReportWithInfo[echoInfo]) (bool, error) {
	return true, nil
}

func (counterPlugin) ShouldTransmitAcceptedReport(context.Context, uint64, ocr3types.ReportWithInfo[echoInfo]) (bool, error) {
	return true, nil
}

func (counterPlugin) Close() error { return nil }
