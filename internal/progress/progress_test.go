package progress

import (
	"testing"
	"time"
)

func TestCreateAddFinishReap(t *testing.T) {
	m := &Map{entries: make(map[string]*Entry)}

	if !m.Create("a", 1000) {
		t.Fatal("first create should succeed")
	}
	if m.Create("a", 1000) {
		t.Fatal("duplicate create should fail")
	}
	m.Add("a", 400)
	m.Add("a", 400)
	e, ok := m.Get("a")
	if !ok || e.Sent != 800 || e.Total != 1000 || e.Done {
		t.Fatalf("unexpected entry: %+v", e)
	}
	m.Finish("a")
	e, _ = m.Get("a")
	if !e.Done {
		t.Fatal("should be done")
	}

	// reap removes entries older than ttl
	m.entries["a"].UpdatedAt = time.Now().Add(-10 * time.Minute)
	m.reap(5 * time.Minute)
	if _, ok := m.Get("a"); ok {
		t.Fatal("entry should be reaped")
	}
}
