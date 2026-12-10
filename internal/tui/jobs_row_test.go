package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/keakon/x/ansi"

	"github.com/keakon/chord/internal/agent"
	"github.com/keakon/chord/internal/tools"
	uitheme "github.com/keakon/chord/internal/tui/theme"
)

func TestJobRowFitsAvailableWidth(t *testing.T) {
	ApplyTheme(uitheme.Default())
	now := time.Now()
	for _, status := range []string{jobStatusRunning, jobStatusStopping, "completed"} {
		for _, duration := range []time.Duration{time.Second, time.Hour, 1000 * time.Hour} {
			for _, hasOutput := range []bool{false, true} {
				job := tools.JobState{ID: "job-1", Status: status, Description: "sample job", StartedAt: now.Add(-duration)}
				if hasOutput {
					job.LastOutputAt = job.StartedAt
				}
				for _, includeQuiet := range []bool{false, true} {
					for _, ownerEnded := range []bool{false, true} {
						for width := 1; width <= 80; width++ {
							row := renderJobRow(width, job, ownerEnded, now, dialogJobRowStyles(), includeQuiet)
							if got := ansi.StringWidth(row.text); got != width {
								t.Fatalf("status=%s duration=%v output=%v quiet=%v ownerEnded=%v width=%d: row width=%d text=%q", status, duration, hasOutput, includeQuiet, ownerEnded, width, got, ansi.Strip(row.text))
							}
							if row.stoppable {
								plain := strings.TrimRight(ansi.Strip(row.text), " ")
								if !strings.HasSuffix(plain, jobStopGlyph) {
									t.Fatalf("width=%d: missing stop glyph in %q", width, plain)
								}
								glyphColumn := ansi.StringWidth(plain) - ansi.StringWidth(jobStopGlyph)
								if glyphColumn < row.stopZoneStart || glyphColumn >= row.stopZoneEnd {
									t.Fatalf("width=%d: stop glyph at %d outside [%d,%d)", width, glyphColumn, row.stopZoneStart, row.stopZoneEnd)
								}
							}
						}
					}
				}
			}
		}
	}
}

func TestJobRowMarksEndedOwner(t *testing.T) {
	ApplyTheme(uitheme.Default())
	now := time.Now()
	job := tools.JobState{ID: "job-1", AgentID: "worker-ended", Status: jobStatusRunning, Description: "sample job", StartedAt: now.Add(-time.Hour)}

	row := renderJobRow(64, job, true, now, dialogJobRowStyles(), false)
	plain := ansi.Strip(row.text)
	if !strings.Contains(plain, "(owner ended)") {
		t.Fatalf("owner-ended row = %q, want the marker", plain)
	}
	if got := ansi.StringWidth(row.text); got != 64 {
		t.Fatalf("owner-ended row width = %d, want 64", got)
	}
	if strings.Contains(ansi.Strip(renderJobRow(64, job, false, now, dialogJobRowStyles(), false).text), "(owner ended)") {
		t.Fatal("live-owner row must not carry the ended marker")
	}

	// A marker without room for the label is dropped instead of replacing it.
	narrow := ansi.Strip(renderJobRow(8, job, true, now, dialogJobRowStyles(), false).text)
	if strings.Contains(narrow, "(owner ended)") {
		t.Fatalf("narrow owner-ended row = %q, want the label to win", narrow)
	}
}

func TestJobOwnerEndedUsesOnlyTerminalStatuses(t *testing.T) {
	m := Model{sidebar: NewSidebar(uitheme.Default())}
	m.sidebar.UpdateStatus("worker-ended", subAgentStatusDone)
	job := tools.JobState{AgentID: "worker-ended"}
	if !m.jobOwnerEnded(job) {
		t.Fatal("done owner was not treated as ended")
	}
	m.sidebar.UpdateStatus("worker-ended", string(agent.SubAgentStateWaitingJob))
	if m.jobOwnerEnded(job) {
		t.Fatal("waiting_job owner must not be treated as ended")
	}
	m.sidebar.UpdateStatus("worker-ended", string(agent.SubAgentStateCancelled))
	if !m.jobOwnerEnded(job) {
		t.Fatal("cancelled owner was not treated as ended")
	}
}

func TestJobRowQuietColumnResponsive(t *testing.T) {
	ApplyTheme(uitheme.Default())
	now := time.Now()
	job := tools.JobState{ID: "job-1", Status: jobStatusRunning, Description: "sample job", StartedAt: now.Add(-time.Hour)}
	for _, width := range []int{24, 64} {
		row := renderJobRow(width, job, false, now, dialogJobRowStyles(), true)
		plain := ansi.Strip(row.text)
		if strings.Contains(plain, "no output") != (width == 64) {
			t.Fatalf("width=%d: unexpected quiet column in %q", width, plain)
		}
		if !strings.Contains(plain, job.Description) {
			t.Fatalf("width=%d: job description missing from %q", width, plain)
		}
	}
}

func TestJobsOverlayLongQuietRowStopHit(t *testing.T) {
	for _, width := range []int{40, 50, 60, 80} {
		model := newJobsTestModel(t, width, 40)
		model.mode = ModeJobsOverlay
		model.jobsSnapshot = []tools.JobState{{
			ID: "job-1", Status: jobStatusRunning, Description: "sample job", StartedAt: time.Now().Add(-time.Hour),
		}}
		model.activeJobsSnapshot = model.jobsSnapshot
		model.jobsSnapshotValid = true
		model.jobsSnapshotFrame = model.renderFrameGeneration
		dialog := model.renderJobsOverlayDialog()
		rect := centeredRect(model.ensureLayout().area, dialog)
		found := false
		for lineIndex, line := range strings.Split(dialog, "\n") {
			plain := ansi.Strip(line)
			glyphIndex := strings.Index(plain, " "+jobStopGlyph+" ")
			if glyphIndex < 0 {
				continue
			}
			found = true
			column := ansi.StringWidth(plain[:glyphIndex+1])
			jobID, inStopZone, ok := model.jobsOverlayRowAt(rect.Min.X+column, rect.Min.Y+lineIndex)
			if !ok || !inStopZone || jobID != "job-1" {
				t.Fatalf("width=%d: visible stop glyph did not hit job: id=%q stop=%v ok=%v", width, jobID, inStopZone, ok)
			}
		}
		if !found {
			t.Fatalf("width=%d: no visible stop glyph in %q", width, ansi.Strip(dialog))
		}
	}
}
