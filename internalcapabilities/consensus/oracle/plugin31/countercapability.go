package plugin31

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/samber/do/v2"

	libocr "github.com/smartcontractkit/libocr/offchainreporting2plus"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/capabilities/libs/capability"
	_ "github.com/smartcontractkit/capabilities/libs/capability/keystore" // provides keystoreocr.Client
	keystoreocr "github.com/smartcontractkit/capabilities/libs/capability/keystore/ocr"
	"github.com/smartcontractkit/capabilities/libs/capability/ocr"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
)

// CounterID is the ID the Counter capability runs as.
const CounterID = "counter-ocr31@1.0.0"

// Counter is a demo capability that runs an OCR 3.1 oracle whose plugin reports a count that goes up by one every
// round, and whose transmitter logs every report, so a DON of it shows OCR 3.1 oracles reaching consensus in
// capabilities' own processes. It serves no methods.
type Counter struct {
	services.Service
	capabilities.ExecutableAndTriggerCapability

	lggr   logger.Logger
	oracle libocr.Oracle

	// Transmitted is the count of every report the oracle transmits, most useful as the count every instance's
	// plugin read from its replicated state, which is above one only once the round's state has come around.
	Transmitted <-chan uint64
}

// NewCounter builds the Counter capability from what the run provides.
func NewCounter(i do.Injector) (*Counter, error) {
	lggr, err := do.Invoke[logger.Logger](i)
	if err != nil {
		return nil, err
	}

	network, err := do.Invoke[ocr.Network](i)
	if err != nil {
		return nil, err
	}

	reg, err := do.Invoke[registry.CapabilitiesRegistry](i)
	if err != nil {
		return nil, err
	}

	keystore, err := do.Invoke[keystoreocr.Client](i)
	if err != nil {
		return nil, err
	}

	cfg, err := do.Invoke[capability.CapabilitiesConfig](i)
	if err != nil {
		return nil, err
	}

	transmitted := make(chan uint64, 100)
	oracle, err := ocr.NewRegistryOracle3_1(context.Background(), libocr.OCR3_1OracleArgs2[ReportInfo]{
		LocalConfig: ocrtypes.LocalConfig{
			BlockchainTimeout:                  20 * time.Second,
			ContractConfigTrackerPollInterval:  time.Minute,
			ContractConfigConfirmations:        1,
			ContractTransmitterTransmitTimeout: time.Minute,
			DatabaseTimeout:                    10 * time.Second,
			ContractConfigLoadTimeout:          time.Minute,
			DefaultMaxDurationInitialization:   time.Minute,
		},
		ReportingPluginFactory: Factory{},
		ContractTransmitter: &LoggingTransmitter{Lggr: lggr, OnTransmit: func(_ uint64, count uint64, _ int) {
			select {
			case transmitted <- count:
			default:
			}
		}},
		Database:          ocr.NewMemoryDB(CounterID, lggr),
		Logger:            logger.NewOCRWrapper(lggr, true, func(string) {}),
		MetricsRegisterer: prometheus.NewRegistry(),
	}, network, keystore, reg, CounterID, cfg.CapabilityDonID)
	if err != nil {
		return nil, fmt.Errorf("failed to make the counter's oracle: %w", err)
	}

	return &Counter{lggr: lggr, oracle: oracle, Transmitted: transmitted}, nil
}

func (c *Counter) Start(ctx context.Context) error {
	return c.oracle.Start()
}

func (c *Counter) Close() error {
	return c.oracle.Close()
}

func (c *Counter) Ready() error { return nil }

func (c *Counter) HealthReport() map[string]error {
	return map[string]error{c.Name(): nil}
}

func (c *Counter) Name() string { return CounterID }

func (c *Counter) Description() string {
	return "Counts OCR 3.1 rounds"
}

func (c *Counter) Info(context.Context) (capabilities.CapabilityInfo, error) {
	return capabilities.NewCapabilityInfo(CounterID, capabilities.CapabilityTypeCombined, c.Description())
}

func (c *Counter) Methods() []capability.Method { return nil }

var _ capability.Capability = (*Counter)(nil)
