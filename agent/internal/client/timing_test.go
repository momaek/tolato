package client

import "testing"

// The agent gives up on the server only after several missed heartbeats; a pong
// wait at or below the heartbeat interval reconnects healthy sessions.
func TestPongWaitExceedsHeartbeatInterval(t *testing.T) {
	if pongWait < 2*heartbeatInterval {
		t.Fatalf("pongWait (%s) must allow at least two missed heartbeats (heartbeatInterval %s)", pongWait, heartbeatInterval)
	}
}
