package analytics

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/keakon/chord/internal/config"
)

func TestBuildProjectUsageReportAggregatesAllTimeAndRange(t *testing.T) {
	projectRoot := t.TempDir()
	sessionsDir := setupTestProjectSessions(t, projectRoot)
	locator, err := config.DefaultPathLocator()
	if err != nil {
		t.Fatalf("DefaultPathLocator: %v", err)
	}
	session1Dir := filepath.Join(sessionsDir, "20260320-1")
	session2Dir := filepath.Join(sessionsDir, "20260320-2")

	recent := time.Now().In(time.Local).AddDate(0, 0, -1)
	older := time.Now().In(time.Local).AddDate(0, 0, -10)

	appendUsageEventAt(t, session1Dir, projectRoot, recent, "main", "provider-a/model-1", UsageSnapshot{
		InputTokens:  100,
		OutputTokens: 50,
	})
	appendUsageEventAt(t, session1Dir, projectRoot, recent, "worker-1", "provider-b/model-2", UsageSnapshot{
		InputTokens:  60,
		OutputTokens: 20,
	})
	appendUsageEventAt(t, session2Dir, projectRoot, older, "main", "provider-a/model-1", UsageSnapshot{
		InputTokens:  40,
		OutputTokens: 10,
	})

	allTime, err := BuildProjectUsageReport(locator, projectRoot, StatsRangeAllTime)
	if err != nil {
		t.Fatalf("BuildProjectUsageReport(all_time): %v", err)
	}
	if allTime.SessionCount != 2 {
		t.Fatalf("SessionCount = %d, want 2", allTime.SessionCount)
	}
	if allTime.ActiveDays != 2 {
		t.Fatalf("ActiveDays = %d, want 2", allTime.ActiveDays)
	}
	if allTime.UsageTotal.LLMCalls != 3 {
		t.Fatalf("LLMCalls = %d, want 3", allTime.UsageTotal.LLMCalls)
	}
	if got := allTime.ByModelRef["provider-a/model-1"]; got == nil || got.LLMCalls != 2 {
		t.Fatalf("provider-a/model-1 = %+v, want 2 calls", got)
	}
	if got := allTime.ByModelRef["provider-b/model-2"]; got == nil || got.LLMCalls != 1 {
		t.Fatalf("provider-b/model-2 = %+v, want 1 call", got)
	}
	if got := allTime.ByAgent["main"]; got == nil || got.LLMCalls != 2 {
		t.Fatalf("main agent = %+v, want 2 calls", got)
	}
	if got := allTime.ByAgent["worker-1"]; got == nil || got.LLMCalls != 1 {
		t.Fatalf("worker-1 agent = %+v, want 1 call", got)
	}
	if len(allTime.ByDate) != 2 {
		t.Fatalf("len(ByDate) = %d, want 2", len(allTime.ByDate))
	}

	last7d, err := BuildProjectUsageReport(locator, projectRoot, StatsRangeLast7D)
	if err != nil {
		t.Fatalf("BuildProjectUsageReport(last_7d): %v", err)
	}
	if last7d.SessionCount != 1 {
		t.Fatalf("SessionCount(last_7d) = %d, want 1", last7d.SessionCount)
	}
	if last7d.ActiveDays != 1 {
		t.Fatalf("ActiveDays(last_7d) = %d, want 1", last7d.ActiveDays)
	}
	if last7d.UsageTotal.LLMCalls != 2 {
		t.Fatalf("LLMCalls(last_7d) = %d, want 2", last7d.UsageTotal.LLMCalls)
	}
	if got := last7d.ByModelRef["provider-a/model-1"]; got == nil || got.LLMCalls != 1 {
		t.Fatalf("provider-a/model-1(last_7d) = %+v, want 1 call", got)
	}
	if got := last7d.ByModelRef["provider-b/model-2"]; got == nil || got.LLMCalls != 1 {
		t.Fatalf("provider-b/model-2(last_7d) = %+v, want 1 call", got)
	}
	if got := last7d.ByAgent["main"]; got == nil || got.LLMCalls != 1 {
		t.Fatalf("main agent(last_7d) = %+v, want 1 call", got)
	}
	if got := last7d.ByAgent["worker-1"]; got == nil || got.LLMCalls != 1 {
		t.Fatalf("worker-1 agent(last_7d) = %+v, want 1 call", got)
	}
	if len(last7d.ByDate) != 1 {
		t.Fatalf("len(ByDate last_7d) = %d, want 1", len(last7d.ByDate))
	}
}

