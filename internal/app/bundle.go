// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// bundle.go is the encrypted config bundle: one way cloud
// credentials move from the desktop to a self-hosted Agent.
// The other way is the one-click push (App.PushTaskBundleToAgent):
// the same per-task bundle (agentapi.Bundle) sent as plaintext
// JSON to POST /api/bundles over the SSH tunnel, authenticated
// by the Agent API token — no passphrase, no bundle file. The
// file export below stays passphrase-encrypted either way.
//
// The model (docs/monetization.md, user decision 2026-11-25):
// Agent scheduled runs are a Pro feature sold as functionality —
// we do not run a server, there is no account/subscription system,
// and credentials never pass through any of our machines. The user
// exports this bundle on the desktop, copies the file to their own
// server themselves (scp / USB / ...), and runs
// `zy-drive-agent import --file <bundle>` there, typing the same
// passphrase. The bundle is AES-256-GCM encrypted under a
// passphrase-derived key (PBKDF2-SHA256, 100k iterations); the
// Agent re-encrypts each credential with its own master key on
// import and never stores the passphrase.

// ExportResult is the single return value of ExportAgentBundle:
// the bundle file path, plus the jobs that were NOT exported (with
// the reason each) — a job that touches a local folder cannot run
// on a server, so it is skipped openly instead of failing the
// whole export or silently vanishing.
type ExportResult struct {
	Path    string   `json:"path"`
	Skipped []string `json:"skipped,omitempty"`
	// Note carries a one-line human note about the export (v0.24.0:
	// when a task's delete switch follows the Agent default).
	Note string `json:"note,omitempty"`
}

// ExportAgentBundle builds the encrypted bundle for one Agent —
// its jobs plus every mount those jobs touch — and writes it to a
// file. It returns the file path; the desktop shows it so the user
// knows what to copy to the server. Jobs that run locally are
// never included (they cannot run on a server), and neither are
// local-folder mounts (a server has no access to this Mac's disk):
// a job whose source or target is a local folder is skipped with a
// reason in ExportResult.Skipped.
func (a *App) ExportAgentBundle(ctx context.Context, agentID, passphrase string) (*ExportResult, error) {
	ag := a.agentSnapshot(agentID)
	if ag == nil {
		return nil, errUnknownAgent
	}
	if a.secrets == nil {
		return nil, fmt.Errorf("app: 凭证存储还没初始化（主密钥缺失），请重启应用再试")
	}
	jobs := a.jobsForAgent(agentID)
	if len(jobs) == 0 {
		return nil, fmt.Errorf("app: Agent %q 还没有同步任务，先建一个跑在它上面的任务再导出", ag.Name)
	}
	res := &ExportResult{}
	var exportable []*domain.SyncJob
	for _, j := range jobs {
		if reason := a.jobAgentBlocker(j); reason != "" {
			res.Skipped = append(res.Skipped, fmt.Sprintf("任务 %q 没导出：%s", j.Name, reason))
			continue
		}
		exportable = append(exportable, j)
	}
	if len(exportable) == 0 {
		return nil, fmt.Errorf("app: Agent %q 的任务都用到了本地文件夹，服务器上跑不了，没有可导出的任务", ag.Name)
	}
	// Every mount the exportable jobs touch (cloud mounts only).
	mountIDs := map[string]bool{}
	for _, j := range exportable {
		for _, id := range []string{j.SrcMount, j.DstMount} {
			if id != "" && id != domain.LocalMountID {
				mountIDs[id] = true
			}
		}
	}
	persisted := map[string]persistedMount{}
	if a.DB != nil {
		for _, pm := range a.listPersistedMounts() {
			persisted[pm.Mount.ID] = pm
		}
	}
	bundle := &agentapi.Bundle{AgentName: ag.Name}
	for id := range mountIDs {
		h, ok := a.Mount(id)
		if !ok {
			return nil, fmt.Errorf("app: 任务用到的网盘在本机上找不到，先检查它还在不在")
		}
		pm, ok := persisted[id]
		if !ok {
			return nil, fmt.Errorf("app: 网盘 %q 没有保存的配置，导出不了", h.Mount.DisplayName)
		}
		creds, found, err := a.decryptMountCreds(h.Mount.AccountID)
		if err != nil {
			return nil, fmt.Errorf("app: 读网盘 %q 的凭证失败：%w", h.Mount.DisplayName, err)
		}
		if !found {
			return nil, fmt.Errorf("app: 网盘 %q 没有保存的凭证，导出不了", h.Mount.DisplayName)
		}
		bundle.Mounts = append(bundle.Mounts, agentapi.BundleMount{
			Mount:  *h.Mount,
			Config: pm.Config,
			Credentials: agentapi.BundleCredentials{
				AccessKey: creds.AccessKey, SecretKey: creds.SecretKey,
				AccessToken: creds.AccessToken, RefreshToken: creds.RefreshToken,
				ClientSecret: creds.ClientSecret,
				MegaSession:  creds.MegaSession, MegaMasterKey: creds.MegaMasterKey,
				Cloud189SessionKey: creds.Cloud189SessionKey, Cloud189SessionSecret: creds.Cloud189SessionSecret,
				Cloud189FamilySessionKey: creds.Cloud189FamilySessionKey, Cloud189FamilySessionSecret: creds.Cloud189FamilySessionSecret,
				Cloud189DeviceID: creds.Cloud189DeviceID, Cloud189UserFinger: creds.Cloud189UserFinger,
			},
		})
	}
	for _, j := range exportable {
		bundle.Jobs = append(bundle.Jobs, *j)
	}
	data, err := agentapi.EncryptBundle(bundle, passphrase)
	if err != nil {
		return nil, err
	}
	dir := ""
	if s, err := a.GetSettings(); err == nil && strings.TrimSpace(s.DownloadDir) != "" {
		dir = s.DownloadDir
	}
	if dir == "" {
		dir = os.TempDir()
	}
	name := fmt.Sprintf("zy-drive-agent-bundle-%s-%s.json", agentID, time.Now().Format("20060102-150405"))
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return nil, fmt.Errorf("app: 写配置包失败：%w", err)
	}
	res.Path = path
	return res, nil
}

