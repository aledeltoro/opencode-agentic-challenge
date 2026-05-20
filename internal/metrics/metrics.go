// Package metrics provides package-level atomic counters and a JSON-serialisable
// snapshot for the GET /metrics endpoint. The zero value of Counters is ready
// to use — no initialisation is required.
package metrics

import (
	"sync/atomic"
	"time"
)

// Counters holds all atomic counters for the service.
// Zero value is ready to use.
type Counters struct {
	TotalReceived      atomic.Int64
	Completed          atomic.Int64
	Failed             atomic.Int64
	DuplicatesInFlight atomic.Int64
	DuplicatesCached   atomic.Int64
	QueueFullRejected  atomic.Int64
	CircuitOpens       atomic.Int64
}

// Snapshot is the JSON-serialisable point-in-time view of all metrics.
type Snapshot struct {
	TotalReceived      int64   `json:"total_received"`
	Completed          int64   `json:"completed"`
	Failed             int64   `json:"failed"`
	DuplicatesInFlight int64   `json:"duplicates_in_flight"`
	DuplicatesCached   int64   `json:"duplicates_cached"`
	QueueFullRejected  int64   `json:"queue_full_rejected"`
	CircuitOpens       int64   `json:"circuit_opens"`
	QueueDepth         int     `json:"queue_depth"`
	CircuitState       string  `json:"circuit_breaker_state"` // "closed" | "open" | "half_open" | "disabled"
	PSPSuccessRate     float64 `json:"psp_success_rate"`      // completed / (completed+failed), 0 if no data
	AvgWaitMS          int64   `json:"avg_wait_ms"`           // reserved for future use; always 0
	UptimeSeconds      int64   `json:"uptime_seconds"`
}

// Global is the package-level singleton used by handlers and workers.
var Global = &Counters{}

// Reset zeros all counters on c. Safe to call from test teardown or before a
// benchmarking run. Competes with concurrent Add calls — callers must ensure no
// concurrent accesses during Reset.
func (c *Counters) Reset() {
	c.TotalReceived.Store(0)
	c.Completed.Store(0)
	c.Failed.Store(0)
	c.DuplicatesInFlight.Store(0)
	c.DuplicatesCached.Store(0)
	c.QueueFullRejected.Store(0)
	c.CircuitOpens.Store(0)
}

// Snapshot returns a point-in-time snapshot. queueDepth and circuitState are
// passed in because they live outside this package.
func (c *Counters) Snapshot(queueDepth int, circuitState string, startTime time.Time) Snapshot {
	comp := c.Completed.Load()
	fail := c.Failed.Load()
	total := comp + fail
	var successRate float64
	if total > 0 {
		successRate = float64(comp) / float64(total)
	}
	return Snapshot{
		TotalReceived:      c.TotalReceived.Load(),
		Completed:          comp,
		Failed:             fail,
		DuplicatesInFlight: c.DuplicatesInFlight.Load(),
		DuplicatesCached:   c.DuplicatesCached.Load(),
		QueueFullRejected:  c.QueueFullRejected.Load(),
		CircuitOpens:       c.CircuitOpens.Load(),
		QueueDepth:         queueDepth,
		CircuitState:       circuitState,
		PSPSuccessRate:     successRate,
		AvgWaitMS:          0, // reserved for future use
		UptimeSeconds:      int64(time.Since(startTime).Seconds()),
	}
}
