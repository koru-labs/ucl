package jsonrpc

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

var errRequestLimitExceeded = errors.New("request limit exceeded")

// Throttling provides functionality which limits number of concurrent requests
type Throttling struct {
	sem     *semaphore.Weighted
	timeout time.Duration

	// depthMu guards inFlight and the gauge published from it. semaphore.Weighted
	// does not expose how much of its weight is held, so the depth is counted
	// here; it is counted and published under one lock for the reason given on
	// methodGauge, since a go-metrics gauge is last-write-wins and an increment
	// landing after the final decrement would leave it stuck above zero with
	// nothing running.
	depthMu  sync.Mutex
	inFlight int64
}

// NewThrottling creates new throttling and limits number of concurrent requests to maximumConcurrentRequests
func NewThrottling(maximumConcurrentRequests uint64, timeout time.Duration) *Throttling {
	return &Throttling{
		sem:     semaphore.NewWeighted(int64(maximumConcurrentRequests)),
		timeout: timeout,
	}
}

// AttemptRequest returns an error if more than the maximum concurrent requests are currently being executed
func (t *Throttling) AttemptRequest(
	parentCtx context.Context,
	requestHandler func() (interface{}, error)) (interface{}, error) {
	ctx, cancel := context.WithTimeout(parentCtx, t.timeout)
	defer cancel()

	if err := t.sem.Acquire(ctx, 1); err != nil {
		incrRejected(rejectDebugConcurrency)

		return nil, errRequestLimitExceeded
	}

	defer t.sem.Release(1)

	// Published either side of the handler so the depth is visible while the
	// permits are held: the rejection counter only says the limit was reached,
	// which is the first warning an operator gets today and already too late.
	t.addDepth(1)
	defer t.addDepth(-1)

	return requestHandler()
}

func (t *Throttling) addDepth(delta int64) {
	t.depthMu.Lock()
	defer t.depthMu.Unlock()

	t.inFlight += delta

	setDebugInFlight(t.inFlight)
}
