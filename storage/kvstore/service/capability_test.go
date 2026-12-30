package service

import (
	"testing"

	"github.com/samber/do/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/capabilities/libs/capability"
	"github.com/smartcontractkit/capabilities/libs/capability/capabilitytest"
	"github.com/smartcontractkit/capabilities/storage/kvstore/protos"
	"github.com/smartcontractkit/capabilities/storage/kvstore/protos/protostest"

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
	s := newService(logger.Test(t), Config{}, nil)
	require.Error(t, s.Ready())
	require.Error(t, s.HealthReport()[s.Name()])
}

func TestNewWithoutDependencies(t *testing.T) {
	_, err := New(do.New())
	assert.Error(t, err)
}

func TestStore(t *testing.T) {
	c := start(t, Config{}, instances)
	ctx := t.Context()

	t.Run("get a key that is not stored", func(t *testing.T) {
		reply, err := c.Get(ctx, metadata, &protos.GetRequest{Key: []byte("a")})
		require.NoError(t, err)
		assert.False(t, reply.Response.Found)
		assert.Empty(t, reply.Response.Value)
	})

	t.Run("upsert stores a value every node sees", func(t *testing.T) {
		done, err := c.Upsert(ctx, metadata, &protos.WriteRequest{Key: []byte("a"), Value: []byte("1")})
		require.NoError(t, err)
		assert.Equal(t, "done", done.Response.Status)

		reply, err := c.Get(ctx, metadata, &protos.GetRequest{Key: []byte("a")})
		require.NoError(t, err)
		assert.True(t, reply.Response.Found)
		assert.Equal(t, []byte("1"), reply.Response.Value)
		assert.Equal(t, uint64(1), reply.Response.Metadata.Version)
	})

	t.Run("upsert overwrites and bumps the version", func(t *testing.T) {
		done, err := c.Upsert(ctx, metadata, &protos.WriteRequest{Key: []byte("a"), Value: []byte("2")})
		require.NoError(t, err)
		assert.Equal(t, "done", done.Response.Status)

		reply, err := c.Get(ctx, metadata, &protos.GetRequest{Key: []byte("a")})
		require.NoError(t, err)
		assert.Equal(t, []byte("2"), reply.Response.Value)
		assert.Equal(t, uint64(2), reply.Response.Metadata.Version)
	})

	t.Run("update only applies to a stored key", func(t *testing.T) {
		done, err := c.Update(ctx, metadata, &protos.WriteRequest{Key: []byte("a"), Value: []byte("3")})
		require.NoError(t, err)
		assert.Equal(t, "done", done.Response.Status)

		_, err = c.Update(ctx, metadata, &protos.WriteRequest{Key: []byte("b"), Value: []byte("3")})
		require.ErrorContains(t, err, "not stored")
	})

	t.Run("ifMatchVersion prevents a stale write", func(t *testing.T) {
		_, err := c.Update(ctx, metadata, &protos.WriteRequest{Key: []byte("a"), Value: []byte("4"), IfMatchVersion: 2})
		require.ErrorContains(t, err, "version mismatch")

		reply, err := c.Get(ctx, metadata, &protos.GetRequest{Key: []byte("a")})
		require.NoError(t, err)
		assert.Equal(t, []byte("3"), reply.Response.Value, "the value must not change")
	})

	t.Run("ifMatchVersion 0 ignores the version", func(t *testing.T) {
		done, err := c.Update(ctx, metadata, &protos.WriteRequest{Key: []byte("a"), Value: []byte("4")})
		require.NoError(t, err)
		assert.Equal(t, "done", done.Response.Status)
	})

	t.Run("delete removes the key", func(t *testing.T) {
		done, err := c.Delete(ctx, metadata, &protos.GetRequest{Key: []byte("a")})
		require.NoError(t, err)
		assert.Equal(t, "done", done.Response.Status)

		reply, err := c.Get(ctx, metadata, &protos.GetRequest{Key: []byte("a")})
		require.NoError(t, err)
		assert.False(t, reply.Response.Found)

		_, err = c.Delete(ctx, metadata, &protos.GetRequest{Key: []byte("a")})
		require.ErrorContains(t, err, "not stored")
	})
}

func TestStoreSequentialExecutions(t *testing.T) {
	// Each execution of a workflow has its own metadata, so each write must have its own request ID.
	c := start(t, Config{}, instances)
	ctx := t.Context()

	executions := 10
	for i := 0; i < executions; i++ {
		md := metadata
		md.WorkflowExecutionID = "execution-" + string(rune('a'+i))

		_, err := c.Upsert(ctx, md, &protos.WriteRequest{Key: []byte("a"), Value: []byte{byte(i)}})
		require.NoError(t, err)

		reply, err := c.Get(ctx, md, &protos.GetRequest{Key: []byte("a")})
		require.NoError(t, err)
		assert.Equal(t, []byte{byte(i)}, reply.Response.Value)
		assert.Equal(t, uint64(i+1), reply.Response.Metadata.Version)
	}
}
