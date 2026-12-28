// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/storage/providers/drime"
)

// DrimeWorkspaceList is the add-mount wizard's workspace picker
// payload: the workspaces the token can see plus WHICH account
// the token belongs to. AccountID is "" when the identity lookup
// (GET /users/me) failed — the picker then greys nothing out
// (unknown account must not mark another account's workspace as
// already added), and the save-time guard still catches a true
// duplicate.
type DrimeWorkspaceList struct {
	AccountID  string
	Workspaces []drime.Workspace
}

// ListDrimeWorkspaces returns the workspaces a Drime personal access
// token can see, personal workspace (id 0) first — the add-mount
// wizard's picker (V0.9.0, item 5). The user picks from the list
// instead of typing a workspace number; a single workspace (only
// the personal one) means the wizard auto-selects it. An empty or
// wrong token fails here with a plain-language error before any
// mount is created.
//
// The account identity rides along (best effort): the picker marks
// already-added workspaces per account, because a second Drime
// account's personal space (also id 0) is NOT the first account's.
func (a *App) ListDrimeWorkspaces(ctx context.Context, accessToken string) (DrimeWorkspaceList, error) {
	if strings.TrimSpace(accessToken) == "" {
		return DrimeWorkspaceList{}, fmt.Errorf("app: 请先粘贴个人访问令牌，才能拉工作区列表")
	}
	type result struct {
		ws  []drime.Workspace
		id  string
		err error
	}
	wsCh := make(chan result, 1)
	idCh := make(chan result, 1)
	go func() {
		ws, err := drime.ListWorkspaces(ctx, "", accessToken)
		wsCh <- result{ws: ws, err: err}
	}()
	go func() {
		id, err := drime.FetchAccountID(ctx, "", accessToken, netproxy.Current())
		idCh <- result{id: id, err: err}
	}()
	wsRes, idRes := <-wsCh, <-idCh
	if wsRes.err != nil {
		return DrimeWorkspaceList{}, wsRes.err
	}
	out := DrimeWorkspaceList{Workspaces: wsRes.ws}
	if idRes.err == nil {
		out.AccountID = idRes.id
	} else {
		log.Printf("drime: account identity lookup failed (picker greys nothing): %v", idRes.err)
	}
	return out, nil
}

// resolveDrimeAccount fills in.DrimeAccountID from the token
// itself (GET /users/me) before the duplicate guard and the save,
// so the persisted identity is the server's answer, not whatever
// the form claims. Best effort: a failed lookup keeps the
// identity the wizard learned when it fetched the workspace list
// for this same token (in.DrimeAccountID as supplied — that fetch
// ran the same /users/me and the wizard clears it when the token
// is edited), and "" when neither knows — the guard then falls
// back to the old workspace-only判定 instead of blocking the
// save outright (an unverified/offline save must stay possible).
//
// SkipProbe saves do not fetch: skip-probe is the no-network save
// (tested-just-now or save-unverified), and it must stay usable
// offline — the supplied identity (or unknown) is what it gets.
func (a *App) resolveDrimeAccount(ctx context.Context, in *AddMountInput) {
	if in.Provider != domain.ProviderDrime || strings.TrimSpace(in.AccessToken) == "" || in.SkipProbe {
		return
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	id, err := drime.FetchAccountID(fetchCtx, in.APIBase, in.AccessToken,
		a.resolveMountProxyConfig(strings.TrimSpace(in.ProxyRef)))
	if err != nil {
		log.Printf("drime: account identity lookup at save failed (keeping supplied %q): %v",
			strings.TrimSpace(in.DrimeAccountID), err)
		return
	}
	in.DrimeAccountID = id
}

// drimeDuplicate reports whether binding workspace wantWs for
// account wantAccount collides with an existing mount bound to
// existWs for existAccount. The workspace alone is not identity:
// every account has a personal space id 0.
//
// Migration口径 for mounts saved before the account id was
// persisted (existAccount == ""): when the incoming account IS
// known, an unknown-account mount does not block — it may well
// be another account's space, and blocking would re-create the
// multi-account false positive. The price is that re-adding the
// SAME account's workspace against a legacy mount slips through
// once; re-authorizing that legacy mount backfills its account
// id and the guard is exact from then on. When the incoming
// account is unknown (identity lookup failed, offline save), the
// old workspace-only判定 applies: we cannot prove it is a
// different account, so a same-workspace mount blocks.
func drimeDuplicate(wantWs, wantAccount, existWs, existAccount string) bool {
	if wantWs != existWs {
		return false
	}
	if strings.TrimSpace(wantAccount) == "" {
		return true
	}
	return strings.TrimSpace(existAccount) != "" &&
		strings.TrimSpace(existAccount) == strings.TrimSpace(wantAccount)
}
