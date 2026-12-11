package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func randomEventID(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func TestMarkNIP98EventUsed_Once(t *testing.T) {
	s, done := testStore(t)
	defer done()
	ctx := context.Background()
	id := randomEventID(t)
	expires := time.Now().Add(5 * time.Minute)
	if first, err := s.MarkNIP98EventUsed(ctx, id, expires); err != nil || !first {
		t.Fatalf("first = %v, %v", first, err)
	}
	if again, err := s.MarkNIP98EventUsed(ctx, id, expires); err != nil || again {
		t.Fatalf("again = %v, %v; want false", again, err)
	}
}

func TestMarkNIP98EventUsed_ConcurrentUsesAcceptOne(t *testing.T) {
	s, done := testStore(t)
	defer done()
	id := randomEventID(t)
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := s.MarkNIP98EventUsed(context.Background(), id, time.Now().Add(time.Minute))
			if err != nil {
				t.Error(err)
			}
			if ok {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := accepted.Load(); n != 1 {
		t.Fatalf("%d uses accepted, want 1", n)
	}
}

func TestPruneNIP98Events_DeletesOnlyExpired(t *testing.T) {
	s, done := testStore(t)
	defer done()
	ctx := context.Background()
	old, current := randomEventID(t), randomEventID(t)
	if _, err := s.MarkNIP98EventUsed(ctx, old, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkNIP98EventUsed(ctx, current, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PruneNIP98Events(ctx); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.MarkNIP98EventUsed(ctx, current, time.Now().Add(time.Minute)); again {
		t.Error("an unexpired event was pruned")
	}
	if again, _ := s.MarkNIP98EventUsed(ctx, old, time.Now().Add(time.Minute)); !again {
		t.Error("an expired event was kept")
	}
}
