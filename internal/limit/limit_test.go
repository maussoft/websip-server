package limit

import "testing"

func TestAnIPv6NetworkIsCountedAsOneAddress(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9", true},
		{"2001:db8:1:2::1", "2001:db8:1:3::1", false},
		{"::ffff:192.0.2.1", "192.0.2.1", true},
		{"192.0.2.1", "192.0.2.2", false},
	} {
		if got := Address(c.a) == Address(c.b); got != c.same {
			t.Errorf("%s and %s counted as the same: %v", c.a, c.b, got)
		}
	}
}

func TestARefundCountsAsNotHavingTried(t *testing.T) {
	l := New(2)
	for i := 0; i < 10; i++ {
		if !l.Allow("a") {
			t.Fatalf("refused at try %d", i)
		}
		l.Refund("a")
	}
	l.Allow("a")
	l.Allow("a")
	if l.Allow("a") {
		t.Error("a third was allowed")
	}
	if !l.Allow("b") {
		t.Error("somebody else was refused")
	}
}
