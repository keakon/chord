package agent

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/texttruncate"
	"github.com/keakon/chord/internal/tools"
)

// mailboxInjectionPayloadMaxRunes bounds how much free-form payload text one
// mailbox contributes to the owner's conversation. The structured summary and
// metadata lines stay whole; only the bulk payload fields are cut, and the
// marker states the cut. The injection text is also the durable row, so the
// budget lives in this shared formatter instead of per delivery path.
const mailboxInjectionPayloadMaxRunes = 2000

// truncateMailboxPayloadText cuts one mailbox payload field to the injection
// budget with an explicit truncation marker.
func truncateMailboxPayloadText(s string) string {
	return texttruncate.Runes(s, mailboxInjectionPayloadMaxRunes, "...(truncated)")
}

func (a *MainAgent) emitSubAgentMailboxUI(msg SubAgentMailboxMessage) {
	if msg.IsScriptNotification() {
		if toast, ok := scriptNotificationToast(&msg); ok {
			a.emitToTUI(toast)
		}
		return
	}
	if strings.TrimSpace(msg.AgentID) == "" {
		return
	}
	switch msg.Kind {
	case SubAgentMailboxKindProgress:
		a.emitToTUI(AgentStatusEvent{AgentID: msg.AgentID, Status: "running", Message: msg.Summary})
	case SubAgentMailboxKindCompleted:
		a.emitToTUI(AgentStatusEvent{AgentID: msg.AgentID, Status: "done", Message: msg.Summary})
	case SubAgentMailboxKindBlocked, SubAgentMailboxKindDecisionRequired:
		a.emitToTUI(AgentStatusEvent{AgentID: msg.AgentID, Status: "waiting_owner", Message: msg.Summary})
		a.emitToTUI(ToastEvent{Message: msg.Summary, Level: "warn", AgentID: msg.AgentID})
	case SubAgentMailboxKindRiskAlert:
		a.emitToTUI(AgentStatusEvent{AgentID: msg.AgentID, Status: "waiting_owner", Message: msg.Summary})
		a.emitToTUI(ToastEvent{Message: msg.Summary, Level: "error", AgentID: msg.AgentID})
	case SubAgentMailboxKindDirectionChange:
		a.emitToTUI(AgentStatusEvent{AgentID: msg.AgentID, Status: "waiting_owner", Message: msg.Summary})
		a.emitToTUI(ToastEvent{Message: msg.Summary, Level: "warn", AgentID: msg.AgentID})
	case SubAgentMailboxKindNotice:
		a.emitToTUI(AgentStatusEvent{AgentID: msg.AgentID, Status: "running", Message: msg.Summary})
		if msg.Priority == SubAgentMailboxPriorityInterrupt {
			a.emitToTUI(ToastEvent{Message: msg.Summary, Level: "warn", AgentID: msg.AgentID})
		}
	}
}

func (a *MainAgent) refreshSubAgentInboxSummary() {
	// The urgent-count snapshot is derived from the same queue state the
	// mailbox delivery and manual-delivery goroutines mutate, so all queue
	// reads run under subAgentMailboxIDsMu; the summary map itself is
	// published under its own lock after the snapshot is taken.
	counts := make(map[string]int)
	a.subAgentMailboxIDsMu.Lock()
	for _, msg := range a.subAgentInbox.urgent {
		counts[msg.AgentID]++
	}
	for ownerID, queued := range a.ownedSubAgentMailboxes {
		for _, msg := range queued {
			if msg.Priority != SubAgentMailboxPriorityInterrupt && msg.Priority != SubAgentMailboxPriorityUrgent {
				continue
			}
			counts[ownerID]++
		}
	}
	if len(a.pendingSubAgentMailboxes) > 0 {
		for _, pending := range a.pendingSubAgentMailboxes {
			if pending != nil && (pending.Priority == SubAgentMailboxPriorityInterrupt || pending.Priority == SubAgentMailboxPriorityUrgent) {
				counts[pending.AgentID]++
			}
		}
	}
	if !a.activeSubAgentMailboxAck {
		for _, active := range a.activeSubAgentMailboxes {
			if active != nil && (active.Priority == SubAgentMailboxPriorityInterrupt || active.Priority == SubAgentMailboxPriorityUrgent) {
				counts[active.AgentID]++
			}
		}
		if len(a.activeSubAgentMailboxes) == 0 && a.activeSubAgentMailbox != nil &&
			(a.activeSubAgentMailbox.Priority == SubAgentMailboxPriorityInterrupt || a.activeSubAgentMailbox.Priority == SubAgentMailboxPriorityUrgent) {
			counts[a.activeSubAgentMailbox.AgentID]++
		}
	}
	a.subAgentMailboxIDsMu.Unlock()
	a.subAgentInboxSummaryMu.Lock()
	a.subAgentUrgentCounts = counts
	a.subAgentInboxSummaryMu.Unlock()
}

