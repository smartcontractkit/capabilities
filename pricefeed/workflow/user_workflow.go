// Package workflow is a price fetching workflow built against fakesdk instead of cre-sdk-go, so it runs natively
// against the price feed capability instead of as WASM.
package workflow

import (
	"log/slog"
	"math/big"

	"github.com/smartcontractkit/capabilities/pricefeed/workflow/fakesdk/cre"
	"github.com/smartcontractkit/capabilities/pricefeed/workflow/fakesdk/cron"
)

type Config struct {
	Schedule string `json:"schedule"`
	Ticker   string `json:"ticker"`
}

type MyResult struct {
	Price *big.Int
}

func InitWorkflow(config *Config, logger *slog.Logger, secretsProvider cre.SecretsProvider) (cre.Workflow[*Config], error) {
	return cre.Workflow[*Config]{
		cre.Handler(
			cron.Trigger(&cron.Config{Schedule: config.Schedule}),
			onCronTrigger,
		),
	}, nil
}

func onCronTrigger(config *Config, runtime cre.Runtime, trigger *cron.Payload) (*MyResult, error) {
	logger := runtime.Logger()
	logger.Info("Price feed workflow triggered.", "ticker", config.Ticker)

	price, err := cre.RunInNodeMode(config, runtime, fetchPrice, cre.ConsensusMedianAggregation[*big.Int]()).Await()
	if err != nil {
		return nil, err
	}

	logger.Info("Successfully fetched and aggregated price", "price", price)
	return &MyResult{Price: price}, nil
}

// fetchPrice runs on every node.
func fetchPrice(config *Config, nodeRuntime cre.NodeRuntime) (*big.Int, error) {
	// TODO return price of the desired instrument
	// client := &pricefeed.Client{}
	return new(big.Int), nil
}
