// SPDX-License-Identifier: MPL-2.0
package agentrun

import (
	"github.com/luckzk/zy-drive/internal/agentapi"
)

// ImportBundle decrypts a bundle file and installs its mounts and
// jobs (see app.ImportBundle), archives the received bundle
// verbatim under bundles/<jobID>.json (v0.24.0, one file per job —
// a whole-Agent bundle is split per task), then re-registers every
// job with the scheduler so a newly imported daily job starts
// firing on its own clock without an Agent restart (in-process
// callers; the CLI import path restarts the Agent instead — see
// cmd/agent).
func (r *Runner) ImportBundle(data []byte, passphrase string) (*agentapi.Bundle, error) {
	bundle, err := r.app.ImportBundle(data, passphrase)
	if err != nil {
		return nil, err
	}
	if err := r.archiveBundle(data, bundle); err != nil {
		return bundle, err
	}
	if err := r.RegisterJobs(); err != nil {
		return bundle, err
	}
	return bundle, nil
}
