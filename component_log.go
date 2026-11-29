package main

import (
	"math"

	"codex-pool-proxy/internal/requestlog"
)

// logger writes the structured records of the pool's components. A record
// logged with a request's context carries that request's request_id.
var logger = requestlog.NewLogger()

// percent turns a usage fraction into a percentage rounded to one decimal.
func percent(fraction float64) float64 {
	return math.Round(fraction*1000) / 10
}
