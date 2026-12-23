package storecas

import (
	"testing"
	"time"
)

func TestBackoff(t *testing.T) {
	t.Parallel()
	for attempt, want := range map[int]time.Duration{
		0: 2 * time.Millisecond, 1: 4 * time.Millisecond, 6: 128 * time.Millisecond,
		7: 200 * time.Millisecond, 43: 200 * time.Millisecond, 1000: 200 * time.Millisecond,
	} {
		if got := backoff(attempt); got != want {
			t.Errorf("backoff(%d) = %s, want %s", attempt, got, want)
		}
	}
}
