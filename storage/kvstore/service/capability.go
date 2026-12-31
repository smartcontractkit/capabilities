package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"time"

	"github.com/samber/do/v2"
	libocr "github.com/smartcontractkit/libocr/offchainreporting2plus"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/capabilities/libs/capability"
	"github.com/smartcontractkit/capabilities/libs/capability/ocr"
	"github.com/smartcontractkit/capabilities/storage/kvstore/protos"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"

	_ "github.com/smartcontractkit/capabilities/libs/capability/keystore" // provides keystoreocr.Client
	keystoreocr "github.com/smartcontractkit/capabilities/libs/capability/keystore/ocr"
)

// ConfigNamespace is the namespace the kvstore capability's Config is set under.
const ConfigNamespace = "kvstore"

// Config is how the node operator configures the kvstore capability.
type Config struct {
	// Dir is the directory the store persists to, which the node operator must set.
	Dir string
}

// init provides Config however the capability is run, so whoever embeds it gets its defaults without providing it.
func init() {
	capability.Injectors.MustProvideConfig(ConfigNamespace, &Config{})
}

var _ capability.Capability = (*protos.ClientServer)(nil)

// New builds the kvstore capability from what the run provides, for capability.Run.
func New(i do.Injector) (*protos.ClientServer, error) {
	lggr, err := do.Invoke[logger.Logger](i)
	if err != nil {
		return nil, err
	}

	cfg, err := do.Invoke[*Config](i)
	if err != nil {
		return nil, err
	}

	newOracle, err := newRegistryOracle(i)
	if err != nil {
		return nil, err
	}

	return protos.NewClientServer(newService(lggr, *cfg, newOracle)), nil
}

// NewOracle makes the kvstore oracle from the args the capability fills in.
type NewOracle = func(context.Context, libocr.OCR3OracleArgs2[reportInfo]) (libocr.Oracle, error)

// newRegistryOracle makes the kvstore oracle the way the node's own are made, over the node's networking, keystore and
// registry.
func newRegistryOracle(i do.Injector) (NewOracle, error) {
	network, err := do.Invoke[ocr.Network](i)
	if err != nil {
		return nil, err
	}

	keystore, err := do.Invoke[keystoreocr.Client](i)
	if err != nil {
		return nil, err
	}

	reg, err := do.Invoke[registry.CapabilitiesRegistry](i)
	if err != nil {
		return nil, err
	}

	capabilitiesConfig, err := do.Invoke[capability.CapabilitiesConfig](i)
	if err != nil {
		return nil, err
	}

	return func(ctx context.Context, args libocr.OCR3OracleArgs2[reportInfo]) (libocr.Oracle, error) {
		return ocr.NewRegistryOracle(ctx, args, network, keystore, reg, protos.ClientID, capabilitiesConfig.CapabilityDonID)
	}, nil
}

// service implements the kvstore capability: a key value store whose writes every node of the DON agrees on with OCR,
// and which it persists to disk.
type service struct {
	services.Service
	lggr      logger.Logger
	cfg       Config
	store     *store
	pending   *pending
	newOracle NewOracle
	oracle    libocr.Oracle
}

var _ protos.ClientCapability = (*service)(nil)

func newService(lggr logger.Logger, cfg Config, newOracle NewOracle) *service {
	st := newStore(cfg.Dir)
	pw := newPending()
	s := &service{lggr: lggr, cfg: cfg, store: st, pending: pw, newOracle: newOracle}
	s.Service = services.Config{
		Name:  "KVStore",
		Start: s.start,
		Close: s.close,
	}.NewService(lggr)
	return s
}

func (s *service) Description() string {
	return "A key value store the nodes of the DON agree on with OCR"
}

// start makes the oracle and starts it.
func (s *service) start(ctx context.Context) error {
	if s.cfg.Dir == "" {
		return fmt.Errorf("kvstore config requires a directory to store to")
	}
	if err := os.MkdirAll(s.cfg.Dir, 0o755); err != nil {
		return fmt.Errorf("failed to make the store's directory: %w", err)
	}
	if err := s.store.open(); err != nil {
		return fmt.Errorf("failed to open the store: %w", err)
	}

	// These values set to the maximum permitted, response time for config update is not critical
	localOcrConfig := ocrtypes.LocalConfig{
		BlockchainTimeout:                  time.Second * 20,
		ContractConfigTrackerPollInterval:  time.Second * 60,
		ContractConfigConfirmations:        1,
		ContractTransmitterTransmitTimeout: time.Second * 60,
		DatabaseTimeout:                    time.Second * 10,
		ContractConfigLoadTimeout:          time.Second * 60,
		DefaultMaxDurationInitialization:   time.Second * 60,
	}

	oracle, err := s.newOracle(ctx, libocr.OCR3OracleArgs2[reportInfo]{
		LocalConfig:            localOcrConfig,
		ReportingPluginFactory: newFactory(s.lggr, s.store, s.pending),
		ContractTransmitter:    newTransmitter(s.lggr, s.store, s.pending),
		Database:               ocr.NewMemoryDB(s.Name(), s.lggr),
		Logger:                 logger.NewOCRWrapper(s.lggr, true, func(string) {}),
	})
	if err != nil {
		return fmt.Errorf("failed to make the kvstore oracle: %w", err)
	}

	if err = oracle.Start(); err != nil {
		return fmt.Errorf("failed to start the kvstore oracle: %w", err)
	}

	s.oracle = oracle
	return nil
}

