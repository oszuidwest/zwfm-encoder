package silencedump

import (
	"sync"
	"testing"
)

func TestStartStopConcurrent(t *testing.T) {
	m := NewManager(false, 0, false, 0, nil)
	const iterations = 200
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range iterations {
			m.Start()
		}
	}()
	go func() {
		defer wg.Done()
		for range iterations {
			m.Stop()
		}
	}()
	wg.Wait()
	m.Stop()
}

func TestStartStopCycle(t *testing.T) {
	m := NewManager(false, 0, false, 0, nil)
	for range 5 {
		m.Start()
		m.Start() // Confirms Start is idempotent.
		m.Stop()
		m.Stop() // Confirms Stop is idempotent.
	}
}

func TestManagerStartIfActiveCannotReviveEndedSource(t *testing.T) {
	m := NewManager(false, 0, false, 0, nil)
	m.Start()
	m.Stop()
	// Checked under the lock Stop takes, or a start can pass it just before Stop.
	m.StartIfActive(func() bool {
		if m.mu.TryLock() {
			m.mu.Unlock()
			t.Error("start predicate ran without the lock Stop takes")
		}
		return false
	})
	if m.IsRunning() {
		m.Stop()
		t.Fatal("late Start revived dump management after Stop")
	}
}
