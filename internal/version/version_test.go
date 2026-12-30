// SPDX-License-Identifier: MPL-2.0
package version

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestVersionMatchesRootFile guards the single source of truth:
// internal/version.AppVersion must equal the VERSION file at the
// repository root. Bump both in the same commit.
func TestVersionMatchesRootFile(t *testing.T) {
	data, err := os.ReadFile("../../VERSION")
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != AppVersion {
		t.Fatalf("version drift: VERSION file=%q, AppVersion=%q — bump both", got, AppVersion)
	}
}

// TestAllVersionStampsAgree guards the five places a release
// bump must touch together (2026-12-30: 关于页前端版本与后端
// 不一致，先怀疑漏升 version.ts——源码其实齐的，是缓存旧
// 页面；但漏升一处没有任何防呆，靠人记）。Any drift fails
// the build instead of shipping a page that disagrees with
// the backend about what version it is.
func TestAllVersionStampsAgree(t *testing.T) {
	read := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return string(data)
	}
	jsonVersion := func(path string) string {
		var doc struct {
			Version  string `json:"version"`
			Packages map[string]struct {
				Version string `json:"version"`
			} `json:"packages"`
		}
		if err := json.Unmarshal([]byte(read(path)), &doc); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		if root, ok := doc.Packages[""]; ok && root.Version != doc.Version {
			t.Fatalf("version drift: %s root=%q, packages[\"\"]=%q", path, doc.Version, root.Version)
		}
		return doc.Version
	}

	frontendTS := ""
	if m := regexp.MustCompile(`FRONTEND_VERSION\s*=\s*'([^']+)'`).
		FindStringSubmatch(read("../../frontend/src/version.ts")); m != nil {
		frontendTS = m[1]
	}

	stamps := map[string]string{
		"VERSION":                     strings.TrimSpace(read("../../VERSION")),
		"internal/version.AppVersion": AppVersion,
		"frontend/src/version.ts":     frontendTS,
		"frontend/package.json":       jsonVersion("../../frontend/package.json"),
		"frontend/package-lock.json":  jsonVersion("../../frontend/package-lock.json"),
	}
	for where, got := range stamps {
		if got != AppVersion {
			t.Errorf("version drift: %s=%q, want %q — bump all five together", where, got, AppVersion)
		}
	}
}
