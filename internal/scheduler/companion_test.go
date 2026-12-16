package scheduler

import (
	"strings"
	"testing"
	"time"

	"AstrumYouye/internal/tools"
)

func TestParseMonthDayAndNotebookTodayMatch(t *testing.T) {
	cases := []struct {
		raw string
		m   int
		d   int
		ok  bool
	}{
		{"2008-06-11", 6, 11, true},
		{"2008.05.30", 5, 30, true},
		{"12月16日", 12, 16, true},
		{"6/11", 6, 11, true},
		{"0611", 6, 11, true},
		{"invalid", 0, 0, false},
	}
	for _, tc := range cases {
		m, d, ok := parseMonthDay(tc.raw)
		if ok != tc.ok || m != tc.m || d != tc.d {
			t.Fatalf("parseMonthDay(%q) = (%d,%d,%v), want (%d,%d,%v)", tc.raw, m, d, ok, tc.m, tc.d, tc.ok)
		}
	}

	now := time.Date(2026, 12, 16, 11, 0, 0, 0, time.Local)
	nb := "- 12月16日 下午两点考高数\n- 12月20日 买车票回家\n- 2026-12-16 晚上交实验报告"
	hits := matchNotebookTodayLines(nb, now)
	if len(hits) != 2 {
		t.Fatalf("expected 2 today notebook hits, got %+v", hits)
	}
}

func TestLatestMasterStatusBrief(t *testing.T) {
	e := &Engine{
		lastMasterSnap: tools.MasterStatusSnapshot{
			Active:    true,
			Process:   "Code.exe",
			Window:    "AstrumYouye - Visual Studio Code",
			FetchedAt: time.Now(),
		},
	}
	brief := e.LatestMasterStatusBrief(15 * time.Minute)
	if !strings.Contains(brief, "Code.exe") || !strings.Contains(brief, "AstrumYouye") {
		t.Fatalf("unexpected brief: %q", brief)
	}
	e.lastMasterSnap.FetchedAt = time.Now().Add(-20 * time.Minute)
	if expired := e.LatestMasterStatusBrief(15 * time.Minute); expired != "" {
		t.Fatalf("expected empty expired brief, got %q", expired)
	}
}