// ExportAgentTaskBundle builds the encrypted bundle for ONE task
// (v0.24.0 per-task model): that task plus the 1–2 mounts it
// touches, scope "task", format version 2. It reuses the whole-Agent
// export's mount collection, encryption and write discipline, only
// the job scope narrows from "every exportable job on the Agent" to
// this one job. A local-folder job is refused outright (it cannot
// run on a server); a nil DeleteEnabled is exported as-is and the
// result notes that the delete switch follows the Agent's global
// default on the Agent side (the global setting itself never
// travels in a bundle).
func (a *App) ExportAgentTaskBundle(ctx context.Context, agentID, jobID, passphrase string) (*ExportResult, error) {
	_ = ctx
	bundle, err := a.buildAgentTaskBundle(agentID, jobID)
	if err != nil {
		return nil, err
	}
	job := &bundle.Jobs[0]
	data, err := agentapi.EncryptBundle(bundle, passphrase)
	if err != nil {
		return nil, err
	}
	dir := ""
	if s, err := a.GetSettings(); err == nil && strings.TrimSpace(s.DownloadDir) != "" {
		dir = s.DownloadDir
	}
	if dir == "" {
		dir = os.TempDir()
	}
	name := fmt.Sprintf("zy-drive-agent-bundle-task-%s-%s.json", job.ID, time.Now().Format("20060102-150405"))
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return nil, fmt.Errorf("app: 写配置包失败：%w", err)
	}
	res := &ExportResult{Path: path}
	if job.DeleteEnabled == nil {
		res.Note = "删除开关跟随 Agent 全局默认值"
	}
	return res, nil
}

