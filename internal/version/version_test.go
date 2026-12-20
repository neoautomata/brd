package version

import (
	"regexp"
	"runtime/debug"
	"testing"
	"time"
)

func TestResolve(t *testing.T) {
	t.Parallel()

	fixedExeTime := time.Date(2026, 5, 10, 8, 15, 0, 0, time.UTC)
	fixedNow := time.Date(2026, 6, 1, 12, 30, 0, 0, time.UTC)
	cet := time.FixedZone("CET", 3600)

	tests := []struct {
		name string
		in   resolveInput
		want string
	}{
		{
			name: "explicit buildTime and short commit",
			in: resolveInput{
				buildTime: "2026.12.20_1326",
				commit:    "a1b2c3d",
			},
			want: "2026.12.20_1326-a1b2c3d",
		},
		{
			name: "explicit buildTime and full uppercase commit truncated and lowercased",
			in: resolveInput{
				buildTime: "2026.12.20_1326",
				commit:    "  ABCDEF1234567890  ",
			},
			want: "2026.12.20_1326-abcdef1",
		},
		{
			name: "explicit RFC3339 buildTime converted to UTC",
			in: resolveInput{
				buildTime: "2026-12-20T14:26:05+01:00",
				commit:    "deadbee",
			},
			want: "2026.12.20_1326-deadbee",
		},
		{
			name: "explicit buildTime without commit omits dash",
			in: resolveInput{
				buildTime: "2026.12.20_1326",
			},
			want: "2026.12.20_1326",
		},
		{
			name: "explicit buildTime takes precedence over vcs.time while falling back to vcs.revision",
			in: resolveInput{
				buildTime: "2026.12.20_1326",
				buildInfo: &debug.BuildInfo{
					Settings: []debug.BuildSetting{
						{Key: "vcs.time", Value: "2026-11-01T09:00:00Z"},
						{Key: "vcs.revision", Value: "9876543210abcdef"},
					},
				},
			},
			want: "2026.12.20_1326-9876543",
		},
		{
			name: "falls back to vcs.time and vcs.revision from BuildInfo",
			in: resolveInput{
				buildInfo: &debug.BuildInfo{
					Settings: []debug.BuildSetting{
						{Key: "vcs.time", Value: "2026-04-05T07:08:09Z"},
						{Key: "vcs.revision", Value: "0123456789abcdef"},
					},
				},
			},
			want: "2026.04.05_0708-0123456",
		},
		{
			name: "falls back to executable modtime when buildTime and vcs.time are absent",
			in: resolveInput{
				exeModTimeFn: func() time.Time { return fixedExeTime.In(cet) },
				nowFn:        func() time.Time { return fixedNow },
			},
			want: "2026.05.10_0815",
		},
		{
			name: "falls back to now when executable modtime is zero",
			in: resolveInput{
				exeModTimeFn: func() time.Time { return time.Time{} },
				nowFn:        func() time.Time { return fixedNow.In(cet) },
			},
			want: "2026.06.01_1230",
		},
		{
			name: "invalid explicit buildTime and non-hex commit are ignored",
			in: resolveInput{
				buildTime: "not-a-timestamp",
				commit:    "not-a-hash!",
				buildInfo: &debug.BuildInfo{
					Settings: []debug.BuildSetting{
						{Key: "vcs.time", Value: "also-invalid"},
						{Key: "vcs.revision", Value: "zzz"},
					},
				},
				exeModTimeFn: func() time.Time { return fixedExeTime },
			},
			want: "2026.05.10_0815",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := resolve(tc.in)
			if got != tc.want {
				t.Fatalf("resolve() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveSkipsExeStatWhenTimestampKnown(t *testing.T) {
	t.Parallel()

	called := false
	got := resolve(resolveInput{
		buildTime: "2026.12.20_1326",
		exeModTimeFn: func() time.Time {
			called = true
			return time.Now()
		},
	})
	if got != "2026.12.20_1326" {
		t.Fatalf("resolve() = %q, want %q", got, "2026.12.20_1326")
	}
	if called {
		t.Fatal("exeModTimeFn was called even though buildTime was set")
	}
}

func TestStringFormat(t *testing.T) {
	t.Parallel()

	got := String()
	re := regexp.MustCompile(`^\d{4}\.\d{2}\.\d{2}_\d{4}(-[0-9a-f]{1,7})?$`)
	if !re.MatchString(got) {
		t.Fatalf("String() = %q, does not match YYYY.MM.DD_HHMM[-<commit_hash>]", got)
	}
	if second := String(); second != got {
		t.Fatalf("String() not stable: first %q, second %q", got, second)
	}
}
