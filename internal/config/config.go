// Package config loads service configuration from environment variables with
// sensible defaults. No third-party libraries are used.
package config

import (
	"os"
	"strconv"
)

// Config holds all service configuration.
type Config struct {
	// Port is the TCP port the payment server listens on.
	Port string // PORT, default "8080"

	// PSPURL is the endpoint used to authorize payments.
	PSPURL string // PSP_URL, default "http://localhost:9090/authorize"

	// RateRPS is the maximum requests-per-second sent to the PSP.
	RateRPS float64 // RATE_RPS, default 50

	// WorkerConcurrency is the number of goroutines draining the queue.
	WorkerConcurrency int // WORKER_CONCURRENCY, default 32

	// QueueCapacity is the maximum number of jobs buffered in the channel.
	QueueCapacity int // QUEUE_CAPACITY, default 50000

	// IdempotencyTTLSeconds is how long completed/failed records are cached.
	IdempotencyTTLSeconds int // IDEMPOTENCY_TTL_SECONDS, default 600

	// PSPTimeoutMS is the per-request HTTP timeout to the PSP in milliseconds.
	PSPTimeoutMS int // PSP_TIMEOUT_MS, default 2000

	// DrainTimeoutSeconds is the maximum time allowed for graceful shutdown.
	DrainTimeoutSeconds int // DRAIN_TIMEOUT_SECONDS, default 10

	// BreakerThreshold is the consecutive failure count that opens the breaker.
	BreakerThreshold int // BREAKER_THRESHOLD, default 10

	// BreakerCooldownSeconds is the time the breaker waits before half-opening.
	BreakerCooldownSeconds int // BREAKER_COOLDOWN_SECONDS, default 30

	// MockPSPFailureRate is the probability [0,1) that the mock PSP returns 502.
	MockPSPFailureRate float64 // MOCK_PSP_FAILURE_RATE, default 0.07

	// MockPSPPort is the port the mock PSP binary listens on.
	MockPSPPort string // MOCK_PSP_PORT, default "9090"
}

// Load reads configuration from environment variables, falling back to
// hardcoded defaults for any variable that is absent or unparseable.
func Load() Config {
	return Config{
		Port:                   envString("PORT", "8080"),
		PSPURL:                 envString("PSP_URL", "http://localhost:9090/authorize"),
		RateRPS:                envFloat64("RATE_RPS", 50),
		WorkerConcurrency:      envInt("WORKER_CONCURRENCY", 32),
		QueueCapacity:          envInt("QUEUE_CAPACITY", 50000),
		IdempotencyTTLSeconds:  envInt("IDEMPOTENCY_TTL_SECONDS", 600),
		PSPTimeoutMS:           envInt("PSP_TIMEOUT_MS", 2000),
		DrainTimeoutSeconds:    envInt("DRAIN_TIMEOUT_SECONDS", 10),
		BreakerThreshold:       envInt("BREAKER_THRESHOLD", 10),
		BreakerCooldownSeconds: envInt("BREAKER_COOLDOWN_SECONDS", 30),
		MockPSPFailureRate:     envFloat64("MOCK_PSP_FAILURE_RATE", 0.07),
		MockPSPPort:            envString("MOCK_PSP_PORT", "9090"),
	}
}

// envString returns the value of the named environment variable, or def if the
// variable is not set or is empty.
func envString(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envFloat64 returns the float64 value of the named environment variable, or
// def if the variable is absent, empty, or cannot be parsed.
func envFloat64(key string, def float64) float64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

// envInt returns the int value of the named environment variable, or def if
// the variable is absent, empty, or cannot be parsed.
func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return i
}
