package pytest

import (
	"testing"
)

func TestShouldRevalidateAndCryptoRand(t *testing.T) {
	zeroRand := func() float64 { return 0.0 }
	highRand := func() float64 { return 0.999 }

	if shouldRevalidate(0, zeroRand) {
		t.Fatalf("rate 0 must never revalidate")
	}
	if !shouldRevalidate(1, highRand) {
		t.Fatalf("rate 1 must always revalidate")
	}
	if !shouldRevalidate(0.25, func() float64 { return 0.1 }) {
		t.Fatalf("expected 0.1 < 0.25 to revalidate")
	}
	if shouldRevalidate(0.25, func() float64 { return 0.5 }) {
		t.Fatalf("expected 0.5 >= 0.25 not to revalidate")
	}
	for i := 0; i < 10; i++ {
		v, err := cryptoRandFloat64()
		if err != nil {
			t.Fatalf("cryptoRandFloat64: %v", err)
		}
		if v < 0 || v >= 1 {
			t.Fatalf("cryptoRandFloat64 out of [0,1): %v", v)
		}
	}
}

func TestRevalidateSamplerIsStableForASeed(t *testing.T) {
	t.Setenv(EnvRevalidateSeed, "42")
	a := newRevalidateSampler()
	b := newRevalidateSampler()
	for i := 0; i < 8; i++ {
		if av, bv := a(), b(); av != bv {
			t.Fatalf("seed 42 draw %d differs: %v vs %v", i, av, bv)
		}
	}
	t.Setenv(EnvRevalidateSeed, "99")
	c := newRevalidateSampler()
	if c() == a() && c() == a() {
		t.Fatalf("two seeds produced the same sequence")
	}
}
