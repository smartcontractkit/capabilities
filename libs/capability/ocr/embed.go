package ocr

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"github.com/samber/do/v2"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/confighelper"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1confighelper"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3confighelper"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys"
	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/ocr2key"
	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"

	"github.com/smartcontractkit/capabilities/libs/capability"
	keystoreocr "github.com/smartcontractkit/capabilities/libs/capability/keystore/ocr"
)

func newEmbeddedNetwork(i do.Injector) (Network, error) {
	info, err := do.Invoke[capability.InstanceInfo](i)
	if err != nil {
		return Network{}, err
	}

	reg, err := do.Invoke[registry.CapabilitiesRegistry](i)
	if err != nil {
		return Network{}, err
	}

	configs, ok := reg.(interface {
		AddOCR3Config(key string, config ocrtypes.ContractConfig) error
	})
	if !ok {
		return Network{}, fmt.Errorf("an embedded instance's registry %T can't be given an OCR config", reg)
	}

	config, err := embeddedConfig(info.Total)
	if err != nil {
		return Network{}, err
	}

	if err = configs.AddOCR3Config(capabilitiespb.OCR3ConfigDefaultKey, config); err != nil {
		return Network{}, err
	}

	config3_1, err := embeddedConfig3_1(info.Total)
	if err != nil {
		return Network{}, err
	}

	if err = configs.AddOCR3Config(ocr3_1ConfigKey, config3_1); err != nil {
		return Network{}, err
	}

	return embeddedNetwork(embedNetwork, info.ID)
}

func embeddedNetwork(net *network, id int) (Network, error) {
	peerID, err := capability.EmbeddedPeerID(id)
	if err != nil {
		return Network{}, err
	}

	return Network{
		BinaryNetworkEndpointFactory:  ocr2Factory{net: net, peerID: peerID.String(), bufferSize: defaultBufferSize},
		BinaryNetworkEndpoint2Factory: ocr3_1Factory{net: net, peerID: peerID.String(), bufferSize: defaultBufferSize},
	}, nil
}

// seedPrefix separates the keys derived here from any other keys derived from an index.
const seedPrefix = "cre/capability/embed/ocr/"

func seed(purpose string, i int) [32]byte {
	return sha256.Sum256([]byte(seedPrefix + purpose + "/" + strconv.Itoa(i)))
}

func embeddedTransmitAccount(onchainPublicKey ocrtypes.OnchainPublicKey) ocrtypes.Account {
	return ocrtypes.Account(hex.EncodeToString(onchainPublicKey))
}

// embeddedPublicConfig is what the oracles of an embedded run run under. It is brisk, so a run makes progress while
// someone watches it, and consistent: DeltaProgress exceeds a round and the durations a plugin may spend in it.
var embeddedPublicConfig = ocr3confighelper.PublicConfig{
	DeltaProgress:                           5 * time.Second,
	DeltaResend:                             2 * time.Second,
	DeltaInitial:                            500 * time.Millisecond,
	DeltaRound:                              time.Millisecond,
	DeltaGrace:                              500 * time.Millisecond,
	DeltaCertifiedCommitRequest:             500 * time.Millisecond,
	DeltaStage:                              5 * time.Second,
	RMax:                                    20,
	MaxDurationQuery:                        300 * time.Millisecond,
	MaxDurationObservation:                  300 * time.Millisecond,
	MaxDurationShouldAcceptAttestedReport:   300 * time.Millisecond,
	MaxDurationShouldTransmitAcceptedReport: 300 * time.Millisecond,
}

// embeddedPublicConfig3_1 is embeddedPublicConfig for OCR 3.1 oracles. It must pass the checks libocr runs for
// production, because the oracles run them on every config.
var embeddedPublicConfig3_1 = ocr3_1confighelper.PublicConfig{
	DeltaProgress:                           5 * time.Second,
	DeltaResend:                             new(2 * time.Second),
	DeltaInitial:                            new(500 * time.Millisecond),
	DeltaRound:                              10 * time.Millisecond,
	DeltaGrace:                              500 * time.Millisecond,
	DeltaStage:                              5 * time.Second,
	RMax:                                    20,
	MaxDurationInitialization:               5 * time.Second,
	WarnDurationQuery:                       300 * time.Millisecond,
	WarnDurationObservation:                 300 * time.Millisecond,
	WarnDurationValidateObservation:         300 * time.Millisecond,
	WarnDurationObservationQuorum:           300 * time.Millisecond,
	WarnDurationStateTransition:             300 * time.Millisecond,
	WarnDurationCommitted:                   300 * time.Millisecond,
	MaxDurationShouldAcceptAttestedReport:   300 * time.Millisecond,
	MaxDurationShouldTransmitAcceptedReport: 300 * time.Millisecond,
}

// embeddedConfig is the OCR3 config of a DON of the first oracles instances, the same for every instance.
func embeddedConfig(oracles int) (ocrtypes.ContractConfig, error) {
	identities, err := embeddedIdentities(oracles)
	if err != nil {
		return ocrtypes.ContractConfig{}, err
	}

	pub := embeddedPublicConfig
	ephemeral, sharedSecret := embeddedConfigSecrets()
	signers, transmitters, f, onchainConfig, offchainConfigVersion, offchainConfig, err := ocr3confighelper.ContractSetConfigArgsDeterministic(
		ephemeral, sharedSecret,
		pub.DeltaProgress,
		pub.DeltaResend,
		pub.DeltaInitial,
		pub.DeltaRound,
		pub.DeltaGrace,
		pub.DeltaCertifiedCommitRequest,
		pub.DeltaStage,
		pub.RMax,
		[]int{oracles},
		identities,
		nil,
		nil,
		pub.MaxDurationQuery,
		pub.MaxDurationObservation,
		pub.MaxDurationShouldAcceptAttestedReport,
		pub.MaxDurationShouldTransmitAcceptedReport,
		(oracles-1)/3,
		nil,
	)
	if err != nil {
		return ocrtypes.ContractConfig{}, fmt.Errorf("failed to build the embedded OCR config: %w", err)
	}

	return embeddedContractConfig(signers, transmitters, f, onchainConfig, offchainConfigVersion, offchainConfig), nil
}

