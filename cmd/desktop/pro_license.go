// SPDX-License-Identifier: MPL-2.0
//go:build pro

package main

// pro_license.go — official-build license wiring (build tag
// `pro`). The license client itself lives in the private
// zy-drive-pro module; this file only constructs it with the
// desktop's config dir and secret store, adapts it to
// app.LicenseManager, and registers it with the public seam
// (internal/app/progate.go). Public builds compile
// pro_license_stub.go instead and never see this import.

import (
	"context"
	"log"

	"github.com/luckzk/zy-drive-pro/license"

	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/auth"
)

// licenseAdapter converts license.Status to app.ProStatus.
// The State string values are identical by contract, so the
// conversion is a direct cast.
type licenseAdapter struct{ client *license.Client }

func (a licenseAdapter) Status() app.ProStatus {
	return toProStatus(a.client.Status())
}

func (a licenseAdapter) Activate(ctx context.Context, ticket string) (app.ProStatus, error) {
	st, err := a.client.Activate(ctx, ticket)
	return toProStatus(st), err
}

func (a licenseAdapter) Deactivate(ctx context.Context) (app.ProStatus, error) {
	st, err := a.client.Deactivate(ctx)
	return toProStatus(st), err
}

func (a licenseAdapter) RefreshNow(ctx context.Context) (app.ProStatus, error) {
	st, err := a.client.RefreshNow(ctx)
	return toProStatus(st), err
}

func toProStatus(st license.Status) app.ProStatus {
	return app.ProStatus{
		State:            app.ProState(st.State),
		Entitled:         st.Entitled,
		Tier:             st.Tier,
		LicenseExpiresAt: st.LicenseExpiresAt,
		GraceUntil:       st.GraceUntil,
		RefreshAfter:     st.RefreshAfter,
	}
}

// registerProLicense constructs the license client and
// registers it with the Pro seam. BaseURL is left empty: the
// private module owns the license-service address (constant
// + environment override there, never in the public repo).
// A construction failure is logged, never fatal — the app
// starts as free/unavailable rather than not at all.
func registerProLicense(configDir string, secrets *auth.SecretsStore) {
	client, err := license.New(license.Config{
		ConfigDir: configDir,
		Seal:      secrets.Encrypt,
		Open:      secrets.Decrypt,
	})
	if err != nil {
		log.Printf("desktop: license client unavailable, Pro activation off this run: %v", err)
		return
	}
	app.RegisterLicenseManager(licenseAdapter{client: client})
	log.Printf("desktop: Pro license manager registered (state %s)", client.Status().State)
}