// buildAgentTaskBundle constructs the plaintext per-task bundle
// for ONE job (v0.24.0 per-task model): that task plus the 1–2
// mounts it touches, scope "task", format version 2. It only
// constructs — no encryption, no file write — so both the file
// export (ExportAgentTaskBundle, which encrypts it) and the
// one-click push (PushTaskBundleToAgent, which sends it as
// plaintext JSON over the tunnel) share the exact same bundle.
// A local-folder job is refused outright (it cannot run on a
// server); a nil DeleteEnabled is exported as-is and the caller
// notes that the delete switch follows the Agent's global
// default on the Agent side (the global setting itself never
// travels in a bundle). ExportedAt is stamped here (not only in
// EncryptBundle) so the old-package guard (#8) also works for
// the push path, where nothing re-stamps it.
func (a *App) buildAgentTaskBundle(agentID, jobID string) (*agentapi.Bundle, error) {
	var job *domain.SyncJob
	for _, j := range a.ListSyncJobs() {
		if j.ID == jobID {
			job = j
			break
		}
	}
	if job == nil {
		return nil, errUnknownJob
	}
	if job.RunOn == domain.RunOnLocal {
		return nil, fmt.Errorf("app: 任务 %q 在本机上跑，不用导出到 Agent", job.Name)
	}
	if reason := a.jobAgentBlocker(job); reason != "" {
		return nil, fmt.Errorf("app: 任务 %q 没导出：%s", job.Name, reason)
	}
	// The target Agent is the job's own AgentID (RunOn=server with
	// no AgentID means the default Agent) — never a fresh choice.
	target := job.AgentID
	if target == "" {
		if def := a.DefaultAgent(); def != nil {
			target = def.ID
		}
	}
	if agentID != "" {
		target = agentID
	}
	ag := a.agentSnapshot(target)
	if ag == nil {
		return nil, errUnknownAgent
	}
	if a.secrets == nil {
		return nil, fmt.Errorf("app: 凭证存储还没初始化（主密钥缺失），请重启应用再试")
	}
	mountIDs := map[string]bool{}
	for _, id := range []string{job.SrcMount, job.DstMount} {
		if id != "" && id != domain.LocalMountID {
			mountIDs[id] = true
		}
	}
	persisted := map[string]persistedMount{}
	if a.DB != nil {
		for _, pm := range a.listPersistedMounts() {
			persisted[pm.Mount.ID] = pm
		}
	}
	bundle := &agentapi.Bundle{AgentName: ag.Name, Scope: "task", TaskID: job.ID, Version: 2, ExportedAt: time.Now().UTC()}
	for id := range mountIDs {
		h, ok := a.Mount(id)
		if !ok {
			return nil, fmt.Errorf("app: 任务用到的网盘在本机上找不到，先检查它还在不在")
		}
		pm, ok := persisted[id]
		if !ok {
			return nil, fmt.Errorf("app: 网盘 %q 没有保存的配置，导出不了", h.Mount.DisplayName)
		}
		creds, found, err := a.decryptMountCreds(h.Mount.AccountID)
		if err != nil {
			return nil, fmt.Errorf("app: 读网盘 %q 的凭证失败：%w", h.Mount.DisplayName, err)
		}
		if !found {
			return nil, fmt.Errorf("app: 网盘 %q 没有保存的凭证，导出不了", h.Mount.DisplayName)
		}
		bundle.Mounts = append(bundle.Mounts, agentapi.BundleMount{
			Mount:  *h.Mount,
			Config: pm.Config,
			Credentials: agentapi.BundleCredentials{
				AccessKey: creds.AccessKey, SecretKey: creds.SecretKey,
				AccessToken: creds.AccessToken, RefreshToken: creds.RefreshToken,
				ClientSecret: creds.ClientSecret,
				MegaSession:  creds.MegaSession, MegaMasterKey: creds.MegaMasterKey,
				Cloud189SessionKey: creds.Cloud189SessionKey, Cloud189SessionSecret: creds.Cloud189SessionSecret,
				Cloud189FamilySessionKey: creds.Cloud189FamilySessionKey, Cloud189FamilySessionSecret: creds.Cloud189FamilySessionSecret,
				Cloud189DeviceID: creds.Cloud189DeviceID, Cloud189UserFinger: creds.Cloud189UserFinger,
			},
		})
	}
	bundle.Jobs = append(bundle.Jobs, *job)
	return bundle, nil
}

