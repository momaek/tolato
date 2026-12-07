package node

import "testing"

// A connection is declared dead only after it has missed several pings; a pong
// wait at or below the ping period drops healthy agents between pings.
func TestPongWaitExceedsPingPeriod(t *testing.T) {
	if agentPongWait < 2*agentPingPeriod {
		t.Fatalf("agentPongWait (%s) must allow at least two missed pings (agentPingPeriod %s)", agentPongWait, agentPingPeriod)
	}
}
