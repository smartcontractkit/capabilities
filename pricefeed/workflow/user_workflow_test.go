package workflow

import (
	"log/slog"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"

	"github.com/smartcontractkit/capabilities/pricefeed/service"
	"github.com/smartcontractkit/capabilities/pricefeed/workflow/fakesdk/cre"
	"github.com/smartcontractkit/capabilities/pricefeed/workflow/fakesdk/cron"
	"github.com/smartcontractkit/capabilities/pricefeed/workflow/fakesdk/pricefeed"
)

func TestPriceFeedWorkflow(t *testing.T) {
	priceFeed := service.NewService(logger.Test(t), service.Config{})
	require.NoError(t, priceFeed.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, priceFeed.Close()) })

	config, err := cre.ParseJSON[Config]([]byte(`{}`))
	require.NoError(t, err)

	wfLogger := slog.New(slog.NewTextHandler(t.Output(), nil))
	wf, err := InitWorkflow(config, wfLogger, nil)
	require.NoError(t, err)
	require.Len(t, wf, 1)

	runtime := &cre.TestRuntime{
		Ctx:  t.Context(),
		Lggr: wfLogger,
		RequestMeta: capabilities.RequestMetadata{
			WorkflowID:          "workflow-id",
			WorkflowOwner:       "workflow-owner",
			WorkflowExecutionID: "execution-id",
		},
		Nodes:         4,
		CapabilityMap: map[string]any{pricefeed.CapabilityID: priceFeed},
	}
	out, err := wf[0].Execute(config, runtime, &cron.Payload{})
	require.NoError(t, err)

	// TODO: expect the price the capability returns.
	require.Equal(t, &MyResult{Price: big.NewInt(0)}, out)
}
