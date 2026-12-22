package service

import (
	"context"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"github.com/smartcontractkit/libocr/quorumhelper"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

type reportInfo struct{}

func (reportInfo) KeyBundle() string { return string(corekeys.EVM) }

type pluginFactory struct {
	lggr logger.Logger
}

var _ ocr3_1types.ReportingPluginFactory[reportInfo] = pluginFactory{}

func (f pluginFactory) NewReportingPlugin(_ context.Context, config ocr3types.ReportingPluginConfig,
	_ ocr3_1types.BlobBroadcastFetcher) (ocr3_1types.ReportingPlugin[reportInfo], ocr3_1types.ReportingPluginInfo, error) {
	// The limits are zero because the stub sends, stores and reports nothing.
	return &plugin{lggr: logger.Named(f.lggr, "Plugin"), n: config.N, f: config.F}, ocr3_1types.ReportingPluginInfo1{Name: "storage"}, nil
}

// plugin is a stub: its rounds reach consensus on nothing.
// TODO: replace it with what the capability does.
type plugin struct {
	lggr logger.Logger
	n, f int
}

var _ ocr3_1types.ReportingPlugin[reportInfo] = (*plugin)(nil)

func (p *plugin) Query(context.Context, uint64, ocr3_1types.KeyValueStateReader, ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Query, error) {
	return nil, nil
}

func (p *plugin) Observation(context.Context, uint64, ocrtypes.AttributedQuery, ocr3_1types.KeyValueStateReader,
	ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Observation, error) {
	return nil, nil
}

func (p *plugin) ValidateObservation(context.Context, uint64, ocrtypes.AttributedQuery, ocrtypes.AttributedObservation,
	ocr3_1types.KeyValueStateReader, ocr3_1types.BlobFetcher) error {
	return nil
}

func (p *plugin) ObservationQuorum(_ context.Context, _ uint64, _ ocrtypes.AttributedQuery, aos []ocrtypes.AttributedObservation,
	_ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobFetcher) (bool, error) {
	return quorumhelper.ObservationCountReachesObservationQuorum(quorumhelper.QuorumTwoFPlusOne, p.n, p.f, aos), nil
}

func (p *plugin) StateTransition(context.Context, uint64, ocrtypes.AttributedQuery, []ocrtypes.AttributedObservation,
	ocr3_1types.KeyValueStateReadWriter, ocr3_1types.BlobFetcher) (ocr3_1types.ReportsPlusPrecursor, error) {
	return nil, nil
}

func (p *plugin) Committed(_ context.Context, seqNr uint64, _ ocr3_1types.KeyValueStateReader) error {
	p.lggr.Debugw("Committed", "seqNr", seqNr)
	return nil
}

func (p *plugin) Reports(context.Context, uint64, ocr3_1types.ReportsPlusPrecursor) ([]ocr3types.ReportPlus[reportInfo], error) {
	return nil, nil
}

func (p *plugin) ShouldAcceptAttestedReport(context.Context, uint64, ocr3types.ReportWithInfo[reportInfo]) (bool, error) {
	return false, nil
}

func (p *plugin) ShouldTransmitAcceptedReport(context.Context, uint64, ocr3types.ReportWithInfo[reportInfo]) (bool, error) {
	return false, nil
}

func (p *plugin) Close() error { return nil }

// transmitter has nothing to transmit, because plugin makes no reports. The oracle fills in its account.
type transmitter struct{}

var _ ocr3types.ContractTransmitter[reportInfo] = transmitter{}

func (transmitter) Transmit(context.Context, ocrtypes.ConfigDigest, uint64, ocr3types.ReportWithInfo[reportInfo],
	[]ocrtypes.AttributedOnchainSignature) error {
	return nil
}

func (transmitter) FromAccount(context.Context) (ocrtypes.Account, error) { return "", nil }
