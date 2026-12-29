// SPDX-License-Identifier: MPL-2.0
package app

// parallel.go — bounded fan-out for request batches
// (2026-12-29 user: 能并行就并行，不要都是串行）.
//
// The rule across the app: independent requests run
// bounded-parallel; same-account token-sensitive work
// (mount build, quota probe) serialises per account via
// accountlock.go; provider rate limits keep their existing
// backoffs. Callers write results into indexed slots, so
// output order never depends on completion order, and one
// item's failure stays that item's failure.

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// parallelDo runs fn(i) for i in [0,n) with at most limit
// workers. After ctx is cancelled, remaining items still
// get their fn call with the cancelled ctx so callers can
// record the cancellation per item — provider calls then
// fail fast on the dead context instead of the item
// silently vanishing.
//
// A panic in fn is recovered per item and returned in the
// matching slot of the result (nil for items that did not
// panic): fn runs on a worker goroutine, so an unrecovered
// panic would escape the RPC layer's recover and crash the
// whole core. Callers that collect per-item errors in
// indexed slots MUST merge a non-nil slot into their own
// error slot — the panicking fn may never have written it,
// and an untouched slot otherwise reads as success.
func parallelDo(ctx context.Context, n, limit int, fn func(i int)) []error {
	if n <= 0 {
		return nil
	}
	if limit < 1 {
		limit = 1
	}
	if limit > n {
		limit = n
	}
	panicErrs := make([]error, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < limit; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				func() {
					defer func() {
						if r := recover(); r != nil {
							panicErrs[i] = fmt.Errorf("parallel item %d panicked: %v", i, r)
							log.Printf("parallel: item %d panicked: %v\n%s", i, r, debug.Stack())
						}
					}()
					fn(i)
				}()
			}
		}()
	}
	wg.Wait()
	return panicErrs
}
