package ocr

import (
	"context"
	"errors"
	"fmt"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
)

var (
	_ ocrtypes.ContractConfigTracker  = (*registryConfig)(nil)
	_ ocrtypes.OffchainConfigDigester = (*registryConfig)(nil)
)

// ocr3_1ConfigKey is the key of the OCR 3.1 config in a capability's OCR configs. It must differ from
// capabilitiespb.OCR3ConfigDefaultKey, because an OCR 3.1 config is encoded differently from an OCR3 config.
const ocr3_1ConfigKey = "__ocr3_1__"

// registryConfig is the config of a capability's oracle as the node gives it through the capabilities registry: as
// the node's own oracles run it, digest included.
type registryConfig struct {
	registry     registry.CapabilitiesRegistry
	capabilityID string
	donID        uint32
	// key is the config's key in the capability's OCR configs.
	key string
}

func (c *registryConfig) Notify() <-chan struct{} { return nil }

func (c *registryConfig) LatestConfigDetails(ctx context.Context) (uint64, ocrtypes.ConfigDigest, error) {
	cc, err := c.latest(ctx)
	if err != nil {
		return 0, ocrtypes.ConfigDigest{}, err
	}

	return cc.ConfigCount, cc.ConfigDigest, nil
}

func (c *registryConfig) LatestConfig(ctx context.Context, _ uint64) (ocrtypes.ContractConfig, error) {
	return c.latest(ctx)
}

// LatestBlockHeight is the config count, as the registry has no blocks; Signing.LocalConfig skips the
// confirmations it would count.
func (c *registryConfig) LatestBlockHeight(ctx context.Context) (uint64, error) {
	cc, err := c.latest(ctx)
	if err != nil {
		return 0, err
	}

	return cc.ConfigCount, nil
}

// ConfigDigest is the digest the node gave cc, which is computed from where the registry is, so only the node can.
func (c *registryConfig) ConfigDigest(_ context.Context, cc ocrtypes.ContractConfig) (ocrtypes.ConfigDigest, error) {
	if cc.ConfigDigest == (ocrtypes.ConfigDigest{}) {
		return ocrtypes.ConfigDigest{}, errors.New("the node gave the OCR config no digest")
	}

	return cc.ConfigDigest, nil
}

func (c *registryConfig) ConfigDigestPrefix(context.Context) (ocrtypes.ConfigDigestPrefix, error) {
	return ocrtypes.ConfigDigestPrefixKeystoneOCR3Capability, nil
}

func (c *registryConfig) latest(ctx context.Context) (ocrtypes.ContractConfig, error) {
	cfg, err := c.registry.ConfigForCapability(ctx, c.capabilityID, c.donID)
	if err != nil {
		return ocrtypes.ContractConfig{}, err
	}

	cc, ok := cfg.Ocr3Configs[c.key]
	if !ok {
		return ocrtypes.ContractConfig{}, fmt.Errorf("the registry has no OCR config with key %s for %s on DON %d",
			c.key, c.capabilityID, c.donID)
	}

	return cc, nil
}