func TestBuildGlobalUsageReportAggregatesAcrossProjectsAndRange(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("CHORD_STATE_DIR", stateDir)
	locator, err := config.DefaultPathLocator()
	if err != nil {
		t.Fatalf("DefaultPathLocator: %v", err)
	}
	projectRoots := []string{t.TempDir(), t.TempDir()}
	projectSessions := make([]string, len(projectRoots))
	for i, root := range projectRoots {
		project, ensureErr := locator.EnsureProject(root)
		if ensureErr != nil {
			t.Fatalf("EnsureProject(%s): %v", root, ensureErr)
		}
		projectSessions[i] = project.ProjectSessionsDir
	}

	recent := time.Now().In(time.Local).AddDate(0, 0, -1)
	older := time.Now().In(time.Local).AddDate(0, 0, -10)
	appendUsageEventAt(t, filepath.Join(projectSessions[0], "recent-session"), projectRoots[0], recent, "main", "provider-a/model-1", UsageSnapshot{
		InputTokens:  100,
		OutputTokens: 50,
	})
	appendUsageEventAt(t, filepath.Join(projectSessions[1], "older-session"), projectRoots[1], older, "main", "provider-b/model-2", UsageSnapshot{
		InputTokens:  60,
		OutputTokens: 20,
	})
	appendUsageEventAt(t, filepath.Join(projectSessions[1], "another-recent-session"), projectRoots[1], recent, "worker-1", "provider-a/model-1", UsageSnapshot{
		InputTokens:  40,
		OutputTokens: 10,
	})

	allTime, err := BuildGlobalUsageReport(locator, StatsRangeAllTime)
	if err != nil {
		t.Fatalf("BuildGlobalUsageReport(all_time): %v", err)
	}
	if allTime.SessionCount != 3 || allTime.UsageTotal.LLMCalls != 3 {
		t.Fatalf("all-time sessions/calls = %d/%d, want 3/3", allTime.SessionCount, allTime.UsageTotal.LLMCalls)
	}
	if allTime.ActiveDays != 2 {
		t.Fatalf("all-time active days = %d, want 2 distinct dates", allTime.ActiveDays)
	}
	if got := allTime.ByModelRef["provider-a/model-1"]; got == nil || got.LLMCalls != 2 {
		t.Fatalf("provider-a/model-1 = %+v, want 2 calls across projects", got)
	}

	last7d, err := BuildGlobalUsageReport(locator, StatsRangeLast7D)
	if err != nil {
		t.Fatalf("BuildGlobalUsageReport(last_7d): %v", err)
	}
	if last7d.SessionCount != 2 || last7d.UsageTotal.LLMCalls != 2 {
		t.Fatalf("last-7d sessions/calls = %d/%d, want 2/2", last7d.SessionCount, last7d.UsageTotal.LLMCalls)
	}
	if len(last7d.ByDate) != 1 {
		t.Fatalf("len(ByDate last_7d) = %d, want 1", len(last7d.ByDate))
	}
}

