// Package plugin31 is a demo OCR 3.1 reporting plugin, which counts rounds in its replicated state, so an OCR 3.1 oracle
// can be seen running in a capability's own process.
package plugin31

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"

	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"github.com/smartcontractkit/libocr/quorumhelper"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

// countKey is the key of the count in the plugin's replicated key value state.
var countKey = []byte("count")

// observation is what every oracle observes. The count is in the replicated state, so the observation carries nothing.
var observation = []byte("count")

// Factory makes counter plugins, each reporting a count that goes up by one every round.
type Factory struct{}

func (Factory) NewReportingPlugin(_ context.Context, config ocr3types.ReportingPluginConfig,
	_ ocr3_1types.BlobBroadcastFetcher) (ocr3_1types.ReportingPlugin[ReportInfo], ocr3_1types.ReportingPluginInfo, error) {
	return counterPlugin{n: config.N, f: config.F}, ocr3_1types.ReportingPluginInfo1{
		Name: "counter",
		Limits: ocr3_1types.ReportingPluginLimits{
			MaxObservationBytes:                    len(observation),
			MaxReportsPlusPrecursorBytes:           8,
			MaxReportBytes:                         8,
			MaxReportCount:                         1,
			MaxKeyValueModifiedKeys:                1,
			MaxKeyValueModifiedKeysPlusValuesBytes: len(countKey) + 8,
		},
	}, nil
}

// counterPlugin keeps a count in its replicated key value state, which goes up by one every round, and reports it.
type counterPlugin struct {
	n int
	f int
}

func (counterPlugin) Query(context.Context, uint64, ocr3_1types.KeyValueStateReader,
	ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Query, error) {
	return nil, nil
}

func (counterPlugin) Observation(context.Context, uint64, ocrtypes.AttributedQuery, ocr3_1types.KeyValueStateReader,
	ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Observation, error) {
	return observation, nil
}

func (counterPlugin) ValidateObservation(_ context.Context, _ uint64, _ ocrtypes.AttributedQuery,
	ao ocrtypes.AttributedObservation, _ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobFetcher) error {
	if !bytes.Equal(ao.Observation, observation) {
		return errors.New("the observation is not the counter's")
	}

	return nil
}

func (p counterPlugin) ObservationQuorum(_ context.Context, _ uint64, _ ocrtypes.AttributedQuery,
	aos []ocrtypes.AttributedObservation, _ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobFetcher) (bool, error) {
	return quorumhelper.ObservationCountReachesObservationQuorum(quorumhelper.QuorumTwoFPlusOne, p.n, p.f, aos), nil
}

func (counterPlugin) StateTransition(_ context.Context, _ uint64, _ ocrtypes.AttributedQuery,
	_ []ocrtypes.AttributedObservation, state ocr3_1types.KeyValueStateReadWriter,
	_ ocr3_1types.BlobFetcher) (ocr3_1types.ReportsPlusPrecursor, error) {
	count, err := readCount(state)
	if err != nil {
		return nil, err
	}

	next := binary.BigEndian.AppendUint64(nil, count+1)
	if err = state.Write(countKey, next); err != nil {
		return nil, err
	}

	return next, nil
}

func (counterPlugin) Committed(context.Context, uint64, ocr3_1types.KeyValueStateReader) error {
	return nil
}

func (counterPlugin) Reports(_ context.Context, _ uint64,
	precursor ocr3_1types.ReportsPlusPrecursor) ([]ocr3types.ReportPlus[ReportInfo], error) {
	return []ocr3types.ReportPlus[ReportInfo]{{ReportWithInfo: ocr3types.ReportWithInfo[ReportInfo]{
		Report: ocrtypes.Report(precursor),
		Info:   ReportInfo{},
	}}}, nil
}

func (counterPlugin) ShouldAcceptAttestedReport(context.Context, uint64,
	ocr3types.ReportWithInfo[ReportInfo]) (bool, error) {
	return true, nil
}

func (counterPlugin) ShouldTransmitAcceptedReport(context.Context, uint64,
	ocr3types.ReportWithInfo[ReportInfo]) (bool, error) {
	return true, nil
}

func (counterPlugin) Close() error { return nil }

// readCount is the count in state, which is unset before the first round.
func readCount(state ocr3_1types.KeyValueStateReader) (uint64, error) {
	value, err := state.Read(countKey)
	if err != nil {
		return 0, err
	}

	if value == nil {
		return 0, nil
	}

	if len(value) != 8 {
		return 0, errors.New("the stored count is not 8 bytes")
	}

	return binary.BigEndian.Uint64(value), nil
}

// ReportInfo is the info of a counter report, signed with the evm key bundle every node has.
type ReportInfo struct{}

func (ReportInfo) KeyBundle() string { return "evm" }

// LoggingTransmitter logs every report the oracle transmits, and tells OnTransmit when it is set.
type LoggingTransmitter struct {
	Lggr       logger.Logger
	OnTransmit func(seqNr, count uint64, signatures int)
}

func (t *LoggingTransmitter) Transmit(_ context.Context, _ ocrtypes.ConfigDigest, seqNr uint64,
	report ocr3types.ReportWithInfo[ReportInfo], sigs []ocrtypes.AttributedOnchainSignature) error {
	var count uint64
	if len(report.Report) == 8 {
		count = binary.BigEndian.Uint64(report.Report)
	}

	t.Lggr.Infow("Transmitting the counter's report", "seqNr", seqNr, "count", count,
		"signatures", len(sigs), "signers", signers(sigs))
	if t.OnTransmit != nil {
		t.OnTransmit(seqNr, count, len(sigs))
	}

	return nil
}

func (t *LoggingTransmitter) FromAccount(context.Context) (ocrtypes.Account, error) {
	return "", nil
}

func signers(sigs []ocrtypes.AttributedOnchainSignature) []commontypes.OracleID {
	signers := make([]commontypes.OracleID, len(sigs))
	for i, sig := range sigs {
		signers[i] = sig.Signer
	}

	return signers
}
