// Command loadtest is a burst load-test client for the yuno-paygate service.
// It fires N payment requests (with configurable duplicate fraction) over a
// burst window, collects per-request latency, and prints a percentile report.
//
// Usage:
//
//	go run ./cmd/loadtest -url http://localhost:8080 -n 200 -dup 0.1 -burst-ms 5000
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// ---- flags -------------------------------------------------------------------

var (
	flagURL         = flag.String("url", "http://localhost:8080", "server base URL")
	flagN           = flag.Int("n", 200, "total number of requests to send")
	flagDup         = flag.Float64("dup", 0.1, "fraction of requests that are duplicates (same txn_id)")
	flagBurstMS     = flag.Int("burst-ms", 5000, "spread requests over this many milliseconds")
	flagWorkers     = flag.Int("workers", 20, "concurrent HTTP workers for POST phase")
	flagPollWorkers = flag.Int("poll-workers", 40, "concurrent workers for E2E terminal polling")
)

// ---- request / response shapes -----------------------------------------------

type paymentRequest struct {
	TransactionID string `json:"transaction_id"`
	CustomerID    string `json:"customer_id"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
}

// ---- per-request result ------------------------------------------------------

type result struct {
	txnID      string
	statusCode int
	latency    time.Duration
	isDup      bool
}

// ---- terminal poll result ----------------------------------------------------

type e2eResult struct {
	txnID     string
	state     string // "completed", "failed", or "timeout"
	pspStatus string // "approved", "declined" (only set when state=="completed")
	elapsed   time.Duration
	timedOut  bool
}

// ---- helpers -----------------------------------------------------------------

// randomHex12 returns a 12-character lowercase hex string.
func randomHex12(rng *rand.Rand) string {
	return fmt.Sprintf("%06x%06x", rng.Uint32()&0xFFFFFF, rng.Uint32()&0xFFFFFF)
}

// randomHex8 returns an 8-character lowercase hex string.
func randomHex8(rng *rand.Rand) string {
	return fmt.Sprintf("%08x", rng.Uint32())
}

// currencies holds the weighted set: 80% IDR, 10% USD, 10% SGD.
var currencies = []string{
	"IDR", "IDR", "IDR", "IDR", "IDR", "IDR", "IDR", "IDR", // 8
	"USD",
	"SGD",
}

// buildRequests generates n paymentRequests. dupFraction of them reuse a
// previously-generated txn_id.
func buildRequests(n int, dupFraction float64, rng *rand.Rand) []paymentRequest {
	reqs := make([]paymentRequest, 0, n)
	uniqueIDs := make([]string, 0, n)

	for i := 0; i < n; i++ {
		var txnID string
		if dupFraction > 0 && len(uniqueIDs) > 0 && rng.Float64() < dupFraction {
			// Pick a random previously generated txn_id.
			txnID = uniqueIDs[rng.Intn(len(uniqueIDs))]
		} else {
			txnID = "lt_" + randomHex12(rng)
			uniqueIDs = append(uniqueIDs, txnID)
		}
		reqs = append(reqs, paymentRequest{
			TransactionID: txnID,
			CustomerID:    "cust_" + randomHex8(rng),
			Amount:        int64(1000 + rng.Intn(4999000)),
			Currency:      currencies[rng.Intn(len(currencies))],
		})
	}

	// Shuffle so duplicates are randomly interspersed.
	rng.Shuffle(len(reqs), func(i, j int) { reqs[i], reqs[j] = reqs[j], reqs[i] })
	return reqs
}

// percentile computes the p-th percentile (0–100) from a sorted slice of
// durations.
func percentile(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := (len(sorted) * p / 100)
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// postPayment sends POST /payments with req and returns the HTTP status and
// measured latency.
func postPayment(baseURL string, req paymentRequest) (int, time.Duration) {
	body, _ := json.Marshal(req)
	start := time.Now()
	resp, err := http.Post(baseURL+"/payments", "application/json", bytes.NewReader(body)) //nolint:noctx
	latency := time.Since(start)
	if err != nil {
		return 0, latency
	}
	defer resp.Body.Close()
	// Drain body so the connection can be reused.
	var discard [256]byte
	for {
		n, e := resp.Body.Read(discard[:])
		if n == 0 || e != nil {
			break
		}
	}
	return resp.StatusCode, latency
}

// pollTerminal polls GET /payments/{id} until a terminal state (completed /
// failed) or 30s timeout.
func pollTerminal(baseURL, txnID string, start time.Time) e2eResult {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/payments/" + txnID) //nolint:noctx
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		var body map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()

		s, _ := body["state"].(string)
		if s == "completed" || s == "failed" {
			// For completed transactions, extract the PSP sub-status (approved/declined).
			pspStatus := ""
			if s == "completed" {
				if result, ok := body["result"].(map[string]interface{}); ok {
					pspStatus, _ = result["status"].(string)
				}
			}
			return e2eResult{
				txnID:     txnID,
				state:     s,
				pspStatus: pspStatus,
				elapsed:   time.Since(start),
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return e2eResult{txnID: txnID, state: "timeout", elapsed: time.Since(start), timedOut: true}
}

// fmtDur formats a duration in a human-readable short form.
func fmtDur(d time.Duration) string {
	if d == 0 {
		return "0ms"
	}
	if d < time.Millisecond {
		return fmt.Sprintf("%dµs", d.Microseconds())
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

// ---- main --------------------------------------------------------------------

func main() {
	flag.Parse()

	//nolint:gosec // intentional use of weak RNG for load test
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))

	fmt.Printf("=== yuno-paygate Load Test ===\n")
	fmt.Printf("URL:         %s\n", *flagURL)
	fmt.Printf("Requests:    %d\n", *flagN)
	fmt.Printf("Dup fraction:%.1f%%\n", *flagDup*100)
	fmt.Printf("Burst window:%dms\n", *flagBurstMS)
	fmt.Printf("Workers:     %d\n\n", *flagWorkers)

	// Build the request list.
	reqs := buildRequests(*flagN, *flagDup, rng)

	// Count unique vs duplicate txn_ids.
	seen := make(map[string]bool)
	var dupCount int
	for _, r := range reqs {
		if seen[r.TransactionID] {
			dupCount++
		}
		seen[r.TransactionID] = true
	}
	uniqueCount := len(seen)

	// ---- fire requests -------------------------------------------------------

	// Spread requests evenly across the burst window.
	var intervalNS int64
	if *flagN > 1 && *flagBurstMS > 0 {
		intervalNS = int64(*flagBurstMS) * int64(time.Millisecond) / int64(*flagN)
	}

	// Work channel: each entry is the request index.
	work := make(chan int, *flagN)
	for i := range reqs {
		work <- i
	}
	close(work)

	results := make([]result, *flagN)
	var wg sync.WaitGroup

	// Track submit start time per unique txn_id for E2E latency.
	submitTimes := make(map[string]time.Time)
	var stMu sync.Mutex

	// Atomic ticker to space sends across the burst window.
	var sent atomic.Int64

	overallStart := time.Now()

	wg.Add(*flagWorkers)
	for w := 0; w < *flagWorkers; w++ {
		go func() {
			defer wg.Done()
			for idx := range work {
				// Space out sends.
				if intervalNS > 0 {
					mySlot := sent.Add(1) - 1
					targetNS := overallStart.UnixNano() + mySlot*intervalNS
					sleepFor := time.Duration(targetNS - time.Now().UnixNano())
					if sleepFor > 0 {
						time.Sleep(sleepFor)
					}
				}

				req := reqs[idx]
				sendTime := time.Now()
				code, lat := postPayment(*flagURL, req)
				results[idx] = result{
					txnID:      req.TransactionID,
					statusCode: code,
					latency:    lat,
				}

				// Record the earliest submit time per unique txn_id.
				stMu.Lock()
				if _, exists := submitTimes[req.TransactionID]; !exists {
					submitTimes[req.TransactionID] = sendTime
				}
				stMu.Unlock()
			}
		}()
	}
	wg.Wait()

	// ---- categorise POST results --------------------------------------------

	var (
		count202    int
		count409    int
		count200rep int
		count503    int
		countOther  int
	)
	for _, r := range results {
		switch r.statusCode {
		case http.StatusAccepted:
			count202++
		case http.StatusConflict:
			count409++
		case http.StatusOK:
			count200rep++
		case http.StatusServiceUnavailable:
			count503++
		default:
			countOther++
		}
	}

	// POST latencies.
	postLats := make([]time.Duration, 0, len(results))
	for _, r := range results {
		if r.latency > 0 {
			postLats = append(postLats, r.latency)
		}
	}
	sort.Slice(postLats, func(i, j int) bool { return postLats[i] < postLats[j] })

	// ---- poll terminal states for each unique txn_id ------------------------

	fmt.Printf("Polling terminal states for %d unique transactions (30s timeout each)...\n\n", uniqueCount)

	e2eCh := make(chan e2eResult, uniqueCount)
	polled := make(map[string]bool)

	// Semaphore gates poll concurrency so we don't fire one goroutine per txn_id.
	pollSem := make(chan struct{}, *flagPollWorkers)

	stMu.Lock()
	for id, st := range submitTimes {
		if !polled[id] {
			polled[id] = true
			pollSem <- struct{}{}
			go func(txnID string, start time.Time) {
				defer func() { <-pollSem }()
				e2eCh <- pollTerminal(*flagURL, txnID, start)
			}(id, st)
		}
	}
	stMu.Unlock()

	var (
		e2eApproved  int
		e2eDeclined  int
		e2eFailed    int
		e2eTimedOut  int
		e2eDurations []time.Duration
	)

	for i := 0; i < len(polled); i++ {
		r := <-e2eCh
		e2eDurations = append(e2eDurations, r.elapsed)
		switch {
		case r.timedOut:
			e2eTimedOut++
		case r.state == "completed" && r.pspStatus == "declined":
			e2eDeclined++
		case r.state == "completed":
			e2eApproved++
		case r.state == "failed":
			e2eFailed++
		}
	}
	close(e2eCh)

	sort.Slice(e2eDurations, func(i, j int) bool { return e2eDurations[i] < e2eDurations[j] })

	// ---- print report -------------------------------------------------------

	total := *flagN
	pct := func(n int) string {
		if total == 0 {
			return "  0.0%"
		}
		return fmt.Sprintf("%5.1f%%", float64(n)/float64(total)*100)
	}
	pctU := func(n int) string {
		if uniqueCount == 0 {
			return "  0.0%"
		}
		return fmt.Sprintf("%5.1f%%", float64(n)/float64(uniqueCount)*100)
	}

	fmt.Printf("=== Load Test Report ===\n")
	fmt.Printf("Requests sent:      %d\n", total)
	fmt.Printf("Unique txn_ids:     %d\n", uniqueCount)
	fmt.Printf("Duplicate txn_ids:  %d\n", dupCount)
	fmt.Printf("Burst window:       %dms\n\n", *flagBurstMS)

	fmt.Printf("POST /payments results:\n")
	fmt.Printf("  202 Accepted:     %4d  (%s)\n", count202, pct(count202))
	fmt.Printf("  409 Conflict:     %4d  (%s)\n", count409, pct(count409))
	fmt.Printf("  200 Replay:       %4d  (%s)\n", count200rep, pct(count200rep))
	fmt.Printf("  503 Queue Full:   %4d  (%s)\n", count503, pct(count503))
	fmt.Printf("  Other:            %4d  (%s)\n\n", countOther, pct(countOther))

	fmt.Printf("Enqueue latency (POST):\n")
	fmt.Printf("  p50: %s\n", fmtDur(percentile(postLats, 50)))
	fmt.Printf("  p95: %s\n", fmtDur(percentile(postLats, 95)))
	fmt.Printf("  p99: %s\n\n", fmtDur(percentile(postLats, 99)))

	fmt.Printf("End-to-end latency (submit → terminal):\n")
	fmt.Printf("  p50: %s\n", fmtDur(percentile(e2eDurations, 50)))
	fmt.Printf("  p95: %s\n", fmtDur(percentile(e2eDurations, 95)))
	fmt.Printf("  p99: %s\n\n", fmtDur(percentile(e2eDurations, 99)))

	fmt.Printf("Terminal outcomes (unique txn_ids):\n")
	fmt.Printf("  completed (approved):    %4d  (%s)\n", e2eApproved, pctU(e2eApproved))
	fmt.Printf("  completed (declined):    %4d  (%s)\n", e2eDeclined, pctU(e2eDeclined))
	fmt.Printf("  failed:                  %4d  (%s)\n", e2eFailed, pctU(e2eFailed))
	fmt.Printf("  timed out (no terminal): %4d  (%s)\n", e2eTimedOut, pctU(e2eTimedOut))
}
