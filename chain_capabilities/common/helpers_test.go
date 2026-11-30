package capcommon

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core/mocks"
)

func TestAverageRequestTimeout(t *testing.T) {
	t.Parallel()

	const capID = "evm:ChainSelector:42@1.0.0"
	const donID = uint32(10)
	const fallback = 5 * time.Second
	lggr := logger.Test(t)

	// withTimeout returns a RemoteExecutableConfig with the given RequestTimeout.
	withTimeout := func(d time.Duration) *capabilities.RemoteExecutableConfig {
		return &capabilities.RemoteExecutableConfig{RequestTimeout: d}
	}

	// configWith builds a CapabilityConfiguration with one method config per
	// RemoteExecutableConfig, keyed by the given method names. Nil entries yield
	// method configs without a RemoteExecutableConfig.
	configWith := func(recs ...*capabilities.RemoteExecutableConfig) capabilities.CapabilityConfiguration {
		methodCfgs := make(map[string]capabilities.CapabilityMethodConfig, len(recs))
		for i, rec := range recs {
			methodCfgs[fmt.Sprintf("method-%d", i)] = capabilities.CapabilityMethodConfig{RemoteExecutableConfig: rec}
		}
		return capabilities.CapabilityConfiguration{CapabilityMethodConfig: methodCfgs}
	}

	// configWithMethods is like configWith but takes explicit method names.
	configWithMethods := func(methodCfgs map[string]capabilities.CapabilityMethodConfig) capabilities.CapabilityConfiguration {
		return capabilities.CapabilityConfiguration{CapabilityMethodConfig: methodCfgs}
	}

	t.Run("returns fallback when registry is nil", func(t *testing.T) {
		t.Parallel()

		got := MaxRequestTimeoutWithMultiplier(context.Background(), nil, capID, donID, fallback, lggr)
		require.Equal(t, fallback, got)
	})

	t.Run("returns max RequestTimeout across method configs", func(t *testing.T) {
		t.Parallel()

		reg := mocks.NewCapabilitiesRegistry(t)
		reg.EXPECT().ConfigForCapability(mock.Anything, capID, donID).Return(configWith(
			withTimeout(1*time.Second),
			withTimeout(2*time.Second),
			withTimeout(3*time.Second),
		), nil)

		got := MaxRequestTimeoutWithMultiplier(context.Background(), reg, capID, donID, fallback, lggr)
		require.Equal(t, 3*time.Second*defaultRequestTimeoutToUnknownTTLMultiplier, got)
	})

	t.Run("skips method configs without RemoteExecutableConfig or zero RequestTimeout", func(t *testing.T) {
		t.Parallel()

		reg := mocks.NewCapabilitiesRegistry(t)
		reg.EXPECT().ConfigForCapability(mock.Anything, capID, donID).Return(configWith(
			nil,
			withTimeout(0),
			withTimeout(4*time.Second),
			withTimeout(8*time.Second),
		), nil)

		got := MaxRequestTimeoutWithMultiplier(context.Background(), reg, capID, donID, fallback, lggr)
		require.Equal(t, 8*time.Second*defaultRequestTimeoutToUnknownTTLMultiplier, got)
	})

	t.Run("returns fallback when no method config has a RequestTimeout", func(t *testing.T) {
		t.Parallel()

		reg := mocks.NewCapabilitiesRegistry(t)
		reg.EXPECT().ConfigForCapability(mock.Anything, capID, donID).Return(configWith(
			nil,
			withTimeout(0),
		), nil)

		got := MaxRequestTimeoutWithMultiplier(context.Background(), reg, capID, donID, fallback, lggr)
		require.Equal(t, fallback, got)
	})

	t.Run("returns fallback when config is empty", func(t *testing.T) {
		t.Parallel()

		reg := mocks.NewCapabilitiesRegistry(t)
		reg.EXPECT().ConfigForCapability(mock.Anything, capID, donID).Return(configWith(), nil)

		got := MaxRequestTimeoutWithMultiplier(context.Background(), reg, capID, donID, fallback, lggr)
		require.Equal(t, fallback, got)
	})

	t.Run("excludes WriteReport and LogTrigger methods from the max", func(t *testing.T) {
		t.Parallel()

		reg := mocks.NewCapabilitiesRegistry(t)
		reg.EXPECT().ConfigForCapability(mock.Anything, capID, donID).Return(configWithMethods(map[string]capabilities.CapabilityMethodConfig{
			"CallContract": {RemoteExecutableConfig: withTimeout(2 * time.Second)},
			"FilterLogs":   {RemoteExecutableConfig: withTimeout(4 * time.Second)},
			"WriteReport":  {RemoteExecutableConfig: withTimeout(100 * time.Second)},
			"LogTrigger":   {RemoteExecutableConfig: withTimeout(200 * time.Second)},
		}), nil)

		got := MaxRequestTimeoutWithMultiplier(context.Background(), reg, capID, donID, fallback, lggr)
		require.Equal(t, 4*time.Second*defaultRequestTimeoutToUnknownTTLMultiplier, got)
	})

	t.Run("returns fallback when only WriteReport and LogTrigger have RequestTimeout", func(t *testing.T) {
		t.Parallel()

		reg := mocks.NewCapabilitiesRegistry(t)
		reg.EXPECT().ConfigForCapability(mock.Anything, capID, donID).Return(configWithMethods(map[string]capabilities.CapabilityMethodConfig{
			"WriteReport": {RemoteExecutableConfig: withTimeout(100 * time.Second)},
			"LogTrigger":  {RemoteExecutableConfig: withTimeout(200 * time.Second)},
		}), nil)

		got := MaxRequestTimeoutWithMultiplier(context.Background(), reg, capID, donID, fallback, lggr)
		require.Equal(t, fallback, got)
	})

	t.Run("returns fallback when config fetch fails", func(t *testing.T) {
		t.Parallel()

		// Cancelled ctx makes WithPollingRetry give up after the first failure
		// instead of retrying for up to 60s.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		reg := mocks.NewCapabilitiesRegistry(t)
		reg.EXPECT().ConfigForCapability(mock.Anything, capID, donID).
			Return(capabilities.CapabilityConfiguration{}, errors.New("boom"))

		got := MaxRequestTimeoutWithMultiplier(ctx, reg, capID, donID, fallback, lggr)
		require.Equal(t, fallback, got)
	})

	t.Run("retries after a transient error and returns max", func(t *testing.T) {
		t.Parallel()

		reg := mocks.NewCapabilitiesRegistry(t)
		reg.EXPECT().ConfigForCapability(mock.Anything, capID, donID).
			Return(capabilities.CapabilityConfiguration{}, errors.New("metadataRegistry information not available")).Once()
		reg.EXPECT().ConfigForCapability(mock.Anything, capID, donID).Return(configWith(
			withTimeout(1*time.Second),
			withTimeout(3*time.Second),
		), nil)

		got := MaxRequestTimeoutWithMultiplier(context.Background(), reg, capID, donID, fallback, lggr)
		require.Equal(t, 3*time.Second*defaultRequestTimeoutToUnknownTTLMultiplier, got)
	})
}

