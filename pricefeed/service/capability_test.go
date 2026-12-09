package service

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

func TestLifecycle(t *testing.T) {
	s := NewService(logger.Test(t), Config{})
	require.Error(t, s.Ready())
	require.Error(t, s.HealthReport()[s.Name()])

	require.NoError(t, s.Start(t.Context()))
	require.NoError(t, s.Ready())
	require.NoError(t, s.HealthReport()[s.Name()])

	require.NoError(t, s.Close())
	require.Error(t, s.Ready())
	require.Error(t, s.HealthReport()[s.Name()])
}
