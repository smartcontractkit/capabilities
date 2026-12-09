package service

import (
	"context"

	"github.com/smartcontractkit/capabilities/pricefeed/protos"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
)

// TODO
type Config struct{}

type Service struct {
	services.Service
	cfg Config
}

func NewService(lggr logger.Logger, cfg Config) *Service {
	return &Service{Service: services.Config{Name: "PriceFeed"}.NewService(lggr), cfg: cfg}
}

// TODO
func (s *Service) GetPrice(ctx context.Context, metadata capabilities.RequestMetadata, input *protos.GetPriceRequest) (*capabilities.ResponseAndMetadata[*protos.GetPriceReply], caperrors.Error) {
	return &capabilities.ResponseAndMetadata[*protos.GetPriceReply]{Response: &protos.GetPriceReply{}}, nil
}
