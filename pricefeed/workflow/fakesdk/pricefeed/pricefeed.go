// Package pricefeed is a stand-in for the cre-sdk-go price feed client. It calls the capability in-process.
package pricefeed

import (
	"fmt"

	"github.com/smartcontractkit/capabilities/pricefeed/protos"
	"github.com/smartcontractkit/capabilities/pricefeed/service"
	"github.com/smartcontractkit/capabilities/pricefeed/workflow/fakesdk/cre"
)

const CapabilityID = "pricefeed@1.0.0"

type (
	GetPriceRequest = protos.GetPriceRequest
	GetPriceReply   = protos.GetPriceReply
)

type Client struct{}

func (c *Client) GetPrice(runtime cre.NodeRuntime, input *GetPriceRequest) cre.Promise[*GetPriceReply] {
	return cre.NewPromise(func() (*GetPriceReply, error) {
		capability, ok := runtime.Capability(CapabilityID).(*service.Service)
		if !ok {
			return nil, fmt.Errorf("capability %s not registered", CapabilityID)
		}
		out, err := capability.GetPrice(runtime.Context(), runtime.Metadata(), input)
		if err != nil {
			return nil, err
		}
		return out.Response, nil
	})
}
