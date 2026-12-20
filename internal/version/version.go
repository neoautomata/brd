package version

import (
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

const (
	timeLayout     = "2006.01.02_1504"
	shortCommitLen = 7
)

var (
	// buildTime is set at link time with -ldflags "-X github.com/neoautomata/brd/internal/version.buildTime=...".
	// It accepts YYYY.MM.DD_HHMM (UTC) or RFC3339 timestamps.
	buildTime string

	// commit is set at link time with -ldflags "-X github.com/neoautomata/brd/internal/version.commit=...".
	commit string

	resolveOnce     sync.Once
	resolvedVersion string
)

type resolveInput struct {
	buildTime    string
	commit       string
	buildInfo    *debug.BuildInfo
	exeModTimeFn func() time.Time
	nowFn        func() time.Time
}

// String returns the build version as YYYY.MM.DD_HHMM-<commit_hash>,
// or YYYY.MM.DD_HHMM when no commit hash is available.
func String() string {
	resolveOnce.Do(func() {
		bi, _ := debug.ReadBuildInfo()
		resolvedVersion = resolve(resolveInput{
			buildTime:    buildTime,
			commit:       commit,
			buildInfo:    bi,
			exeModTimeFn: executableModTime,
			nowFn:        time.Now,
		})
	})
	return resolvedVersion
}

func resolve(in resolveInput) string {
	ts := resolveTimestamp(in)
	hash := resolveCommit(in.commit, in.buildInfo)
	if hash != "" {
		return ts + "-" + hash
	}
	return ts
}

func resolveTimestamp(in resolveInput) string {
	if ts, ok := parseTimestamp(in.buildTime); ok {
		return ts
	}
	if vcsTime := buildSetting(in.buildInfo, "vcs.time"); vcsTime != "" {
		if ts, ok := parseTimestamp(vcsTime); ok {
			return ts
		}
	}
	if in.exeModTimeFn != nil {
		if modTime := in.exeModTimeFn(); !modTime.IsZero() {
			return modTime.UTC().Format(timeLayout)
		}
	}
	nowFn := in.nowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	return nowFn().UTC().Format(timeLayout)
}

func resolveCommit(explicit string, bi *debug.BuildInfo) string {
	if hash := normalizeCommit(explicit); hash != "" {
		return hash
	}
	return normalizeCommit(buildSetting(bi, "vcs.revision"))
}

func parseTimestamp(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if t, err := time.Parse(timeLayout, trimmed); err == nil {
		return t.UTC().Format(timeLayout), true
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t.UTC().Format(timeLayout), true
	}
	return "", false
}

func normalizeCommit(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return ""
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	if len(trimmed) > shortCommitLen {
		return trimmed[:shortCommitLen]
	}
	return trimmed
}

func buildSetting(bi *debug.BuildInfo, key string) string {
	if bi == nil {
		return ""
	}
	for _, s := range bi.Settings {
		if s.Key == key {
			return s.Value
		}
	}
	return ""
}

func executableModTime() time.Time {
	exePath, err := os.Executable()
	if err != nil {
		return time.Time{}
	}
	info, err := os.Stat(exePath)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}
