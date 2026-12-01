package rng

import (
	"math"
	"sync"
	"testing"
)

func TestDeterministicDraws(t *testing.T) {
	a, b := New(42), New(42)
	for i := 0; i < 100; i++ {
		key := []string{"recipient", string(rune('a' + i%26))}
		if got, want := a.Uint64(key...), b.Uint64(key...); got != want {
			t.Fatalf("draw %d differs: %d vs %d", i, got, want)
		}
		if got, want := a.Float(key...), b.Float(key...); got != want {
			t.Fatalf("float %d differs", i)
		}
	}
	if New(42).Float("x") == New(43).Float("x") {
		t.Fatal("different seeds produced the same draw")
	}
}

// TestDrawsAreKeyed is the property that keeps per-entity outcomes stable: the
// draw for ("a","b") must not shift when an unrelated entity starts drawing.
func TestDrawsAreKeyed(t *testing.T) {
	s := New(7)
	first := s.Float("recipient", "1")
	for i := 0; i < 1000; i++ {
		_ = s.Float("recipient", "other", string(rune('a'+i%26)))
	}
	if again := s.Float("recipient", "1"); again != first {
		t.Fatal("a draw changed after unrelated draws")
	}
	if s.Float("recipient", "1") == s.Float("recipient", "1", "") {
		t.Fatal("the separator is not part of the key")
	}
}

func TestRanges(t *testing.T) {
	s := New(1)
	for i := 0; i < 1000; i++ {
		v := s.Float("f", string(rune('a'+i%26)))
		if v < 0 || v >= 1 {
			t.Fatalf("Float out of range: %v", v)
		}
		if n := s.Intn(7, "n", string(rune('a'+i%26))); n < 0 || n >= 7 {
			t.Fatalf("Intn out of range: %d", n)
		}
		if v := s.Exp(2, "e", string(rune('a'+i%26))); v < 0 {
			t.Fatalf("Exp produced a negative value: %v", v)
		}
		if v := s.Norm(10, 2, 5, 15, "z", string(rune('a'+i%26))); v < 5 || v > 15 {
			t.Fatalf("Norm out of bounds: %v", v)
		}
	}
}

func TestExpMean(t *testing.T) {
	s := New(99)
	const n = 20000
	sum := 0.0
	for i := 0; i < n; i++ {
		sum += s.Exp(3, "i", string(rune(i%256)), string(rune((i/256)%256)))
	}
	if mean := sum / n; math.Abs(mean-3) > 0.2 {
		t.Fatalf("exponential mean is %.3f, want about 3", mean)
	}
}

func TestBytesAndConcurrency(t *testing.T) {
	a := New(5).Bytes(16, "trace", "1")
	if len(a) != 16 {
		t.Fatalf("want 16 bytes, got %d", len(a))
	}
	if string(a) == string(New(5).Bytes(16, "trace", "2")) {
		t.Fatal("different keys produced identical bytes")
	}

	// The source is stateless, so concurrent use must be race free and identical.
	s := New(11)
	want := s.Uint64("x")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := s.Uint64("x"); got != want {
				t.Errorf("concurrent draw differs: %d vs %d", got, want)
			}
		}()
	}
	wg.Wait()
}
