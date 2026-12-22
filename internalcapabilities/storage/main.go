package main

//go:generate go run . docgen

import (
	"github.com/smartcontractkit/capabilities/internalcapabilities/storage/service"
	"github.com/smartcontractkit/capabilities/libs/capability"
)

func main() {
	capability.Run("storage", service.New)
}
