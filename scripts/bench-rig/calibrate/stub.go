//go:build ignore

// Command stub stands in for Hardcount's usage routes, to check the load
// generator. It takes a known time for each request and counts the events, so
// calibrate.sh can compare what ingest.js reports with what really happened.
// Run it with calibrate.sh.
//
//	DELAY_MS      time for each request
//	RAMP_US       microseconds added for every request before this one
//	TAIL_PCT      percent of requests that take TAIL_MS instead, a whole number
//	TAIL_MS       time for those
//	FAIL_PCT      percent of requests answered 500, which must not be counted
//	MAX_INFLIGHT  most requests at once; above it the answer is 503
//
// /count also has "duplicates": how many idempotency keys came more than once.
// It must be zero, also over several runs.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	delayMs, _ := strconv.Atoi(os.Getenv("DELAY_MS"))
	delay := time.Duration(delayMs) * time.Millisecond
	failPct, _ := strconv.Atoi(os.Getenv("FAIL_PCT"))
	// Choose the slow requests by their number and not at random, so their
	// share is exact. With TAIL_PCT=5 the true p99 is TAIL_MS. RAMP_US makes
	// the run slower and slower, to check that ingest.js notices it.
	rampUs, _ := strconv.Atoi(os.Getenv("RAMP_US"))
	tailPct, _ := strconv.Atoi(os.Getenv("TAIL_PCT"))
	tailMs, _ := strconv.Atoi(os.Getenv("TAIL_MS"))
	tail := time.Duration(tailMs) * time.Millisecond
	maxInflight, _ := strconv.Atoi(os.Getenv("MAX_INFLIGHT"))
	if maxInflight <= 0 {
		maxInflight = 1 << 20
	}
	sem := make(chan struct{}, maxInflight)
	var events, requests, rejected, duplicates int64

	// Count the keys that come more than once. Hardcount does not save such an
	// event again, so a load with repeated keys would report events that were
	// never saved.
	var keyMu sync.Mutex
	seenKeys := map[string]struct{}{}
	noteKey := func(k string) {
		if k == "" {
			return
		}
		keyMu.Lock()
		if _, dup := seenKeys[k]; dup {
			atomic.AddInt64(&duplicates, 1)
		} else {
			seenKeys[k] = struct{}{}
		}
		keyMu.Unlock()
	}

	h := func(batch bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			n := int64(1)
			type keyed struct {
				IdempotencyKey string `json:"idempotency_key"`
			}
			if batch {
				var arr []keyed
				if err := json.Unmarshal(body, &arr); err != nil {
					w.WriteHeader(400)
					return
				}
				n = int64(len(arr))
				for _, e := range arr {
					noteKey(e.IdempotencyKey)
				}
			} else {
				var one keyed
				if json.Unmarshal(body, &one) == nil {
					noteKey(one.IdempotencyKey)
				}
			}
			// Refuse what is over the limit, as a busy server does.
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			default:
				atomic.AddInt64(&rejected, 1)
				w.WriteHeader(503)
				return
			}
			// TAIL_PCT percent of the requests are slow.
			seq := atomic.AddInt64(&requests, 0)
			if tailPct > 0 && int(seq)%100 < tailPct {
				time.Sleep(tail)
			} else {
				time.Sleep(delay + time.Duration(seq*int64(rampUs))*time.Microsecond)
			}
			if failPct > 0 && int(atomic.LoadInt64(&requests))%100 < failPct {
				atomic.AddInt64(&requests, 1)
				atomic.AddInt64(&rejected, 1)
				w.WriteHeader(500)
				return
			}
			atomic.AddInt64(&events, n)
			atomic.AddInt64(&requests, 1)
			w.WriteHeader(201)
		}
	}
	http.HandleFunc("/v1/usage-events/batch", h(true))
	http.HandleFunc("/v1/usage-events", h(false))
	// calibrate.sh asks this, to be sure that it talks to the stub that it just
	// started and not to an older one.
	stubID := os.Getenv("STUB_ID")
	http.HandleFunc("/whoami", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, stubID) })
	http.HandleFunc("/count", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"events":%d,"requests":%d,"rejected":%d,"duplicates":%d}`,
			atomic.LoadInt64(&events), atomic.LoadInt64(&requests), atomic.LoadInt64(&rejected), atomic.LoadInt64(&duplicates))
	})
	_ = http.ListenAndServe(":8123", nil)
}
