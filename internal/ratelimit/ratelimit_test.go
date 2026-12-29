package ratelimit

import (
	"testing"
	"time"
)

func TestSlidingWindow(t *testing.T) {
	l := New()
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow("k", 3); !ok {
			t.Fatalf("hit %d should pass", i)
		}
	}
	if ok, retry := l.Allow("k", 3); ok || retry <= 0 {
		t.Fatalf("4th hit should be limited, ok=%v retry=%v", ok, retry)
	}
	if ok, _ := l.Allow("other", 3); !ok {
		t.Fatal("other key unaffected")
	}
	now = now.Add(61 * time.Second)
	if ok, _ := l.Allow("k", 3); !ok {
		t.Fatal("window should slide open")
	}
	if ok, _ := l.Allow("k", 0); !ok {
		t.Fatal("rpm=0 is unlimited")
	}
}
