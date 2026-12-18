package acp

import (
	"testing"
	"time"
)

func TestStalledResidentCleanup(t *testing.T) {
	for _, mode := range []string{"shutdown", "drain"} {
		t.Run(mode, func(t *testing.T) {
			t.Cleanup(func() {
				acpPool.Lock()
				acpPool.clients = map[string]*acpClient{}
				acpPool.draining = nil
				acpPool.retired = false
				acpPool.Unlock()
			})
			now := time.Now()
			c := newFakePooledResident("stall-key", t.TempDir(), now)
			c.busy.Add(1)
			acpPool.Lock()
			acpPool.clients[c.key] = c
			acpPool.Unlock()
			c.retireAfterStall()
			if !c.alive() {
				t.Fatal("stall killed an active sibling")
			}
			acpPool.Lock()
			_, stillCurrent := acpPool.clients[c.key]
			_, draining := acpPool.draining[c]
			acpPool.Unlock()
			if stillCurrent || !draining {
				t.Fatalf("stalled worker not detached: current=%v draining=%v", stillCurrent, draining)
			}
			replacement := newFakePooledResident(c.key, c.home, now)
			acpPool.Lock()
			acpPool.clients[c.key] = replacement
			acpPool.Unlock()
			switch mode {
			case "shutdown":
				RetireAll()
				waitClientDead(t, c, "stalled worker")
			case "drain":
				c.busy.Add(-1)
				waitClientDead(t, c, "stalled worker")
				if !replacement.alive() {
					t.Fatal("replacement killed")
				}
			}
		})
	}
}
