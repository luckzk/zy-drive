// SPDX-License-Identifier: MPL-2.0
//go:build !pro

package main

import "github.com/luckzk/zy-drive/internal/auth"

// registerProLicense is a no-op in public builds: no license
// manager is registered, so the Pro seam reports
// "unavailable" (此构建不含 Pro 激活). Official builds
// compile pro_license.go (build tag `pro`) instead.
func registerProLicense(_ string, _ *auth.SecretsStore) {}
