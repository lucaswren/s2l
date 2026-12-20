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
	if strings.TrimPrefix(result.Version, "v") == "1.0.14" {
		result.ReleaseNotes = map[string]string{
			"en":    "1.0.14 improves backup browsing and recovery, protects the last usable nonempty backup during cleanup and detects stale audit snapshots. Schedule downtime for mapping restarts.",
			"zh-TW": "1.0.14 加快備份清單載入，強化還原與稽核快照檢查。批次清理會保留最近可還原的非空備份。更新會重啟映射，請安排維護時段。",
			"zh-CN": "1.0.14 加快备份列表加载，强化恢复与审计快照检查。批量清理会保留最近可恢复的非空备份。更新会重启映射，请安排维护窗口。",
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
