// SPDX-License-Identifier: MPL-2.0
//go:build darwin

package app

// fpbridge_darwin.go — in-process File Provider domain
// management via libzydrivefp.dylib (Swift bridge).
//
// Verified on the compile Mac 2026-12-17:
// NSFileProviderManager add/remove/getDomains only work
// from the containing app's main process. A bare helper
// binary, or a separate .app under Contents/Helpers (even
// with the host bundle id), fails with "no valid file
// provider". So the desktop process dlopens the bridge
// dylib (Contents/Frameworks/libzydrivefp.dylib) and calls
// it in-process through purego (no cgo, mygo stays
// cross-compilable).

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

type fpBridgeFunc func(cmd, domainID, displayName *byte, out *byte, outLen int32) int32

var (
	fpBridgeOnce sync.Once
	fpBridgeFn   fpBridgeFunc
	fpBridgeErr  error
)

func loadFPBridge() (fpBridgeFunc, error) {
	fpBridgeOnce.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			fpBridgeErr = err
			return
		}
		candidates := []string{
			filepath.Join(filepath.Dir(exe), "..", "Frameworks", "libzydrivefp.dylib"),
			filepath.Join(filepath.Dir(exe), "libzydrivefp.dylib"),
		}
		var lib uintptr
		for _, cand := range candidates {
			if _, err := os.Stat(cand); err != nil {
				continue
			}
			lib, err = purego.Dlopen(cand, purego.RTLD_NOW|purego.RTLD_GLOBAL)
			if err == nil {
				break
			}
			fpBridgeErr = err
		}
		if lib == 0 {
			if fpBridgeErr == nil {
				fpBridgeErr = fmt.Errorf("找不到挂载组件（libzydrivefp.dylib），请用含挂载组件的安装包重新安装 ZyDrive")
			}
			return
		}
		purego.RegisterLibFunc(&fpBridgeFn, lib, "zydrive_fp_domain")
	})
	return fpBridgeFn, fpBridgeErr
}

// fpSystemDomain is one domain as the system reports it
// (bridge "list" command). UserEnabled=false means the
// user has not enabled the provider in macOS yet — the
// Settings page must not claim the mount is live.
type fpSystemDomain struct {
	ID           string `json:"id"`
	DisplayName  string `json:"displayName"`
	UserEnabled  bool   `json:"userEnabled"`
	Disconnected bool   `json:"disconnected"`
}

// fpSystemDomains returns the system's view of our domains,
// or nil when the bridge is unavailable (dev builds).
func fpSystemDomains() []fpSystemDomain {
	raw, handled, err := callFPBridge([]string{"list"})
	if !handled || err != nil {
		return nil
	}
	var res struct {
		Domains []fpSystemDomain `json:"domains"`
	}
	if json.Unmarshal(raw, &res) != nil {
		return nil
	}
	return res.Domains
}

// runFPBridge calls the Swift bridge; ok=false with err=nil
// means the bridge is unavailable and the caller may fall
// back to the helper subprocess (development builds).
func runFPBridge(args []string) (handled bool, err error) {
	_, handled, err = callFPBridge(args)
	return handled, err
}

func callFPBridge(args []string) (raw []byte, handled bool, err error) {
	fn, loadErr := loadFPBridge()
	if loadErr != nil || fn == nil {
		return nil, false, nil
	}
	cmd, domainID, displayName := "", "", ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--domain-id":
			if i+1 < len(args) {
				i++
				domainID = args[i]
			}
		case "--display-name":
			if i+1 < len(args) {
				i++
				displayName = args[i]
			}
		default:
			if cmd == "" {
				cmd = args[i]
			}
		}
	}
	cstr := func(s string) *byte {
		b := append([]byte(s), 0)
		return &b[0]
	}
	out := make([]byte, 16384)
	rc := fn(cstr(cmd), cstr(domainID), cstr(displayName),
		&out[0], int32(len(out)))
	_ = unsafe.Pointer(&out[0])
	end := 0
	for end < len(out) && out[end] != 0 {
		end++
	}
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if json.Unmarshal(out[:end], &res) == nil {
		if res.OK {
			return out[:end], true, nil
		}
		if res.Error != "" {
			return out[:end], true, fmt.Errorf("%s", res.Error)
		}
		return out[:end], true, fmt.Errorf("挂载组件返回失败")
	}
	if rc != 0 {
		return out[:end], true, fmt.Errorf("挂载组件执行失败")
	}
	return out[:end], true, nil
}
