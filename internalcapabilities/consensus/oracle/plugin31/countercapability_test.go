package plugin31

import (
	"testing"
	"time"

	"github.com/smartcontractkit/capabilities/libs/capability/capabilitytest"
)

// TestCounterOraclesReachConsensus runs an embedded DON of Counter capabilities, whose OCR 3.1 oracles each count
// rounds in their replicated state and transmit it. A count above one was read from that state, so it only reaches
// an instance once its oracle has taken part in consensus.
func TestCounterOraclesReachConsensus(t *testing.T) {
	caps := capabilitytest.Start(t, NewCounter, 4)
	for i, c := range caps {
		deadline := time.After(time.Minute)
		for counting := true; counting; {
			select {
			case count := <-c.Transmitted:
				counting = count <= 1
			case <-deadline:
				t.Fatalf("timed out waiting for instance %d to transmit a count it read from its state", i)
			}
		}
	}
}
