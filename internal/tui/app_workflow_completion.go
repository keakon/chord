package tui

import (
	"slices"
	"strings"

	tea "github.com/keakon/bubbletea/v2"

	"github.com/keakon/chord/internal/workflow"
)

type workflowController interface {
	CanRunWorkflow() bool
	RefreshWorkflowNames() error
	SavedWorkflowCandidates() []workflow.Candidate
	StartSavedWorkflow(string) (string, error)
	RerunWorkflowFromUser() (string, error)
}

const (
	workflowToastCannotRun         = "The current role cannot run workflows"
	workflowToastRejectAttachments = "Workflows do not accept attachments or deferred submission"
	workflowToastNoneAvailable     = "No workflows are available"
	workflowToastNotFoundFormat    = "Workflow not found: %s"
	workflowToastStartedFormat     = "Workflow started: %s"
	workflowToastRerunFormat       = "Workflow rerun started: %s"
	workflowToastSavedFormat       = "Saved workflow %s · not run"
	workflowToastCreatedFormat     = "Created workflow %s · not run"
)

type workflowNotice struct{ text, level string }

type workflowNamesRefreshedMsg struct {
	generation uint64
	candidates []workflow.Candidate
	err        error
}

type drawnWorkflowChoice struct {
	value string
	index int
	cmd   slashCommand
}

type workflowCompletionState struct {
	generation uint64
	available  bool
	loading    bool
	candidates []workflow.Candidate
	query      string
	matches    []slashCommand
	drawn      drawnWorkflowChoice
}

func workflowInput(s string) bool {
	return s == workflowCommand || strings.HasPrefix(s, workflowCommand+" ")
}

func (m *Model) workflowCompletionAvailable() bool {
	return m.focusedAgentID == "" && m.workflowCompletion.available
}

func (m *Model) hasCustomWorkflowCommand() bool {
	return slices.ContainsFunc(m.customCommands, func(c slashCommand) bool { return c.Cmd == workflowCommand })
}

func (m *Model) syncWorkflowCompletionCapability() {
	w, ok := m.agent.(workflowController)
	available := ok && w.CanRunWorkflow()
	if available == m.workflowCompletion.available {
		return
	}
	m.resetWorkflowCompletion()
	m.workflowCompletion.available = available
	if available {
		m.setWorkflowCandidates(w.SavedWorkflowCandidates())
	}
}

func (m *Model) resetWorkflowCompletion() {
	m.workflowCompletion = workflowCompletionState{generation: m.workflowCompletion.generation + 1}
	m.slashCache = slashRenderCache{}
}

func (m *Model) refreshWorkflowNames() tea.Cmd {
	w, ok := m.agent.(workflowController)
	if !ok || !m.workflowCompletionAvailable() || m.workflowCompletion.loading {
		return nil
	}
	m.workflowCompletion.loading = true
	generation := m.workflowCompletion.generation
	return func() tea.Msg {
		msg := workflowNamesRefreshedMsg{generation: generation, err: w.RefreshWorkflowNames()}
		if msg.err == nil {
			msg.candidates = w.SavedWorkflowCandidates()
		}
		return msg
	}
}

func (m *Model) applyWorkflowNames(msg workflowNamesRefreshedMsg) tea.Cmd {
	if msg.generation != m.workflowCompletion.generation {
		return nil
	}
	m.workflowCompletion.loading = false
	if msg.err != nil {
		return m.enqueueToast(msg.err.Error(), "error")
	}
	m.setWorkflowCandidates(msg.candidates)
	return nil
}

func (m *Model) setWorkflowCandidates(candidates []workflow.Candidate) {
	state := &m.workflowCompletion
	if slices.Equal(state.candidates, candidates) {
		return
	}
	state.candidates = candidates
	state.query = ""
	state.matches = nil
	m.slashCache = slashRenderCache{}
	// If the selected entry moved, keep its identity highlighted in the
	// next frame. If it vanished, Enter can still use the previous frame's
	// identity until a new frame is drawn (the backend rechecks it).
	drawn := state.drawn
	if drawn.cmd.Workflow && drawn.value == m.input.Value() && drawn.index == m.slashCompleteSelected {
		matches := m.workflowChoices(strings.ToLower(drawn.value))
		if i := slices.IndexFunc(matches, func(c slashCommand) bool { return c.Cmd == drawn.cmd.Cmd }); i >= 0 {
			m.slashCompleteSelected = i
			state.drawn.index = i
		}
	}
}

func (m *Model) workflowChoices(prefix string) []slashCommand {
	state := &m.workflowCompletion
	query := strings.TrimSpace(strings.TrimPrefix(prefix, workflowCommand))
	// The command prefix distinguishes a real empty query from an invalid cache.
	key := workflowCommand + query
	if state.query == key {
		if choice, ok := acceptedWorkflowChoice(prefix, state.matches); ok {
			return []slashCommand{choice}
		}
		return state.matches
	}
	var matches []slashCommand
	for _, candidate := range state.candidates {
		ref := strings.ToLower(candidate.Ref)
		_, name, _ := strings.Cut(ref, ":")
		if !strings.HasPrefix(name, query) && !strings.HasPrefix(ref, query) {
			continue
		}
		choice := slashCommand{Cmd: workflowCommand + " " + candidate.Ref, Workflow: true}
		if candidate.PendingReview {
			choice.Desc = "pending review"
		}
		matches = append(matches, choice)
	}
	state.query, state.matches = key, matches
	if choice, ok := acceptedWorkflowChoice(prefix, matches); ok {
		return []slashCommand{choice}
	}
	return matches
}

func acceptedWorkflowChoice(prefix string, matches []slashCommand) (slashCommand, bool) {
	if !strings.HasSuffix(prefix, " ") {
		return slashCommand{}, false
	}
	completed := strings.TrimSpace(prefix)
	i := slices.IndexFunc(matches, func(choice slashCommand) bool {
		return strings.EqualFold(choice.Cmd, completed)
	})
	if i < 0 {
		return slashCommand{}, false
	}
	return matches[i], true
}

func (m *Model) selectedSlashCompletion(matches []slashCommand) slashCommand {
	drawn := m.workflowCompletion.drawn
	if drawn.cmd.Workflow && m.workflowCompletionAvailable() && drawn.value == m.input.Value() && drawn.index == m.slashCompleteSelected {
		return drawn.cmd
	}
	if len(matches) == 0 {
		return slashCommand{}
	}
	return matches[clampSlashCompleteSelected(m.slashCompleteSelected, len(matches))]
}
