package service

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/samber/do/v2"

	libocr "github.com/smartcontractkit/libocr/offchainreporting2plus"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/capabilities/internalcapabilities/storage/protos"
	"github.com/smartcontractkit/capabilities/libs/capability"
	_ "github.com/smartcontractkit/capabilities/libs/capability/keystore" // provides keystoreocr.Client
	keystoreocr "github.com/smartcontractkit/capabilities/libs/capability/keystore/ocr"
	"github.com/smartcontractkit/capabilities/libs/capability/ocr"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
)

// ConfigNamespace is the namespace the storage capability's Config is set under.
const ConfigNamespace = "storage"

// Config is how the node operator configures the storage capability.
type Config struct{}

// init provides Config however the capability is run, so whoever embeds it gets its defaults without providing it.
func init() {
	capability.Injectors.MustProvideConfig(ConfigNamespace, &Config{})
}

var _ capability.Capability = (*protos.ClientServer)(nil)

// New builds the storage capability from what the run provides, for capability.Run. It runs only in embed mode, because
// only an embedded run has OCR 3.1 networking.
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

type oracleArgs = libocr.OCR3_1OracleArgs2[reportInfo]

type newOracleFunc = func(context.Context, oracleArgs) (libocr.Oracle, error)

func newRegistryOracle(i do.Injector) (newOracleFunc, error) {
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

	capCfg, err := do.Invoke[capability.CapabilitiesConfig](i)
	if err != nil {
		return nil, err
	}

	return func(ctx context.Context, args oracleArgs) (libocr.Oracle, error) {
		return ocr.NewRegistryOracle3_1(ctx, args, network, keystore, reg, protos.ClientID, capCfg.CapabilityDonID)
	}, nil
}

// service implements the storage capability. Its data is in the key value state of its reporting plugin.
type service struct {
	services.Service
	lggr      logger.Logger
	cfg       Config
	newOracle newOracleFunc
	oracle    libocr.Oracle
	pending   *pendingRequests
}

var _ protos.ClientCapability = (*service)(nil)

func newService(lggr logger.Logger, cfg Config, newOracle newOracleFunc) *service {
	s := &service{lggr: logger.Named(lggr, "Storage"), cfg: cfg, newOracle: newOracle, pending: newPendingRequests()}
	s.Service = services.Config{Name: "Client", Start: s.start, Close: s.close}.NewService(lggr)
	return s
}

func (s *service) start(ctx context.Context) error {
	oracle, err := s.newOracle(ctx, oracleArgs{
		LocalConfig: ocrtypes.LocalConfig{
			BlockchainTimeout:                  20 * time.Second,
			ContractConfigConfirmations:        1,
			ContractTransmitterTransmitTimeout: time.Minute,
			DatabaseTimeout:                    10 * time.Second,
			ContractConfigLoadTimeout:          time.Minute,
			DefaultMaxDurationInitialization:   time.Minute,
		},
		ReportingPluginFactory: pluginFactory{pending: s.pending},
		ContractTransmitter:    transmitter{pending: s.pending},
		Database:               ocr.NewMemoryDB(s.lggr.Name(), s.lggr),
		Logger:                 logger.NewOCRWrapper(s.lggr, true, func(string) {}),
		MetricsRegisterer:      prometheus.DefaultRegisterer,
	})
	if err != nil {
		return fmt.Errorf("failed to create the oracle: %w", err)
	}

	if err = oracle.Start(); err != nil {
		return fmt.Errorf("failed to start the oracle: %w", err)
	}

	s.oracle = oracle
	return nil
}

func (s *service) close() error { return s.oracle.Close() }

func (s *service) Description() string {
	return "The storage capability"
}

// Upsert stores the value under the key, replacing any value it has.
func (s *service) Upsert(ctx context.Context, metadata capabilities.RequestMetadata, input *protos.UpsertRequest) (*capabilities.ResponseAndMetadata[*protos.UpsertReply], caperrors.Error) {
	if _, err := s.pending.do(ctx, request{ID: requestID(metadata), Upsert: true, Key: input.Key, Value: input.Value}); err != nil {
		return nil, caperrors.NewPublicSystemError(err, caperrors.Canceled)
	}

	return &capabilities.ResponseAndMetadata[*protos.UpsertReply]{Response: &protos.UpsertReply{}}, nil
}

func (s *service) Get(ctx context.Context, metadata capabilities.RequestMetadata, input *protos.GetRequest) (*capabilities.ResponseAndMetadata[*protos.GetReply], caperrors.Error) {
	resp, err := s.pending.do(ctx, request{ID: requestID(metadata), Key: input.Key})
	if err != nil {
		return nil, caperrors.NewPublicSystemError(err, caperrors.Canceled)
	}

	return &capabilities.ResponseAndMetadata[*protos.GetReply]{Response: &protos.GetReply{Value: resp.Value, Found: resp.Found}}, nil
}

// requestID is the same on every instance, so the plugin matches their copies of one request.
func requestID(metadata capabilities.RequestMetadata) string {
	return metadata.WorkflowExecutionID + "/" + metadata.ReferenceID
}
