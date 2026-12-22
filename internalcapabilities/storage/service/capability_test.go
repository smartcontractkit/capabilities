package service

import (
	"context"
	"errors"
	"testing"

	"github.com/samber/do/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	libocr "github.com/smartcontractkit/libocr/offchainreporting2plus"

	"github.com/smartcontractkit/capabilities/internalcapabilities/storage/protos"
	"github.com/smartcontractkit/capabilities/internalcapabilities/storage/protos/protostest"
	"github.com/smartcontractkit/capabilities/libs/capability"
	"github.com/smartcontractkit/capabilities/libs/capability/capabilitytest"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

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

func TestNewWithoutDependencies(t *testing.T) {
	_, err := New(do.New())
	assert.Error(t, err)
}

func TestUpsertAndGet(t *testing.T) {
	c := start(t, Config{}, instances)
	upsert := func(executionID, value string) {
		_, err := c.Upsert(t.Context(), capabilities.RequestMetadata{WorkflowExecutionID: executionID},
			&protos.UpsertRequest{Key: "key", Value: []byte(value)})
		require.NoError(t, err)
	}
	get := func(executionID, key string) *protos.GetReply {
		reply, err := c.Get(t.Context(), capabilities.RequestMetadata{WorkflowExecutionID: executionID}, &protos.GetRequest{Key: key})
		require.NoError(t, err)
		return reply.Response
	}

	assert.False(t, get("1", "key").Found)

	upsert("2", "first")
	assert.Equal(t, "first", string(get("3", "key").Value))

	upsert("4", "second")
	assert.Equal(t, "second", string(get("5", "key").Value))

	assert.False(t, get("6", "other").Found)
}
