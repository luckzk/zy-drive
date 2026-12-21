// SPDX-License-Identifier: MPL-2.0
package app

// progate.go — the Pro entitlement seam (v0.73.0, license
// activation A phase v0.73.5). The public repository carries
// only this interface and the UI entry points; license
// activation/verification lives in the private pro module
// (build tag `pro`, zy-drive-pro/license), which
// registers a LicenseManager at startup via
// RegisterLicenseManager. Public builds never register one:
// LicenseStatus reports ProStateUnavailable and every Pro
// feature shows its upgrade path instead of silently
// unlocking.
//
// Developer override: ZYDRIVE_PRO_DEV=1 unlocks Pro for
// local testing, but only in `dev`-tagged builds (see
// prodev_dev.go / prodev_nodev.go). Release builds — public
// and official pro alike — compile the switch out entirely,
// so no environment variable can unlock Pro there.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
)

// ProState is the license state shown in Settings → Pro.
// The string values are the wire contract with the private
// license client (its State constants carry the same values,
// except "unavailable", which only the public seam produces).
type ProState string

const (
	// ProStateUnavailable: this build contains no Pro
	// activation at all (public build, no manager registered).
	ProStateUnavailable ProState = "unavailable"
	// ProStateNotActivated: activation exists, no license yet.
	ProStateNotActivated ProState = "not_activated"
	// ProStateTrial: trial license, entitled.
	ProStateTrial ProState = "trial"
	// ProStateActive: paid license, entitled.
	ProStateActive ProState = "active"
	// ProStateGrace: lease expired but inside the offline
	// grace window; still entitled, must reconnect to refresh.
	ProStateGrace ProState = "grace"
	// ProStateExpired: license (or offline grace) ran out.
	ProStateExpired ProState = "expired"
	// ProStateRevoked: license revoked (refund / operator).
	ProStateRevoked ProState = "revoked"
)

// ProStatus is the Settings-page view of the license.
// Timestamps are Unix seconds; zero means "not applicable"
// (e.g. a lifetime license has no LicenseExpiresAt).
type ProStatus struct {
	State            ProState `json:"state"`
	Entitled         bool     `json:"entitled"`
	Tier             string   `json:"tier,omitempty"`
	LicenseExpiresAt int64    `json:"licenseExpiresAt,omitempty"`
	GraceUntil       int64    `json:"graceUntil,omitempty"`
	RefreshAfter     int64    `json:"refreshAfter,omitempty"`
}

// LicenseManager is implemented by the private pro module's
// license client (adapted in cmd/desktop, build tag `pro`).
// Status must be cheap and non-blocking: ProEntitled calls
// it on feature gates. The action methods may hit the
// network and return the post-action status.
type LicenseManager interface {
	Status() ProStatus
	Activate(ctx context.Context, ticket string) (ProStatus, error)
	Deactivate(ctx context.Context) (ProStatus, error)
	RefreshNow(ctx context.Context) (ProStatus, error)
}

// licenseManagerHolder wraps the interface for atomic.Value
// (storing an interface directly panics when concrete types
// differ between stores).
type licenseManagerHolder struct{ m LicenseManager }

var licenseManager atomic.Value // licenseManagerHolder

// RegisterLicenseManager installs the pro module's license
// manager. Called once at startup by pro builds; public
// builds never call it. Registering nil unregisters (tests).
func RegisterLicenseManager(m LicenseManager) {
	licenseManager.Store(licenseManagerHolder{m: m})
}

func currentLicenseManager() LicenseManager {
	if h, ok := licenseManager.Load().(licenseManagerHolder); ok {
		return h.m
	}
	return nil
}

// LicenseStatus reports the current license state. With no
// manager registered (public build) it is
// ProStateUnavailable — an honest empty state, never a
// fabricated "not activated".
func LicenseStatus() ProStatus {
	if m := currentLicenseManager(); m != nil {
		return m.Status()
	}
	return ProStatus{State: ProStateUnavailable}
}

// ProEntitled is the single gate every Pro feature checks:
// the dev-build override, or the registered manager's
// current entitlement.
func ProEntitled() bool {
	if devOverride() {
		return true
	}
	if m := currentLicenseManager(); m != nil {
		return m.Status().Entitled
	}
	return false
}

// errProUnavailable is returned by the license actions in
// builds without Pro activation. The wording is user-facing
// (Settings → Pro shows it via Toast).
var errProUnavailable = errors.New("此构建不含 Pro 激活")

func activateLicense(ctx context.Context, ticket string) (ProStatus, error) {
	m := currentLicenseManager()
	if m == nil {
		return LicenseStatus(), errProUnavailable
	}
	ticket = strings.TrimSpace(ticket)
	if ticket == "" {
		return m.Status(), errors.New("请先粘贴激活票据")
	}
	return m.Activate(ctx, ticket)
}

func deactivateLicense(ctx context.Context) (ProStatus, error) {
	m := currentLicenseManager()
	if m == nil {
		return LicenseStatus(), errProUnavailable
	}
	return m.Deactivate(ctx)
}

func refreshLicense(ctx context.Context) (ProStatus, error) {
	m := currentLicenseManager()
	if m == nil {
		return LicenseStatus(), errProUnavailable
	}
	return m.RefreshNow(ctx)
}