func TestBuildGlobalUsageReportUsesProvidedSessionsRoot(t *testing.T) {
	t.Setenv("CHORD_SESSIONS_DIR", "")
	sessionsRoot := filepath.Join(t.TempDir(), "configured-sessions")
	locator, err := config.ResolvePathLocator(&config.Config{Paths: config.PathsConfig{SessionsDir: sessionsRoot}}, config.PathOptions{})
	if err != nil {
		t.Fatalf("ResolvePathLocator: %v", err)
	}
	projectRoot := t.TempDir()
	project, err := locator.EnsureProject(projectRoot)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	occurredAt := time.Now().In(time.Local).AddDate(0, 0, -1)
	appendUsageEventAt(t, filepath.Join(project.ProjectSessionsDir, "session-1"), projectRoot, occurredAt,
		"main", "sample/test-model", UsageSnapshot{InputTokens: 10, OutputTokens: 5})

	report, err := BuildGlobalUsageReport(locator, StatsRangeAllTime)
	if err != nil {
		t.Fatalf("BuildGlobalUsageReport: %v", err)
	}
	if report.SessionCount != 1 || report.UsageTotal.LLMCalls != 1 {
		t.Fatalf("sessions/calls = %d/%d, want 1/1 from configured sessions root", report.SessionCount, report.UsageTotal.LLMCalls)
	}
}

func TestUsageReportsHandleUnreadableSessions(t *testing.T) {
	projectRoot := t.TempDir()
	sessionsDir := setupTestProjectSessions(t, projectRoot)
	locator, err := config.DefaultPathLocator()
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"bad-cache", "bad-ledger"} {
		dir := filepath.Join(sessionsDir, session)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if session == "bad-cache" {
			if err := os.WriteFile(filepath.Join(dir, SessionUsageSummaryFileName), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Mkdir(filepath.Join(dir, "usage.jsonl"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	checkGlobal := func(wantSessions int) {
		t.Helper()
		global, err := BuildGlobalUsageReport(locator, StatsRangeAllTime)
		if err != nil {
			t.Fatal(err)
		}
		if global.SkippedSessionCount != 2 || global.SkippedProjectCount != 0 || global.SessionCount != wantSessions || global.UsageTotal.LLMCalls != int64(wantSessions) {
			t.Fatalf("global report = %+v, want %d contributing sessions and 2 skipped sessions", global, wantSessions)
		}
	}
	checkGlobal(0)
	appendUsageEventAt(t, filepath.Join(sessionsDir, "active"), projectRoot, time.Now(), "main", "sample/test-model", UsageSnapshot{InputTokens: 12})
	checkGlobal(1)
	if report, err := BuildProjectUsageReport(locator, projectRoot, StatsRangeAllTime); err == nil || report != nil || !strings.Contains(err.Error(), "bad-ledger") {
		t.Fatalf("project report = %+v, error = %v, want bad-ledger error", report, err)
	}
}

func TestGlobalUsageReportSkipsUnreadableProject(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "locked")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(project, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(project, 0o700); err != nil {
			t.Error(err)
		}
	})
	if _, err := os.ReadDir(project); err == nil {
		t.Skip("directory permissions do not restrict the test process")
	}
	appendUsageEventAt(t, filepath.Join(root, "healthy", "session"), t.TempDir(), time.Now(), "main", "sample/test-model", UsageSnapshot{InputTokens: 12})
	report, err := BuildGlobalUsageReport(&config.PathLocator{SessionsRoot: root}, StatsRangeAllTime)
	if err != nil {
		t.Fatal(err)
	}
	if report.SessionCount != 1 || report.SkippedProjectCount != 1 || report.SkippedSessionCount != 0 {
		t.Fatalf("global report = %+v, want 1 session, 1 skipped project, no skipped sessions", report)
	}
}

func TestUsageReportMissingAndUnreadableSessionsRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	locator := &config.PathLocator{SessionsRoot: root}
	report, err := BuildGlobalUsageReport(locator, StatsRangeAllTime)
	if err != nil || report.SourceDir != root || report.SessionCount != 0 || report.SkippedProjectCount != 0 || report.SkippedSessionCount != 0 {
		t.Fatalf("missing sessions root: report = %+v, error = %v", report, err)
	}
	report, err = BuildProjectUsageReport(locator, t.TempDir(), StatsRangeAllTime)
	if err != nil || filepath.Dir(report.SourceDir) != root || report.SessionCount != 0 {
		t.Fatalf("missing project: report = %+v, error = %v", report, err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat after scan = %v, want missing sessions root", err)
	}
	if err := os.WriteFile(root, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if report, err = BuildGlobalUsageReport(locator, StatsRangeAllTime); err == nil || report != nil || !strings.Contains(err.Error(), "read sessions root") {
		t.Fatalf("unreadable sessions root: report = %+v, error = %v", report, err)
	}
}

func TestUsageReportsReadSessionsWithoutWriting(t *testing.T) {
	projectRoot := t.TempDir()
	sessionsDir := setupTestProjectSessions(t, projectRoot)
	locator, err := config.DefaultPathLocator()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		session string
		cache   string
		event   bool
	}{
		{"cache-only", `{"usage_total":{"llm_calls":3}}`, false},
		{"stale", `{"last_event_id":"previous","usage_total":{"llm_calls":7}}`, true},
		{"invalid", `{`, true},
		{"ledger-only", "", true},
		{"empty", "", false},
	} {
		dir := filepath.Join(sessionsDir, tc.session)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, SessionUsageSummaryFileName)
		if tc.event {
			appendUsageEventAt(t, dir, projectRoot, time.Now(), "main", "sample/test-model", UsageSnapshot{InputTokens: 10})
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		if tc.cache != "" {
			if err := os.WriteFile(path, []byte(tc.cache), 0o600); err != nil {
				t.Fatal(err)
			}
			stamp := time.Unix(946684800, 0)
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				data, err := os.ReadFile(path)
				if err != nil || string(data) != tc.cache {
					t.Errorf("%s cache changed: %s, error = %v", tc.session, data, err)
				}
				info, err := os.Stat(path)
				if err != nil || !info.ModTime().Equal(stamp) {
					t.Errorf("%s cache was rewritten: stat = %v, error = %v", tc.session, info, err)
				}
			})
		} else {
			t.Cleanup(func() {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s cache was created: stat error = %v", tc.session, err)
				}
			})
		}
	}
	check := func(report *UsageReport, err error) {
		t.Helper()
		if err != nil || report.SessionCount != 4 || report.UsageTotal.LLMCalls != 6 || report.UsageTotal.InputTokens != 30 || report.SkippedSessionCount != 0 {
			t.Fatalf("report = %+v, error = %v, want 4 sessions and 6 calls", report, err)
		}
	}
	check(BuildProjectUsageReport(locator, projectRoot, StatsRangeAllTime))
	check(BuildGlobalUsageReport(locator, StatsRangeAllTime))
}

