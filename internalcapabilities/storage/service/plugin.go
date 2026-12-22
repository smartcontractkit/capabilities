package service

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"github.com/smartcontractkit/libocr/quorumhelper"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys"
)

type reportInfo struct{}

func (reportInfo) KeyBundle() string { return string(corekeys.EVM) }

type pluginFactory struct {
	pending *pendingRequests
}

var _ ocr3_1types.ReportingPluginFactory[reportInfo] = pluginFactory{}

func (f pluginFactory) NewReportingPlugin(_ context.Context, config ocr3types.ReportingPluginConfig,
	_ ocr3_1types.BlobBroadcastFetcher) (ocr3_1types.ReportingPlugin[reportInfo], ocr3_1types.ReportingPluginInfo, error) {
	return &plugin{pending: f.pending, n: config.N, f: config.F}, ocr3_1types.ReportingPluginInfo1{
		Name: "storage",
		Limits: ocr3_1types.ReportingPluginLimits{
			MaxObservationBytes:                    ocr3_1types.MaxMaxObservationBytes,
			MaxReportsPlusPrecursorBytes:           ocr3_1types.MaxMaxReportsPlusPrecursorBytes,
			MaxReportBytes:                         ocr3_1types.MaxMaxReportBytes,
			MaxReportCount:                         1,
			MaxKeyValueModifiedKeys:                ocr3_1types.MaxMaxKeyValueModifiedKeys,
			MaxKeyValueModifiedKeysPlusValuesBytes: ocr3_1types.MaxMaxKeyValueModifiedKeysPlusValuesBytes,
		},
	}, nil
}

// plugin applies the requests its oracles observe to the key value state, and reports the responses.
// TODO: it trusts every oracle, so one oracle can write what it wants. It also does not limit how much a round observes.
type plugin struct {
	pending *pendingRequests
	n, f    int
}

var _ ocr3_1types.ReportingPlugin[reportInfo] = (*plugin)(nil)

func (p *plugin) Query(context.Context, uint64, ocr3_1types.KeyValueStateReader, ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Query, error) {
	return nil, nil
}

func (p *plugin) Observation(context.Context, uint64, ocrtypes.AttributedQuery, ocr3_1types.KeyValueStateReader,
	ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Observation, error) {
	return json.Marshal(p.pending.all())
}

func (p *plugin) ValidateObservation(context.Context, uint64, ocrtypes.AttributedQuery, ocrtypes.AttributedObservation,
	ocr3_1types.KeyValueStateReader, ocr3_1types.BlobFetcher) error {
	return nil
}

func (p *plugin) ObservationQuorum(_ context.Context, _ uint64, _ ocrtypes.AttributedQuery, aos []ocrtypes.AttributedObservation,
	_ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobFetcher) (bool, error) {
	return quorumhelper.ObservationCountReachesObservationQuorum(quorumhelper.QuorumTwoFPlusOne, p.n, p.f, aos), nil
}

func (p *plugin) StateTransition(_ context.Context, _ uint64, _ ocrtypes.AttributedQuery, aos []ocrtypes.AttributedObservation,
	state ocr3_1types.KeyValueStateReadWriter, _ ocr3_1types.BlobFetcher) (ocr3_1types.ReportsPlusPrecursor, error) {
	requests := map[string]request{}
	for _, ao := range aos {
		var observed []request
		if err := json.Unmarshal(ao.Observation, &observed); err != nil {
			return nil, err
		}

		for _, r := range observed {
			requests[r.ID] = r
		}
	}

	if len(requests) == 0 {
		return nil, nil
	}

	// Every oracle must apply the requests in the same order.
	var responses []response
	for _, id := range slices.Sorted(maps.Keys(requests)) {
		resp, err := apply(state, requests[id])
		if err != nil {
			return nil, err
		}

		responses = append(responses, resp)
	}

	return json.Marshal(responses)
}

func apply(state ocr3_1types.KeyValueStateReadWriter, r request) (response, error) {
	if r.Upsert {
		return response{ID: r.ID}, state.Write([]byte(r.Key), r.Value)
	}

	value, err := state.Read([]byte(r.Key))
	return response{ID: r.ID, Value: value, Found: value != nil}, err
}

func (p *plugin) Committed(context.Context, uint64, ocr3_1types.KeyValueStateReader) error {
	return nil
}

func (p *plugin) Reports(_ context.Context, _ uint64, responses ocr3_1types.ReportsPlusPrecursor) ([]ocr3types.ReportPlus[reportInfo], error) {
	if len(responses) == 0 {
		return nil, nil
	}

	return []ocr3types.ReportPlus[reportInfo]{{
		ReportWithInfo: ocr3types.ReportWithInfo[reportInfo]{Report: ocrtypes.Report(responses)},
	}}, nil
}

func (p *plugin) ShouldAcceptAttestedReport(context.Context, uint64, ocr3types.ReportWithInfo[reportInfo]) (bool, error) {
	return true, nil
}

func (p *plugin) ShouldTransmitAcceptedReport(context.Context, uint64, ocr3types.ReportWithInfo[reportInfo]) (bool, error) {
	return true, nil
}

func (p *plugin) Close() error { return nil }

// transmitter answers this instance's pending requests from the report. The oracle fills in its account.
type transmitter struct {
	pending *pendingRequests
}

var _ ocr3types.ContractTransmitter[reportInfo] = transmitter{}

func (t transmitter) Transmit(_ context.Context, _ ocrtypes.ConfigDigest, _ uint64, report ocr3types.ReportWithInfo[reportInfo],
	_ []ocrtypes.AttributedOnchainSignature) error {
	var responses []response
	if err := json.Unmarshal(report.Report, &responses); err != nil {
		return err
	}

	t.pending.answer(responses)
	return nil
}

func (transmitter) FromAccount(context.Context) (ocrtypes.Account, error) { return "", nil }
