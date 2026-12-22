package service

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/do/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	libocr "github.com/smartcontractkit/libocr/offchainreporting2plus"

	"github.com/smartcontractkit/capabilities/internalcapabilities/storage/protos"
	"github.com/smartcontractkit/capabilities/internalcapabilities/storage/protos/protostest"
	"github.com/smartcontractkit/capabilities/libs/capability"
	"github.com/smartcontractkit/capabilities/libs/capability/capabilitytest"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

var metadata = capabilities.RequestMetadata{WorkflowID: "workflow-id"}

// instances is how many instances the tests run: a node runs its capability alone, a DON runs several together.
const instances = 4

func start(t *testing.T, cfg Config, n int) protostest.ClientInstances {
	t.Helper()

	return capabilitytest.Start(t, New, n, capability.WithProvider(func(i *capability.Injector) error {
		return i.ProvideValue(&cfg)
	}))
}

func TestNew(t *testing.T) {
	c := start(t, Config{}, 1)[0]

	info, err := c.Info(t.Context())
	require.NoError(t, err)
	assert.Equal(t, protos.ClientID, info.ID)
	assert.NotEmpty(t, info.Description)
	assert.NoError(t, c.Ready())
}

func TestLifecycle(t *testing.T) {
	oracle := &fakeOracle{}
	s := newService(logger.Test(t), Config{}, func(context.Context, oracleArgs) (libocr.Oracle, error) { return oracle, nil })
	require.Error(t, s.Ready())
	require.Error(t, s.HealthReport()[s.Name()])

	require.NoError(t, s.Start(t.Context()))
	require.NoError(t, s.Ready())
	require.NoError(t, s.HealthReport()[s.Name()])
	assert.True(t, oracle.started)

	require.NoError(t, s.Close())
	assert.True(t, oracle.closed)
	require.Error(t, s.Ready())
	require.Error(t, s.HealthReport()[s.Name()])
}

type fakeOracle struct{ started, closed bool }

func (o *fakeOracle) Start() error {
	o.started = true
	return nil
}

func (o *fakeOracle) Close() error {
	o.closed = true
	return nil
}

func TestStartFailsWithoutAnOracle(t *testing.T) {
	s := newService(logger.Test(t), Config{}, func(context.Context, oracleArgs) (libocr.Oracle, error) {
		return nil, errors.New("no oracle")
	})
	require.ErrorContains(t, s.Start(t.Context()), "no oracle")
}

// TestPluginCommits checks the oracles of a DON run rounds of the plugin together.
func TestPluginCommits(t *testing.T) {
	lggr, logs := logger.TestObserved(t, zapcore.DebugLevel)
	var next atomic.Int32
	capabilitytest.Start(t, New, instances, capability.WithProvider(func(i *capability.Injector) error {
		return i.ProvideValue(logger.Named(lggr, fmt.Sprintf("Instance%d", next.Add(1)-1)))
	}))

	require.Eventually(t, func() bool {
		committed := map[string]bool{}
		for _, entry := range logs.FilterMessage("Committed").All() {
			committed[entry.LoggerName] = true
		}
		return len(committed) == instances
	}, 30*time.Second, 50*time.Millisecond)
}

func TestNewWithoutDependencies(t *testing.T) {
	_, err := New(do.New())
	assert.Error(t, err)
}

func TestExecute(t *testing.T) {
	reply, err := start(t, Config{}, instances).Execute(t.Context(), metadata, &protos.Request{Message: "hello"})
	require.NoError(t, err)
	assert.Equal(t, "hello", reply.Response.Message)
}