type recordingService struct {
	name     string
	startErr error
	events   *[]string
}

func (s recordingService) Start(context.Context) error {
	*s.events = append(*s.events, "start "+s.name)
	return s.startErr
}

func (s recordingService) Close() error {
	*s.events = append(*s.events, "close "+s.name)
	return nil
}

func TestStartServices(t *testing.T) {
	t.Run("closes already-started services in reverse order on failure", func(t *testing.T) {
		var events []string
		startErr := errors.New("failed to list pending events: context deadline exceeded")

		err := StartServices(t.Context(),
			recordingService{"a", nil, &events},
			recordingService{"b", nil, &events},
			recordingService{"trigger", startErr, &events},
			recordingService{"never", nil, &events},
		)

		require.ErrorIs(t, err, startErr)
		require.Equal(t, []string{"start a", "start b", "start trigger", "close b", "close a"}, events)
	})

	t.Run("closes nothing on success", func(t *testing.T) {
		var events []string

		require.NoError(t, StartServices(t.Context(), recordingService{"a", nil, &events}, recordingService{"b", nil, &events}))
		require.Equal(t, []string{"start a", "start b"}, events)
	})
}

type fakeOracle struct{ closeCtx context.Context }

func (o *fakeOracle) Start(context.Context) error { return nil }

func (o *fakeOracle) Close(ctx context.Context) error {
	o.closeCtx = ctx
	return errors.New("oracle close failed")
}

func TestOracleService(t *testing.T) {
	oracle := &fakeOracle{}

	require.EqualError(t, OracleService{oracle}.Close(), "oracle close failed")
	require.NotNil(t, oracle.closeCtx)
}
