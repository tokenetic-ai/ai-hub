package supervisor

import (
	"testing"
	"time"
)

func TestNextHealthDelayGuardsNonPositiveInterval(t *testing.T) {
	if got := nextHealthDelay(0, StateRunning); got <= 0 {
		t.Fatalf("nextHealthDelay(0) = %s; a non-positive delay spins the health loop", got)
	}
	if got := nextHealthDelay(-time.Second, StateRunning); got <= 0 {
		t.Fatalf("nextHealthDelay(-1s) = %s", got)
	}
}
