package agent

import (
	"strings"
	"unicode"

	"github.com/keakon/golog/log"

	"github.com/keakon/chord/internal/recovery"
)

func (a *MainAgent) setInitialWorkflowSessionTitle(name string) {
	name = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, name)), " ")
	if name == "" {
		return
	}
	if summary := a.GetSessionSummary(); summary != nil &&
		(summary.Title != "" || summary.FirstUserMessage != "" || summary.OriginalFirstUserMessage != "") {
		return
	}

	title := "Workflow: " + name
	updated := false
	err := recovery.UpdateSessionMeta(a.SessionDir(), func(meta *recovery.SessionMeta) {
		if meta.Title != "" {
			return
		}
		meta.Title = title
		updated = true
	})
	if err != nil {
		log.Warnf("set initial workflow session title: %v", err)
		return
	}
	if !updated {
		return
	}
	a.refreshSessionSummary()
	a.emitToTUI(SessionTitleChangedEvent{Title: title})
}
