// SPDX-License-Identifier: MPL-2.0
//go:build !dev

package app

// devOverride is always false outside `dev`-tagged builds:
// release builds (public and official pro alike) contain no
// environment-variable Pro unlock.
func devOverride() bool { return false }