// jobAgentBlocker returns why a job cannot run on a server Agent
// ("" when it can): either side is a local folder — the pseudo
// mount "local", or a mount whose provider is local. Such jobs
// stay desktop-only; the export skips them openly.
func (a *App) jobAgentBlocker(j *domain.SyncJob) string {
	for _, id := range []string{j.SrcMount, j.DstMount} {
		if id == domain.LocalMountID {
			return "用到了本地文件夹，服务器上没有这台电脑的磁盘"
		}
		if h, ok := a.Mount(id); ok && h.Mount.Provider == domain.ProviderLocal {
			return fmt.Sprintf("用到了本地文件夹网盘 %q，服务器上没有这台电脑的磁盘", h.Mount.DisplayName)
		}
	}
	return ""
}

// jobsForAgent returns the stored jobs that execute on one Agent:
// RunOn=agent with that AgentID, plus RunOn=server jobs when this
// Agent is the default (RunOnServer predates the Agent list and
// means "the default Agent").
func (a *App) jobsForAgent(agentID string) []*domain.SyncJob {
	var out []*domain.SyncJob
	def := a.DefaultAgent()
	for _, j := range a.ListSyncJobs() {
		if j.RunOn == domain.RunOnLocal {
			continue
		}
		if j.AgentID == agentID {
			out = append(out, j)
			continue
		}
		if j.RunOn == domain.RunOnServer && j.AgentID == "" && def != nil && def.ID == agentID {
			out = append(out, j)
		}
	}
	return out
}

type persistedMount struct {
	Mount  *domain.Mount
	Config map[string]string
}

func (a *App) listPersistedMounts() []persistedMount {
	if a.DB == nil {
		return nil
	}
	persisted, err := a.DB.ListMounts()
	if err != nil {
		return nil
	}
	out := make([]persistedMount, 0, len(persisted))
	for _, pm := range persisted {
		out = append(out, persistedMount{Mount: pm.Mount, Config: pm.Config})
	}
	return out
}

// ImportBundle decrypts a bundle file and installs its mounts and
// jobs into this App's database. Every mount is built first (any
// failure aborts the whole import — no half-imported state); then
// each credential is re-encrypted with this machine's master key
// and the mount row + secret are saved in one transaction, and the
// live provider is swapped in. Jobs are validated and saved, and
// the caller (the Agent runner) re-registers them with the
// scheduler. Existing mounts/jobs with the same ID are replaced.
func (a *App) ImportBundle(data []byte, passphrase string) (*agentapi.Bundle, error) {
	if a.secrets == nil {
		return nil, fmt.Errorf("app: 凭证存储还没初始化（主密钥缺失），请重启应用再试")
	}
	bundle, err := agentapi.DecryptBundle(data, passphrase)
	if err != nil {
		return nil, err
	}
	return a.installBundle(bundle)
}

// ImportBundlePlain installs an already-decoded (plaintext)
// bundle — the one-click push path (POST /api/bundles), where
// there is no passphrase and no encrypted envelope to open.
// Same semantics as ImportBundle otherwise: task-ID allowlist,
// RunOn=local refusal, old-package guard (#8), two-phase
// install (build every provider first, then persist + swap
// handles, credentials re-encrypted with this machine's master
// key). A bundle with no ExportedAt is stamped "now" so the
// old-package guard has something to compare against instead
// of silently skipping it.
func (a *App) ImportBundlePlain(bundle *agentapi.Bundle) (*agentapi.Bundle, error) {
	if a.secrets == nil {
		return nil, fmt.Errorf("app: 凭证存储还没初始化（主密钥缺失），请重启应用再试")
	}
	if bundle == nil {
		return nil, fmt.Errorf("app: 配置包为空，导不了")
	}
	if bundle.ExportedAt.IsZero() {
		bundle.ExportedAt = time.Now().UTC()
	}
	return a.installBundle(bundle)
}