// formatSubAgentMailboxText renders a mailbox message for the agent
// receiving it. Artifact citations follow what that reader can call.
func formatSubAgentMailboxText(msg *SubAgentMailboxMessage, readerVisible bool) string {
	if msg == nil {
		return ""
	}
	if isScriptNotificationMailbox(msg) {
		return formatScriptNotificationText(msg)
	}
	var b strings.Builder
	b.WriteString("SubAgent mailbox update:\n")
	b.WriteString("- agent_id: ")
	b.WriteString(msg.AgentID)
	b.WriteString("\n- task_id: ")
	b.WriteString(msg.TaskID)
	if strings.TrimSpace(msg.OwnerAgentID) != "" {
		b.WriteString("\n- owner_agent_id: ")
		b.WriteString(msg.OwnerAgentID)
	}
	if strings.TrimSpace(msg.OwnerTaskID) != "" {
		b.WriteString("\n- owner_task_id: ")
		b.WriteString(msg.OwnerTaskID)
	}
	if strings.TrimSpace(msg.InReplyTo) != "" {
		b.WriteString("\n- in_reply_to: ")
		b.WriteString(msg.InReplyTo)
	}
	b.WriteString("\n- kind: ")
	b.WriteString(string(msg.Kind))
	b.WriteString("\n- message_type: ")
	b.WriteString(string(msg.MessageType))
	if msg.Subtype != "" {
		b.WriteString("\n- subtype: ")
		b.WriteString(msg.Subtype)
	}
	if msg.SourceTaskID != "" {
		b.WriteString("\n- source: ")
		b.WriteString(fmt.Sprintf("%s#%d", msg.SourceTaskID, msg.SourceAttempt))
	}
	if msg.TargetTaskID != "" {
		b.WriteString("\n- target: ")
		b.WriteString(fmt.Sprintf("%s#%d", msg.TargetTaskID, msg.TargetAttempt))
	}
	if msg.CorrelationID != "" {
		b.WriteString("\n- correlation_id: ")
		b.WriteString(msg.CorrelationID)
	}
	b.WriteString("\n- priority: ")
	b.WriteString(string(msg.Priority))
	b.WriteString("\n- summary: ")
	b.WriteString(msg.Summary)
	// Artifact payloads repeat the summary before the handoff pointer. Strip
	// only a complete leading summary before budgeting the remaining detail.
	summary := strings.TrimSpace(msg.Summary)
	payload := strings.TrimSpace(msg.Payload)
	if rest, ok := strings.CutPrefix(payload, summary); ok && summary != "" {
		rest = strings.TrimLeft(rest, " \t\r")
		if rest == "" || strings.HasPrefix(rest, "\n") {
			payload = strings.TrimSpace(rest)
		}
	}
	if payload != "" {
		b.WriteString("\n- payload: ")
		b.WriteString(truncateMailboxPayloadText(payload))
	}
	if len(msg.MessagePayload) > 0 {
		b.WriteString("\n- message_payload: ")
		b.WriteString(truncateMailboxPayloadText(string(msg.MessagePayload)))
	}
	if len(msg.ArtifactRefs) > 0 {
		citations := make([]string, 0, len(msg.ArtifactRefs))
		for _, ref := range msg.ArtifactRefs {
			if citation := formatArtifactRefCitation(ref, readerVisible); citation != "" {
				citations = append(citations, citation)
			}
		}
		if len(citations) > 0 {
			b.WriteString("\n- artifact_refs:")
			for _, citation := range citations {
				b.WriteString("\n  - ")
				b.WriteString(citation)
			}
		}
	}
	if msg.Completion != nil {
		// The completed mailbox text is the single in-request expression of the
		// completion when the coordination snapshot elides the task (see
		// completionAlreadyDeliveredByMailbox), so the typed-result handle the
		// snapshot would otherwise surface is carried here instead.
		if msg.Completion.ResultType != "" {
			b.WriteString("\n- result_type: ")
			b.WriteString(msg.Completion.ResultType)
		}
		if msg.Completion.FileAttributionIncomplete {
			b.WriteString("\n- file_attribution_incomplete: true")
		}
		if msg.Completion.BlockedReason != "" {
			b.WriteString("\n- blocked_reason: ")
			b.WriteString(msg.Completion.BlockedReason)
		}
		if msg.Completion.ResultRef != nil {
			if citation := formatResultRefCitation(msg.Completion.ResultRef, msg.Completion.ResultType, readerVisible); citation != "" {
				b.WriteString("\n- result_ref: ")
				b.WriteString(citation)
			}
		}
		if len(msg.Completion.ActualFilesChanged) > 0 {
			b.WriteString("\n- actual_files_changed: ")
			b.WriteString(strings.Join(msg.Completion.ActualFilesChanged, ", "))
		}
		if len(msg.Completion.ReportedFilesChanged) > 0 {
			b.WriteString("\n- reported_files_changed: ")
			b.WriteString(strings.Join(msg.Completion.ReportedFilesChanged, ", "))
		}
		for _, line := range completionFileDiffLines(msg.Completion, "- ") {
			b.WriteString("\n")
			b.WriteString(line)
		}
		if len(msg.Completion.RemainingLimitations) > 0 {
			b.WriteString("\n- remaining_limitations: ")
			b.WriteString(strings.Join(msg.Completion.RemainingLimitations, ", "))
		}
		if len(msg.Completion.KnownRisks) > 0 {
			b.WriteString("\n- known_risks: ")
			b.WriteString(strings.Join(msg.Completion.KnownRisks, ", "))
		}
		if len(msg.Completion.FollowUpRecommended) > 0 {
			b.WriteString("\n- follow_up_recommended: ")
			b.WriteString(strings.Join(msg.Completion.FollowUpRecommended, ", "))
		}
		if len(msg.Completion.Artifacts) > 0 {
			// Normalization merges completion artifacts into ArtifactRefs, which
			// the section above already rendered. Keep only refs this mailbox has
			// not shown yet, retaining distinct structured refs even when they
			// share a display path or ID.
			listed := make(map[tools.ArtifactRef]struct{}, len(msg.ArtifactRefs))
			for _, ref := range msg.ArtifactRefs {
				ref = tools.NormalizeArtifactRef(ref)
				if ref.ID != "" || ref.RelPath != "" || ref.Description != "" {
					listed[ref] = struct{}{}
				}
			}
			refs := make([]string, 0, len(msg.Completion.Artifacts))
			for _, ref := range msg.Completion.Artifacts {
				ref = tools.NormalizeArtifactRef(ref)
				if ref.ID == "" && ref.RelPath == "" && ref.Description == "" {
					continue
				}
				if _, ok := listed[ref]; ok {
					continue
				}
				listed[ref] = struct{}{}
				if citation := formatArtifactRefCitation(ref, readerVisible); citation != "" {
					refs = append(refs, citation)
				}
			}
			if len(refs) > 0 {
				b.WriteString("\n- artifact_refs: ")
				b.WriteString(strings.Join(refs, ", "))
			}
		}
		if wt := msg.Completion.Worktree; wt != nil {
			// The owner must be able to act on the result: say which checkout
			// holds it, what it branched from, and how much changed.
			if label := strings.TrimSpace(wt.Name); label != "" {
				b.WriteString("\n- worktree: ")
				b.WriteString(label)
				if branch := strings.TrimSpace(wt.Branch); branch != "" {
					b.WriteString(" (branch ")
					b.WriteString(branch)
					b.WriteString(")")
				}
			}
			if path := strings.TrimSpace(wt.Path); path != "" {
				b.WriteString("\n- worktree_path: ")
				b.WriteString(path)
			}
			if base := strings.TrimSpace(wt.Base); base != "" {
				b.WriteString("\n- worktree_base: ")
				b.WriteString(base)
			}
			if wt.Generation > 0 {
				b.WriteString("\n- worktree_generation: ")
				b.WriteString(strconv.FormatUint(wt.Generation, 10))
			}
			if stat := strings.TrimSpace(wt.DiffStat); stat != "" {
				b.WriteString("\n- worktree_diff_stat:\n  ")
				b.WriteString(strings.ReplaceAll(stat, "\n", "\n  "))
			} else if derr := strings.TrimSpace(wt.DiffError); derr != "" {
				b.WriteString("\n- worktree_diff_stat: unknown (")
				b.WriteString(derr)
				b.WriteString(")")
			}
		}
	}
	if msg.RequiresAck {
		b.WriteString("\n- requires_ack: true")
	}
	return b.String()
}