func (s *service) close() error {
	if s.oracle == nil {
		return nil
	}

	err := s.oracle.Close()
	s.oracle = nil
	return err
}

// Get is the stored key's value, whether it was found, and its metadata.
func (s *service) Get(_ context.Context, _ capabilities.RequestMetadata, input *protos.GetRequest) (*capabilities.ResponseAndMetadata[*protos.GetReply], caperrors.Error) {
	e, ok := s.store.get(input.Key)
	reply := &protos.GetReply{Found: ok, Value: e.Value}
	if ok {
		reply.Metadata = &protos.Metadata{Version: e.Version}
	}

	return &capabilities.ResponseAndMetadata[*protos.GetReply]{Response: reply}, nil
}

// Upsert sets key's value, whether it is stored or not, and reports done.
func (s *service) Upsert(ctx context.Context, metadata capabilities.RequestMetadata, input *protos.WriteRequest) (*capabilities.ResponseAndMetadata[*protos.Done], caperrors.Error) {
	return s.write(ctx, metadata, opUpsert, input)
}

// Update sets key's value when it is stored, and reports done.
func (s *service) Update(ctx context.Context, metadata capabilities.RequestMetadata, input *protos.WriteRequest) (*capabilities.ResponseAndMetadata[*protos.Done], caperrors.Error) {
	return s.write(ctx, metadata, opUpdate, input)
}

// Delete removes key, and reports done.
func (s *service) Delete(ctx context.Context, metadata capabilities.RequestMetadata, input *protos.GetRequest) (*capabilities.ResponseAndMetadata[*protos.Done], caperrors.Error) {
	return s.write(ctx, metadata, opDelete, &protos.WriteRequest{Key: input.Key})
}

// write sends the write to the DON and waits for the report that applies it, which every node answers with done.
func (s *service) write(ctx context.Context, metadata capabilities.RequestMetadata, op op, input *protos.WriteRequest) (*capabilities.ResponseAndMetadata[*protos.Done], caperrors.Error) {
	w := write{
		Op:             op,
		Key:            input.Key,
		Value:          input.Value,
		IfMatchVersion: input.IfMatchVersion,
	}
	w.RequestID = requestID(metadata, w)

	// Every node holds the same store, so the write is checked here as it is applied: if it cannot apply, no node
	// applies it, and the caller is told before a round is held.
	if err := s.check(w); err != nil {
		return nil, caperrors.NewPublicUserError(err, caperrors.FailedPrecondition)
	}

	if err := s.send(ctx, w); err != nil {
		return nil, caperrors.NewPublicSystemError(err, caperrors.Internal)
	}

	return &capabilities.ResponseAndMetadata[*protos.Done]{
		Response: &protos.Done{Status: "done"},
	}, nil
}

// check is whether the write can apply to the store as this node holds it.
func (s *service) check(w write) error {
	e, ok := s.store.get(w.Key)
	if w.IfMatchVersion != 0 && (!ok || e.Version != w.IfMatchVersion) {
		have := uint64(0)
		if ok {
			have = e.Version
		}

		return fmt.Errorf("version mismatch for key %q: have version %d, ifMatch version %d", w.Key, have, w.IfMatchVersion)
	}

	if w.Op == opUpdate || w.Op == opDelete {
		if !ok {
			return fmt.Errorf("key %q is not stored", w.Key)
		}
	}

	return nil
}

// requestID is the write's identity in the DON's agreement. It is derived from the request and the write, so every
// node queues the same write under the same ID, and no two writes of a workflow are confused with each other.
func requestID(metadata capabilities.RequestMetadata, w write) string {
	summary := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d/%s/%s/%s/%s/%d",
		metadata.WorkflowID, metadata.WorkflowExecutionID, metadata.WorkflowDonID, metadata.ReferenceID,
		w.Op, w.Key, w.Value, w.IfMatchVersion)))
	return fmt.Sprintf("%s/%s/%x", metadata.WorkflowExecutionID, metadata.ReferenceID, summary)
}

// send queues the write for the reporting plugin to agree on, and waits for the report that applies it.
func (s *service) send(ctx context.Context, w write) error {
	pw := s.pending.add(w)
	defer s.pending.take(w.RequestID) // The transmitter may have taken it, which is harmless.

	select {
	case err := <-pw.response:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
