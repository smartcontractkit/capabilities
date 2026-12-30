package main

//go:generate go run . docgen

import (
	"github.com/smartcontractkit/capabilities/libs/capability"
	"github.com/smartcontractkit/capabilities/storage/kvstore/service"
)

func main() {
	capability.Run("kvstore", service.New)
}
