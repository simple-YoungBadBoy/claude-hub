package term

import "testing"

func TestAcquireCapsTerminals(t *testing.T) {
	var rel []func()
	for i := 0; i < MaxConns; i++ {
		r, err := Acquire()
		if err != nil {
			t.Fatalf("slot %d: %v", i, err)
		}
		rel = append(rel, r)
	}
	if _, err := Acquire(); err != ErrTooMany {
		t.Fatalf("want ErrTooMany, got %v", err)
	}
	rel[0]()
	rel[0]() // releasing twice must not free two slots
	if _, err := Acquire(); err != nil {
		t.Fatalf("slot after release: %v", err)
	}
	if _, err := Acquire(); err != ErrTooMany {
		t.Fatalf("double release freed an extra slot: %v", err)
	}
}

func TestSizeIsBounded(t *testing.T) {
	for _, c := range []struct{ c, r, wc, wr int }{
		{0, 0, 120, 40},
		{-5, 30, 120, 40},
		{80, 24, 80, 24},
		{70000, 70000, 1000, 500}, // must not wrap around uint16
		{1, 1, 10, 4},
	} {
		gc, gr := Size(c.c, c.r)
		if int(gc) != c.wc || int(gr) != c.wr {
			t.Errorf("Size(%d,%d) = %d,%d; want %d,%d", c.c, c.r, gc, gr, c.wc, c.wr)
		}
	}
}