func setupTestProjectSessions(t *testing.T, projectRoot string) string {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Setenv("CHORD_STATE_DIR", stateDir)
	t.Setenv("CHORD_SESSIONS_DIR", filepath.Join(stateDir, "sessions"))
	locator, err := config.DefaultPathLocator()
	if err != nil {
		t.Fatalf("DefaultPathLocator: %v", err)
	}
	pl, err := locator.EnsureProject(projectRoot)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}
	return pl.ProjectSessionsDir
}

func appendUsageEventAt(t *testing.T, sessionDir, projectRoot string, occurredAt time.Time, agentID, modelRef string, raw UsageSnapshot) {
	t.Helper()

	ledger := NewUsageLedger(sessionDir, projectRoot)
	costCfg := &config.ModelCost{Input: 3.0, Output: 15.0, CacheRead: 0.3, CacheWrite: 3.75}
	billing := NormalizeBillingUsage(raw)
	if err := ledger.AppendEvent(UsageEvent{
		OccurredAt:       occurredAt,
		LocalDate:        occurredAt.Format("2006-01-02"),
		Timezone:         occurredAt.Location().String(),
		AgentID:          agentID,
		AgentKind:        "main",
		AgentName:        agentID,
		Purpose:          "chat",
		SelectedModelRef: modelRef,
		RunningModelRef:  modelRef,
		UsageRaw:         raw,
		BillingUsage:     billing,
		Cost:             CalculateUsageCost(costCfg, billing, config.ServiceTierStandard),
		PricingSnapshot:  PricingSnapshotFromCost(costCfg, billing, config.ServiceTierStandard),
	}); err != nil {
		t.Fatalf("AppendEvent(%s): %v", modelRef, err)
	}
}
