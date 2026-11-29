package main

import "codex-pool-proxy/internal/requestlog"

// logger writes the structured records of the pool's components. A record
// logged with a request's context carries that request's request_id.
var logger = requestlog.NewLogger()
