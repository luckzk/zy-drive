// SPDX-License-Identifier: MPL-2.0
package app

// progate.go — the Pro entitlement seam (v0.73.0). The
// public repository carries only the interface and the UI
// entry points; license activation/verification lives in
// the private pro module (build tag `pro`), which installs
// a checker via SetProChecker at startup. Until then the
// default checker reports not-entitled, so Pro features
// show their upgrade path instead of silently unlocking.
//
// Developer override: ZYDRIVE_PRO_DEV=1 unlocks Pro for
// local testing (the maintainer's Mac verification of File
// Provider needs it before the pro module exists). It is
// read once at startup and never persisted.

import (
	"os"
	"sync/atomic"
)

// ProChecker reports whether the current install holds a
// valid Pro entitlement right now. Expired subscriptions
// report false; grace-period policy belongs to the pro
// module, not here.
type ProChecker func() bool

var proChecker atomic.Value // ProChecker

// SetProChecker installs the pro module's checker. Called
// once at startup by pro builds; public builds never call it.
func SetProChecker(fn ProChecker) {
	if fn != nil {
		proChecker.Store(fn)
	}
}

// ProEntitled is the single gate every Pro feature checks.
func ProEntitled() bool {
	if os.Getenv("ZYDRIVE_PRO_DEV") == "1" {
		return true
	}
	if fn, ok := proChecker.Load().(ProChecker); ok && fn != nil {
		return fn()
	}
	return false
}