// installBundle is the shared install half of ImportBundle /
// ImportBundlePlain: validation + two-phase install. The caller
// owns decryption (or the lack of it).
func (a *App) installBundle(bundle *agentapi.Bundle) (*agentapi.Bundle, error) {
	if err := agentapi.ValidateTaskBundle(bundle); err != nil {
		return nil, err
	}
	// Bundle file names are derived from job IDs (§3.1 allowlist):
	// reject a crafted bundle whose job ID could escape bundles/.
	for _, j := range bundle.Jobs {
		if !agentapi.ValidJobID(j.ID) {
			return nil, fmt.Errorf("app: 配置包里的任务不合法，导不了")
		}
	}
	// A job that runs on the desktop can never run on an Agent
	// (B6d, whole-Agent scope too): importing it would write a
	// failure run record + retry every 02:00, forever.
	for _, j := range bundle.Jobs {
		if j.RunOn == domain.RunOnLocal {
			return nil, fmt.Errorf("app: 任务 %q 在本机上跑（runOn=local），导不到 Agent 上", j.Name)
		}
	}
	// Old-package guard (#8, checked BEFORE anything is written):
	// when a manifest already records a newer export of the same
	// task, this bundle is stale — refuse the whole import rather
	// than silently rolling the task (and its credentials) back.
	// Jobs with no manifest (pre-bundle imports) have nothing to
	// compare against and are always accepted.
	if a.DB != nil && !bundle.ExportedAt.IsZero() {
		for _, j := range bundle.Jobs {
			if m, err := a.DB.GetManifest(j.ID); err == nil && !m.ExportedAt.IsZero() &&
				bundle.ExportedAt.Before(m.ExportedAt) {
				return nil, fmt.Errorf("app: 任务 %q 的配置包太旧（导出于 %s），Agent 上已有一份更新的（导出于 %s），不覆盖；请在桌面上重新导出该任务再导入",
					j.Name, bundle.ExportedAt.Format("2006-01-02 15:04"), m.ExportedAt.Format("2006-01-02 15:04"))
			}
		}
	}
	// Phase 1 — build every provider before persisting anything.
	type prepared struct {
		mount  domain.Mount
		config map[string]string
		creds  mountCredentials
		prov   storage.Provider
	}
	preparedMounts := make([]prepared, 0, len(bundle.Mounts))
	for _, bm := range bundle.Mounts {
		if bm.Mount.Provider == domain.ProviderLocal {
			return nil, fmt.Errorf("app: 配置包里有本地文件夹网盘 %q，服务器上没有这台机器的磁盘，导不了", bm.Mount.DisplayName)
		}
		cfg := storage.Config{
			Endpoint:  bm.Config["endpoint"],
			Region:    bm.Config["region"],
			AccessKey: bm.Credentials.AccessKey,
			SecretKey: bm.Credentials.SecretKey,
			Token:     bm.Credentials.AccessToken,
			Extra:     map[string]string{},
		}
		for k, v := range bm.Config {
			cfg.Extra[k] = v
		}
		cfg.Extra["refresh_token"] = bm.Credentials.RefreshToken
		cfg.Extra["client_secret"] = bm.Credentials.ClientSecret
		// MEGA: the stored session (never the password).
		if bm.Credentials.MegaSession != "" {
			cfg.Extra["mega_session_id"] = bm.Credentials.MegaSession
		}
		if bm.Credentials.MegaMasterKey != "" {
			cfg.Extra["mega_master_key"] = bm.Credentials.MegaMasterKey
		}
		// 189: the stored session (never the password).
		if bm.Credentials.Cloud189SessionKey != "" {
			cfg.Extra["cloud189_session_key"] = bm.Credentials.Cloud189SessionKey
		}
		if bm.Credentials.Cloud189SessionSecret != "" {
			cfg.Extra["cloud189_session_secret"] = bm.Credentials.Cloud189SessionSecret
		}
		if bm.Credentials.Cloud189FamilySessionKey != "" {
			cfg.Extra["cloud189_family_session_key"] = bm.Credentials.Cloud189FamilySessionKey
		}
		if bm.Credentials.Cloud189FamilySessionSecret != "" {
			cfg.Extra["cloud189_family_session_secret"] = bm.Credentials.Cloud189FamilySessionSecret
		}
		if bm.Credentials.Cloud189DeviceID != "" {
			cfg.Extra["cloud189_device_id"] = bm.Credentials.Cloud189DeviceID
		}
		if bm.Credentials.Cloud189UserFinger != "" {
			cfg.Extra["cloud189_user_finger"] = bm.Credentials.Cloud189UserFinger
		}
		// Probe window over the imported credentials, like a
		// wizard save: a rotation during the import build
		// merges into the blob below; a runtime refresh of
		// the mount's previous provider never does.
		a.beginTokenSaveWindow(bm.Mount.ID, bm.Credentials.RefreshToken)
		a.mountRuntime(&cfg, bm.Mount.ID, bm.Mount.Provider)
		// The imported mount keeps its own proxy (v0.18.0):
		// the bundle carries proxy_ref in its config map, and
		// the driver must use it from the first build — not the
		// global setting this machine happens to have.
		cfg.Proxy = a.resolveMountProxyConfig(bm.Config["proxy_ref"])
		p, err := a.Registry.New(bm.Mount.Provider, cfg)
		if err != nil {
			a.endTokenSaveWindow(bm.Mount.ID)
			return nil, fmt.Errorf("app: 配置包里的网盘 %q 建不起来：%w", bm.Mount.DisplayName, err)
		}
		creds := mountCredentials{
			AccessKey: bm.Credentials.AccessKey, SecretKey: bm.Credentials.SecretKey,
			AccessToken: bm.Credentials.AccessToken, RefreshToken: bm.Credentials.RefreshToken,
			ClientSecret: bm.Credentials.ClientSecret,
			MegaSession:  bm.Credentials.MegaSession, MegaMasterKey: bm.Credentials.MegaMasterKey,
			Cloud189SessionKey: bm.Credentials.Cloud189SessionKey, Cloud189SessionSecret: bm.Credentials.Cloud189SessionSecret,
			Cloud189FamilySessionKey: bm.Credentials.Cloud189FamilySessionKey, Cloud189FamilySessionSecret: bm.Credentials.Cloud189FamilySessionSecret,
			Cloud189DeviceID: bm.Credentials.Cloud189DeviceID, Cloud189UserFinger: bm.Credentials.Cloud189UserFinger,
		}
		// 189: merge any token rotation the driver reported
		// during the import probe (scheme B, plan §4.2) before
		// the blob is persisted in phase 2 below.
		if bm.Mount.Provider == domain.ProviderCloud189 {
			if u, ok := a.takeCloud189SessionUpdate(bm.Mount.ID); ok {
				mergeCloud189SessionUpdate(&creds, u)
			}
		}
		// OAuth: same merge for a rotation reported while the
		// imported provider was built — the blob persisted in
		// phase 2 must not keep the pre-rotation refresh token.
		if rot, ok := a.takeTokenRotation(bm.Mount.ID); ok {
			mergeTokenRotation(&creds, rot)
		}
		a.endTokenSaveWindow(bm.Mount.ID)
		preparedMounts = append(preparedMounts, prepared{mount: bm.Mount, config: bm.Config, creds: creds, prov: p})
	}
	// Phase 2 — persist + swap in.
	for _, pm := range preparedMounts {
		m := pm.mount
		m.Status = domain.MountOK
		// Normalise the live-search switch from the
		// bundle's config map (§21, v0.21.0): bundles
		// exported before SearchLive existed carry no
		// "search_live" key, which means on — the same
		// rule as cache.ListMounts — so an imported mount
		// never shows its switch off until a restart.
		m.SearchLive = pm.config["search_live"] != "0"
		m.UpdatedAt = time.Now().UTC()
		if a.DB != nil {
			plain, err := json.Marshal(pm.creds)
			if err != nil {
				return nil, fmt.Errorf("app: 导入网盘 %q：%w", m.DisplayName, err)
			}
			ct, err := a.secrets.Encrypt(plain)
			if err != nil {
				return nil, fmt.Errorf("app: 导入网盘 %q：加密凭证失败：%w", m.DisplayName, err)
			}
			if err := a.DB.SaveMountAndSecret(&m, pm.config, secretIDFor(m.ID), ct); err != nil {
				return nil, fmt.Errorf("app: 导入网盘 %q：%w", m.DisplayName, err)
			}
		}
		a.setHandle(m.ID, MountHandle{Mount: &m, Provider: pm.prov})
	}
	for i := range bundle.Jobs {
		j := bundle.Jobs[i]
		if _, err := a.SaveSyncJob(&j); err != nil {
			return nil, fmt.Errorf("app: 导入任务 %q：%w", j.Name, err)
		}
	}
	return bundle, nil
}