// embeddedConfig3_1 is the OCR 3.1 config of a DON of the first oracles instances, the same for every instance.
func embeddedConfig3_1(oracles int) (ocrtypes.ContractConfig, error) {
	identities, err := embeddedIdentities(oracles)
	if err != nil {
		return ocrtypes.ContractConfig{}, err
	}

	pub := embeddedPublicConfig3_1
	ephemeral, sharedSecret := embeddedConfigSecrets()
	signers, transmitters, f, onchainConfig, offchainConfigVersion, offchainConfig, err := ocr3_1confighelper.ContractSetConfigArgsDeterministic(
		ocr3_1confighelper.CheckPublicConfigLevelDefault,
		ephemeral, sharedSecret,
		identities,
		(oracles-1)/3,
		pub.DeltaProgress,
		pub.DeltaRound,
		pub.DeltaGrace,
		pub.RMax,
		pub.DeltaStage,
		[]int{oracles},
		nil,
		nil,
		pub.MaxDurationInitialization,
		pub.WarnDurationQuery,
		pub.WarnDurationObservation,
		pub.WarnDurationValidateObservation,
		pub.WarnDurationObservationQuorum,
		pub.WarnDurationStateTransition,
		pub.WarnDurationCommitted,
		pub.MaxDurationShouldAcceptAttestedReport,
		pub.MaxDurationShouldTransmitAcceptedReport,
		ocr3_1confighelper.ContractSetConfigArgsOptionalConfig{
			DeltaResend:  pub.DeltaResend,
			DeltaInitial: pub.DeltaInitial,
		},
	)
	if err != nil {
		return ocrtypes.ContractConfig{}, fmt.Errorf("failed to build the embedded OCR 3.1 config: %w", err)
	}

	return embeddedContractConfig(signers, transmitters, f, onchainConfig, offchainConfigVersion, offchainConfig), nil
}

// embeddedIdentities are the first oracles instances as oracles of a config.
func embeddedIdentities(oracles int) ([]confighelper.OracleIdentityExtra, error) {
	identities := make([]confighelper.OracleIdentityExtra, oracles)
	for i := range identities {
		peerID, err := capability.EmbeddedPeerID(i)
		if err != nil {
			return nil, err
		}

		bundles, err := keystoreocr.EmbeddedKeyBundles(i)
		if err != nil {
			return nil, err
		}

		keys := ocr2key.MultichainPublicKey{}
		var bundle keystoreocr.KeyBundle
		for _, b := range bundles {
			keys[b.ChainType()] = b.PublicKey()
			// The node's own oracles sign offchain with their evm bundle.
			if b.ChainType() == string(corekeys.EVM) {
				bundle = b
			}
		}

		signer, err := keys.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("failed to encode the onchain public keys of instance %d: %w", i, err)
		}

		identities[i] = confighelper.OracleIdentityExtra{
			OffchainPublicKey:         bundle.OffchainPublicKey(),
			OnchainPublicKey:          signer,
			PeerID:                    peerID.String(),
			TransmitAccount:           embeddedTransmitAccount(bundle.PublicKey()),
			ConfigEncryptionPublicKey: bundle.ConfigEncryptionPublicKey(),
		}
	}

	return identities, nil
}

func embeddedConfigSecrets() (ephemeral [32]byte, sharedSecret [16]byte) {
	secret := seed("shared-secret", 0)
	return sha256.Sum256([]byte(seedPrefix + "ephemeral")), [16]byte(secret[:16])
}

func embeddedContractConfig(signers []ocrtypes.OnchainPublicKey, transmitters []ocrtypes.Account, f uint8,
	onchainConfig []byte, offchainConfigVersion uint64, offchainConfig []byte) ocrtypes.ContractConfig {
	config := ocrtypes.ContractConfig{
		ConfigCount:           1,
		Signers:               signers,
		Transmitters:          transmitters,
		F:                     f,
		OnchainConfig:         onchainConfig,
		OffchainConfigVersion: offchainConfigVersion,
		OffchainConfig:        offchainConfig,
	}
	config.ConfigDigest = embeddedDigest(config)
	return config
}

// embeddedDigest only has to be the same for every instance of the run, which share a process.
func embeddedDigest(cc ocrtypes.ContractConfig) ocrtypes.ConfigDigest {
	h := sha256.New()
	_ = binary.Write(h, binary.BigEndian, cc.ConfigCount)
	for _, s := range cc.Signers {
		_ = binary.Write(h, binary.BigEndian, uint32(len(s))) //nolint:gosec // keys are small
		h.Write(s)
	}

	for _, t := range cc.Transmitters {
		_ = binary.Write(h, binary.BigEndian, uint32(len(t))) //nolint:gosec // accounts are small
		h.Write([]byte(t))
	}

	h.Write([]byte{cc.F})
	h.Write(cc.OnchainConfig)
	_ = binary.Write(h, binary.BigEndian, cc.OffchainConfigVersion)
	h.Write(cc.OffchainConfig)

	var digest ocrtypes.ConfigDigest
	copy(digest[:], h.Sum(nil))
	binary.BigEndian.PutUint16(digest[:2], uint16(ocrtypes.ConfigDigestPrefixKeystoneOCR3Capability))
	return digest
}
