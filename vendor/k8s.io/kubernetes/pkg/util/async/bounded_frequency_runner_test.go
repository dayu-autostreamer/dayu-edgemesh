package async

import (
	"testing"
	"time"
)

func TestRateLimitedExpiredRetryWaitsForNextRun(t *testing.T) {
	runner := NewBoundedFrequencyRunner("retry", func() {}, time.Minute, time.Hour, 1)
	defer runner.stop()
	runner.tryRun() // consume the only burst token
	runner.RetryAfter(0)
	runner.doRetry()
	<-runner.timer.C()
	runner.tryRun()
	if wait := runner.timer.Remaining(); wait <= 0 || wait > runner.minInterval {
		t.Fatalf("expired retry rearmed in %s, want the next available token", wait)
	}
}
