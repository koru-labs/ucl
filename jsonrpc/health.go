package jsonrpc

import (
	"fmt"
	"net/http"
	"time"
)

// healthGaugeInterval is how often the health gauge is refreshed when nothing
// is probing /health. Well inside a 15s scrape so a halt is never more than one
// scrape old, and cheap: MigrationHealth evaluates the halt rule once per head
// and answers from a cached value in between.
const healthGaugeInterval = 10 * time.Second

// startHealthGauge publishes the health gauge and keeps publishing it.
//
// The gauge is also published by healthHandler on every probe, which is what
// keeps it in step with the last answer a load balancer was given. This is what
// makes the series exist at all: an alert cannot fire on a series that was
// never published, and a halt is precisely the moment the fleet is drained and
// nothing is left asking this node anything. Leaning on probe traffic to carry
// the node's own halt state would make the alert depend on the health check
// being wired up correctly at the load balancer, which is the other half of
// what it is there to catch.
func startHealthGauge(check HealthCheck) {
	publishHealth(check)

	if check == nil {
		// Nothing can change the answer, so that one publish is the whole
		// series: a node with no check configured is healthy for its lifetime.
		return
	}

	// Never stopped: the JSON-RPC server has no shutdown path, and the loop holds
	// nothing up. stop is nil here, and a receive on a nil channel blocks
	// forever; it exists so the loop can be exercised without leaving a ticker
	// running for the rest of a test binary.
	go refreshHealthGauge(check, healthGaugeInterval, nil)
}

// refreshHealthGauge republishes the health gauge every interval until stop is
// closed.
func refreshHealthGauge(check HealthCheck, interval time.Duration, stop <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			publishHealth(check)
		}
	}
}

// publishHealth evaluates the check and publishes the result.
func publishHealth(check HealthCheck) {
	setUnhealthy(check != nil && check() != nil)
}

// HealthCheck is nil while the node should get traffic, and the reason otherwise.
type HealthCheck func() error

// healthHandler answers load balancers' health checks, GET or HEAD /health: 200 "ok" while check
// is nil (or there is no check), 503 with the reason otherwise. A ucl node answers 503 once it has
// halted for the migration to pitau (Blockchain.MigrationHealth), so a load balancer stops sending
// it requests and sends them to pitau's nodes, which answer 200 from the cutover on.
func healthHandler(check HealthCheck) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// Counted, and the check deliberately not evaluated: the node's
			// health is not what went wrong, the prober is.
			incrRejected(rejectHTTPMethod)
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)

			return
		}

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")

		if check != nil {
			if err := check(); err != nil {
				// Published from here as well as from startHealthGauge's ticker,
				// so the gauge carries the answer this prober was actually
				// given rather than one up to a tick old.
				setUnhealthy(true)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprintf(w, "unhealthy: %v\n", err)

				return
			}
		}

		setUnhealthy(false)

		_, _ = fmt.Fprint(w, "ok\n")
	}
}
