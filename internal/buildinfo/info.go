package buildinfo

import (
	"regexp"
	"runtime/debug"
	"strings"
)

// Populated by the managed installation and upgrade scripts.
var Version = "development"
var Revision = ""

var stableVersion = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)$`)

type Info struct {
	Version      string            `json:"version"`
	Revision     string            `json:"revision"`
	Modified     bool              `json:"modified"`
	ReleaseNotes map[string]string `json:"release_notes,omitempty"`
	ReleaseURL   string            `json:"release_url,omitempty"`
}

func Current() Info {
	result := Info{Version: Version, Revision: Revision}
	if data, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range data.Settings {
			if setting.Key == "vcs.revision" && result.Revision == "" {
				result.Revision = setting.Value
			}
			if setting.Key == "vcs.modified" {
				result.Modified = setting.Value == "true"
			}
		}
	}
	if strings.TrimPrefix(result.Version, "v") == "1.0.15" {
		result.ReleaseNotes = map[string]string{
			"en":    "1.0.15 improves Local WAN DNS concurrency and records paired TCP and DoH failures. A limited retry can take up to 1.8 seconds and may still fail. Schedule downtime for mapping restarts.",
			"zh-TW": "1.0.15 改善本機 WAN 的 DNS 並行處理，記錄同一查詢的 TCP 與 DoH 失敗原因。特定重試最多增加 1.8 秒，仍可能失敗。更新會重啟映射，請安排維護時段。",
			"zh-CN": "1.0.15 改善本地 WAN 的 DNS 并发处理，记录同一查询的 TCP 和 DoH 失败原因。特定重试最多增加 1.8 秒，仍可能失败。更新会重启映射，请安排维护窗口。",
		}
	}
	if stableVersion.MatchString(result.Version) {
		result.ReleaseURL = "https://github.com/lucaswren/s2l/releases/tag/" + result.Version
	}
	return result
}

// IsOlderStableRelease only orders stable tags. Source and development builds
// may still be replaced with a reviewed stable release.
func IsOlderStableRelease(candidate, current string) bool {
	a, b := stableVersion.FindStringSubmatch(candidate), stableVersion.FindStringSubmatch(current)
	if a == nil || b == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		left, right := strings.TrimLeft(a[i], "0"), strings.TrimLeft(b[i], "0")
		if len(left) != len(right) {
			return len(left) < len(right)
		}
		if left != right {
			return left < right
		}
	}
	return false
}
