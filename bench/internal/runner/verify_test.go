package runner

import "testing"

func TestWithin(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	for _, c := range []struct {
		v        float64
		min, max *float64
		ok       bool
		detail   string
	}{
		{0.5, f(0.1), nil, true, "0.5 (min 0.1)"},
		{0.05, f(0.1), nil, false, "0.05 (min 0.1)"},
		{0.5, nil, f(0.6), true, "0.5 (max 0.6)"},
		{0.7, nil, f(0.6), false, "0.7 (max 0.6)"},
		{0.3, f(0.05), f(0.95), true, "0.3 (min 0.05, max 0.95)"},
		{0.99, f(0.05), f(0.95), false, "0.99 (min 0.05, max 0.95)"},
		{0.1, f(0.1), f(0.1), true, "0.1 (min 0.1, max 0.1)"}, // bounds are inclusive
	} {
		ok, detail := within(c.v, c.min, c.max)
		if ok != c.ok || detail != c.detail {
			t.Errorf("within(%v) = %v, %q; want %v, %q", c.v, ok, detail, c.ok, c.detail)
		}
	}
}