func mailboxMetadata(msg *SubAgentMailboxMessage) *message.MailboxMetadata {
	if msg == nil {
		return nil
	}
	metadata := &message.MailboxMetadata{
		MessageID:     strings.TrimSpace(msg.MessageID),
		AgentID:       strings.TrimSpace(msg.AgentID),
		TaskID:        strings.TrimSpace(msg.TaskID),
		OwnerAgentID:  strings.TrimSpace(msg.OwnerAgentID),
		OwnerTaskID:   strings.TrimSpace(msg.OwnerTaskID),
		Kind:          strings.TrimSpace(string(msg.Kind)),
		MessageType:   strings.TrimSpace(string(msg.MessageType)),
		Subtype:       strings.TrimSpace(msg.Subtype),
		SourceTaskID:  strings.TrimSpace(msg.SourceTaskID),
		SourceAttempt: msg.SourceAttempt,
		SourceJob:     strings.TrimSpace(msg.SourceJob),
		EventID:       strings.TrimSpace(msg.EventID),
		TargetTaskID:  strings.TrimSpace(msg.TargetTaskID),
		TargetAttempt: msg.TargetAttempt,
		CorrelationID: strings.TrimSpace(msg.CorrelationID),
		InReplyTo:     strings.TrimSpace(msg.InReplyTo),
	}
	refs := mergeArtifactRefs(msg.ArtifactRefs)
	if msg.Completion != nil {
		refs = mergeArtifactRefs(refs, msg.Completion.Artifacts)
		if msg.Completion.ResultRef != nil {
			refs = mergeArtifactRefs(refs, []tools.ArtifactRef{tools.ArtifactRefFromResult(*msg.Completion.ResultRef)})
		}
	}
	if len(refs) > 0 {
		if raw, err := jsonx.Marshal(refs); err == nil {
			metadata.ArtifactRefs = raw
		}
	}
	return metadata
}

func subAgentMailboxConversationMessage(msg *SubAgentMailboxMessage, content string) message.Message {
	return message.Message{
		Role:    message.RoleUser,
		Content: content,
		Kind:    message.KindSubAgentMailbox,
		Mailbox: mailboxMetadata(msg),
	}
}
