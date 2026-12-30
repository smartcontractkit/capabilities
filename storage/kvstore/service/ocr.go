package service

import (
	"context"
	"fmt"

	"github.com/smartcontractkit/libocr/offchainreporting2/types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	"github.com/smartcontractkit/libocr/quorumhelper"

	"github.com/smartcontractkit/capabilities/libs/capability/ocr"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

const (
	// keyBundleID is the node's key bundle the reports are signed with.
	keyBundleID = "evm"
	// maxPhaseBytes is the limit each of the plugin's query, observation, outcome and report obeys, and maxReportCount
	// the most reports a round may make.
	maxPhaseBytes  = int(ocr3types.MaxMaxObservationLength)
	maxReportCount = 10
)

// reportInfo is the report's info the OCR network needs: the node's key bundle that signs it.
type reportInfo struct{}

var _ ocr.ReportInfo = reportInfo{}

// KeyBundle is the node's key bundle that signs the report.
func (reportInfo) KeyBundle() string { return keyBundleID }

// factory makes the reporting plugin of each OCR config the oracle runs under.
type factory struct {
	lggr    logger.Logger
	store   *store
	pending *pending
}

var _ ocr3types.ReportingPluginFactory[reportInfo] = (*factory)(nil)

func newFactory(lggr logger.Logger, store *store, pending *pending) *factory {
	return &factory{lggr: logger.Named(lggr, "KVStoreReportingPluginFactory"), store: store, pending: pending}
}

func (f *factory) NewReportingPlugin(_ context.Context, config ocr3types.ReportingPluginConfig) (ocr3types.ReportingPlugin[reportInfo], ocr3types.ReportingPluginInfo, error) {
	return &plugin{factory: f, f: config.F, n: config.N}, ocr3types.ReportingPluginInfo{
		Name: "KVStore Reporting Plugin",
		Limits: ocr3types.ReportingPluginLimits{
			MaxQueryLength:       maxPhaseBytes,
			MaxObservationLength: maxPhaseBytes,
			MaxOutcomeLength:     maxPhaseBytes,
			MaxReportLength:      maxPhaseBytes,
			MaxReportCount:       maxReportCount,
		},
	}, nil
}

func (f *factory) Start(context.Context) error { return nil }

func (f *factory) Close() error { return nil }

func (f *factory) Name() string { return f.lggr.Name() }

func (f *factory) HealthReport() map[string]error { return map[string]error{f.Name(): nil} }

// plugin is the kvstore's reporting plugin. Each node observes the writes its callers wait for, and the DON agrees on
// the writes at least 2f+1 of them observe, as the report every node applies to its own store.
type plugin struct {
	*factory
	f int
	n int
}

var _ ocr3types.ReportingPlugin[reportInfo] = (*plugin)(nil)

func (p *plugin) Query(_ context.Context, _ ocr3types.OutcomeContext) (types.Query, error) {
	return nil, nil
}

// Observation is the writes this node's callers wait for.
func (p *plugin) Observation(_ context.Context, _ ocr3types.OutcomeContext, _ types.Query) (types.Observation, error) {
	return marshalWrites(p.pending.all())
}

// ValidateObservation accepts the observations of well formed writes, and a node that observed nothing.
func (p *plugin) ValidateObservation(_ context.Context, _ ocr3types.OutcomeContext, _ types.Query, ao types.AttributedObservation) error {
	if len(ao.Observation) == 0 {
		return nil
	}

	if _, err := unmarshalWrites(ao.Observation); err != nil {
		return err
	}

	return nil
}

// ObservationQuorum is whether enough nodes observe to hold a round.
func (p *plugin) ObservationQuorum(_ context.Context, _ ocr3types.OutcomeContext, _ types.Query, aos []types.AttributedObservation) (bool, error) {
	return quorumhelper.ObservationCountReachesObservationQuorum(quorumhelper.QuorumTwoFPlusOne, p.n, p.f, aos), nil
}

// Outcome is the writes at least 2f+1 nodes observe, or nothing when no set of writes has a quorum, which leaves the
// writes waiting for a later round.
func (p *plugin) Outcome(_ context.Context, _ ocr3types.OutcomeContext, _ types.Query, aos []types.AttributedObservation) (ocr3types.Outcome, error) {
	counts := map[string]int{}
	for _, ao := range aos {
		if len(ao.Observation) == 0 {
			continue
		}

		counts[string(ao.Observation)]++
	}

	for blob, count := range counts {
		if count >= 2*p.f+1 {
			return ocr3types.Outcome(blob), nil
		}
	}

	return nil, nil
}

// Reports is the report of the round: the writes the outcome agrees on, which every node applies to its own store.
func (p *plugin) Reports(_ context.Context, _ uint64, outcome ocr3types.Outcome) ([]ocr3types.ReportPlus[reportInfo], error) {
	if len(outcome) == 0 {
		return nil, nil
	}

	return []ocr3types.ReportPlus[reportInfo]{{
		ReportWithInfo: ocr3types.ReportWithInfo[reportInfo]{Report: types.Report(outcome), Info: reportInfo{}},
	}}, nil
}

func (p *plugin) ShouldAcceptAttestedReport(context.Context, uint64, ocr3types.ReportWithInfo[reportInfo]) (bool, error) {
	return true, nil
}

func (p *plugin) ShouldTransmitAcceptedReport(context.Context, uint64, ocr3types.ReportWithInfo[reportInfo]) (bool, error) {
	return true, nil
}

func (p *plugin) Close() error { return nil }

// transmitter is what the oracle "transmits" a report to, as there is no chain: it applies the report's writes to the
// node's store and resolves the calls waiting for them.
type transmitter struct {
	lggr    logger.Logger
	store   *store
	pending *pending
}

func newTransmitter(lggr logger.Logger, store *store, pending *pending) *transmitter {
	return &transmitter{lggr: logger.Named(lggr, "KVStoreTransmitter"), store: store, pending: pending}
}

func (t *transmitter) Transmit(_ context.Context, _ types.ConfigDigest, seqNr uint64, rwi ocr3types.ReportWithInfo[reportInfo], _ []types.AttributedOnchainSignature) error {
	ws, err := unmarshalWrites(rwi.Report)
	if err != nil {
		return err
	}

	t.lggr.Debugw("transmitting report", "writes", string(rwi.Report), "seqNr", seqNr)

	for _, w := range ws {
		// A write already applied, timed out or given up is not applied again.
		pw, ok := t.pending.take(w.RequestID)
		if !ok {
			t.lggr.Debugw("skipping a write that is not waiting", "requestID", w.RequestID, "op", w.Op, "value", string(w.Value))
			continue
		}

		if err := t.store.apply(w); err != nil {
			t.lggr.Errorw("failed to apply a write the DON agreed on", "requestID", w.RequestID, "err", err)
			pw.response <- fmt.Errorf("the DON failed to apply the write: %w", err)
			continue
		}

		pw.response <- nil
	}

	return nil
}

func (t *transmitter) FromAccount(context.Context) (types.Account, error) { return "", nil }
