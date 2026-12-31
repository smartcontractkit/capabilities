package main

//go:generate go run . docgen

import (
	"github.com/smartcontractkit/capabilities/internalcapabilities/consensus/oracle/plugin31"
	"github.com/smartcontractkit/capabilities/libs/capability"
)

func main() {
	capability.Run("counter31", plugin31.NewCounter)
}
