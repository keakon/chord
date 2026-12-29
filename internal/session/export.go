package session

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"

	"github.com/keakon/chord/internal/convformat"
	"github.com/keakon/chord/internal/jsonx"
	"github.com/keakon/chord/internal/message"
	"github.com/keakon/chord/internal/replayblob"
)

// ---------------------------------------------------------------------------
// Export format types
// ---------------------------------------------------------------------------

// CurrentVersion is the format version for exported sessions.
const CurrentVersion = "1"

// ExportedSession is the top-level structure for a session export file.
type ExportedSession struct {
	Version   string            `json:"version"`
	CreatedAt time.Time         `json:"created_at"`
	Messages  []ExportedMessage `json:"messages"`
	Stats     *SessionStats     `json:"stats,omitzero"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// ExportedMessage is a simplified representation of a conversation message
// suitable for cross-device migration and offline inspection.
//
// Note: multi-part user attachments (e.g. image ContentParts) are intentionally
// not embedded in export files; only the plain message Content is exported.
type ExportedMessage struct {
	Usage                     *message.TokenUsage            `json:"usage,omitzero"`
	DeliveredFiles            []message.DeliveredFile        `json:"delivered_files,omitempty"`
	CompactionDeliveredFiles  []message.DeliveredFile        `json:"compaction_delivered_files,omitempty"`
	FileLinkBaseDir           string                         `json:"file_link_base_dir,omitempty"`
	DirectoryInstructions     *message.DirectoryInstructions `json:"directory_instructions,omitzero"`
	SkillActivation           *message.SkillActivationFact   `json:"skill_activation,omitzero"`
	SkillDiscovery            *message.SkillDiscoveryRecord  `json:"skill_discovery,omitzero"`
	CompactionSkillActivation *message.SkillActivationCarry  `json:"compaction_skill_activation,omitzero"`
	CompactionTaskEvidence    *message.TaskEvidence          `json:"compaction_task_evidence,omitzero"`
	Role                      message.Role                   `json:"role"`
	Content                   string                         `json:"content"`
	Kind                      string                         `json:"kind,omitempty"`
	ToolCallID                string                         `json:"tool_call_id,omitempty"`
	ToolStatus                string                         `json:"tool_status,omitempty"`      // success / error / cancelled outcome of a tool result
	ToolDiff                  string                         `json:"tool_diff,omitempty"`        // unified diff for Write/Edit results
	ToolDiffAdded             int                            `json:"tool_diff_added,omitzero"`   // full added-line count before diff truncation
	ToolDiffRemoved           int                            `json:"tool_diff_removed,omitzero"` // full removed-line count before diff truncation
	ToolDurationMs            int64                          `json:"tool_duration_ms,omitzero"`
	LSPReviews                []message.LSPReview            `json:"lsp_reviews,omitempty"`
	Audit                     *message.ToolArgsAudit         `json:"audit,omitzero"`
	FileState                 *message.ToolFileState         `json:"file_state,omitzero"`
	FileAttributionIncomplete bool                           `json:"file_attribution_incomplete,omitzero"`
	ToolChangedPaths          []string                       `json:"tool_changed_paths,omitempty"`
	ToolCalls                 []ExportedToolCall             `json:"tool_calls,omitempty"`
	ThinkingBlocks            []message.ThinkingBlock        `json:"thinking_blocks,omitempty"`
	ResponsesOutput           []message.ResponsesOutputItem  `json:"responses_output,omitempty"`
	NativeTools               *message.NativeToolHistory     `json:"native_tools,omitzero"`
	GeminiParts               []message.GeminiReplayPart     `json:"gemini_parts,omitempty"`
	ReasoningContent          string                         `json:"reasoning_content,omitempty"`
	IsCompactionSummary       bool                           `json:"is_compaction_summary,omitzero"`
	CompactionRequestSources  map[string]string              `json:"compaction_request_sources,omitempty"`
	CompactionFileRevisions   map[string]string              `json:"compaction_file_revisions,omitempty"`
	Provenance                *message.MessageProvenance     `json:"provenance,omitzero"`
	Timestamp                 time.Time                      `json:"timestamp"`
	// ToolRecoveryState classifies synthetic restore / barrier-failure results
	// (not_started / outcome_unknown). Ordinary results leave it empty.
	ToolRecoveryState string `json:"tool_recovery_state,omitempty"`
}

// ExportedToolCall is a simplified tool call representation for export.
// The Args field is stored as a raw JSON string rather than json.RawMessage
// so the export file is human-readable.
type ExportedToolCall struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Args             string `json:"args"`
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

// SessionStats holds aggregated usage statistics for a session.
// This is defined in the session package to avoid a dependency on the
// analytics package (which may not exist yet). When analytics is available,
// callers can convert from analytics.SessionStats to this type.
type SessionStats struct {
	InputTokens      int64              `json:"input_tokens"`
	OutputTokens     int64              `json:"output_tokens"`
	CacheReadTokens  int64              `json:"cache_read_tokens,omitzero"`
	CacheWriteTokens int64              `json:"cache_write_tokens,omitzero"`
	ReasoningTokens  int64              `json:"reasoning_tokens,omitzero"`
	LLMCalls         int64              `json:"llm_calls"`
	EstimatedCost    float64            `json:"estimated_cost"`
	ByModel          map[string]float64 `json:"by_model,omitempty"`
}

// ---------------------------------------------------------------------------
// Export functions
// ---------------------------------------------------------------------------

// Export creates a non-materialized ExportedSession snapshot from the given
// messages and optional metadata. It is used by Markdown and projection paths
// that do not consume encrypted Responses replay payloads. The stats parameter
// is optional (may be nil).
//
// The metadata map can include arbitrary key-value pairs such as:
//   - "model": the LLM model name
//   - "project_path": the project root directory
//   - session_id: persistent session directory name (<state>/sessions/<project-key>/<id>)
//   - "instance_id": main agent instance id (e.g. main-1); distinct from session_id
//   - "chord_version": the build version
func Export(
	messages []message.Message,
	stats *SessionStats,
	metadata map[string]string,
) *ExportedSession {
	if messages == nil {
		messages = []message.Message{}
	}

	exported := &ExportedSession{
		Version:   CurrentVersion,
		CreatedAt: time.Now().UTC(),
		Stats:     stats,
		Metadata:  metadata,
		Messages:  make([]ExportedMessage, 0, len(messages)),
	}

	now := time.Now().UTC()
	for i, msg := range messages {
		var provenance *message.MessageProvenance
		if msg.Provenance != nil {
			copy := *msg.Provenance
			provenance = &copy
		}
		em := ExportedMessage{
			Role:                      msg.Role,
			Content:                   msg.Content,
			Kind:                      msg.Kind,
			ToolCallID:                msg.ToolCallID,
			ToolStatus:                msg.ToolStatus,
			ToolDiff:                  msg.ToolDiff,
			ToolDiffAdded:             msg.ToolDiffAdded,
			ToolDiffRemoved:           msg.ToolDiffRemoved,
			ToolDurationMs:            msg.ToolDurationMs,
			LSPReviews:                append([]message.LSPReview(nil), msg.LSPReviews...),
			Audit:                     msg.Audit.Clone(),
			FileState:                 msg.FileState.Clone(),
			FileAttributionIncomplete: msg.FileAttributionIncomplete,
			ToolChangedPaths:          append([]string(nil), msg.ToolChangedPaths...),
			ThinkingBlocks:            append([]message.ThinkingBlock(nil), msg.ThinkingBlocks...),
			ResponsesOutput:           cloneResponsesOutput(msg.ResponsesOutput),
			GeminiParts:               append([]message.GeminiReplayPart(nil), msg.GeminiParts...),
			NativeTools:               msg.NativeTools.Clone(),
			ReasoningContent:          msg.ReasoningContent,
			Usage:                     msg.Usage.Clone(),
			IsCompactionSummary:       msg.IsCompactionSummary,
			DeliveredFiles:            message.CloneDeliveredFiles(msg.DeliveredFiles),
			CompactionDeliveredFiles:  message.CloneDeliveredFiles(msg.CompactionDeliveredFiles),
			FileLinkBaseDir:           msg.FileLinkBaseDir,
			CompactionFileRevisions:   cloneStringMap(msg.CompactionFileRevisions),
			CompactionRequestSources:  cloneStringMap(msg.CompactionRequestSources),
			Provenance:                provenance,
			ToolRecoveryState:         msg.ToolRecoveryState,
			DirectoryInstructions:     msg.DirectoryInstructions.Clone(),
			SkillActivation:           msg.SkillActivation.Clone(),
			SkillDiscovery:            msg.SkillDiscovery.Clone(),
			CompactionSkillActivation: msg.CompactionSkillActivation.Clone(),
			CompactionTaskEvidence:    msg.CompactionTaskEvidence.Clone(),
			// Use incremental timestamps (1µs apart) to preserve ordering
			// since source messages don't carry original timestamps.
			Timestamp: now.Add(time.Duration(i) * time.Microsecond),
		}

		// Convert tool calls to simplified format.
		for _, tc := range msg.ToolCalls {
			em.ToolCalls = append(em.ToolCalls, ExportedToolCall{
				ID:               tc.ID,
				Name:             tc.Name,
				Args:             string(tc.Args),
				ThoughtSignature: tc.ThoughtSignature,
			})
		}

		exported.Messages = append(exported.Messages, em)
	}

	return exported
}

// ExportWithError creates a self-contained ExportedSession, materializing
// referenced Responses encrypted replay payloads. The stats parameter is
// optional (may be nil).
func ExportWithError(
	messages []message.Message,
	stats *SessionStats,
	metadata map[string]string,
) (*ExportedSession, error) {
	exported := Export(messages, stats, metadata)
	var reader replayblob.Reader
	defer reader.Close()
	for messageIndex := range exported.Messages {
		items := exported.Messages[messageIndex].ResponsesOutput
		for itemIndex := range items {
			if items[itemIndex].EncryptedContentRef == nil {
				continue
			}
			content, err := reader.Materialize(items[itemIndex])
			if err != nil {
				return nil, fmt.Errorf("materialize Responses encrypted content at message %d item %d: %w", messageIndex, itemIndex, err)
			}
			items[itemIndex].EncryptedContent = content
			items[itemIndex].EncryptedContentRef = nil
		}
	}
	return exported, nil
}

func cloneResponsesOutput(items []message.ResponsesOutputItem) []message.ResponsesOutputItem {
	if len(items) == 0 {
		return nil
	}
	cloned := append([]message.ResponsesOutputItem(nil), items...)
	for i := range cloned {
		cloned[i].Content = append([]message.ResponsesOutputContent(nil), items[i].Content...)
		cloned[i].Summary = append([]message.ResponsesReasoningSummary(nil), items[i].Summary...)
		cloned[i].EncryptedContentRef = items[i].EncryptedContentRef.Clone()
	}
	return cloned
}

func cloneStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(values))
	maps.Copy(cloned, values)
	return cloned
}

// ExportToFile serialises the session to a JSON file at the given path.
// The JSON is pretty-printed for human readability. Parent directories are
// NOT created automatically — the caller should ensure they exist.
func ExportToFile(session *ExportedSession, path string) error {
	if session == nil {
		return fmt.Errorf("session is nil")
	}

	data, err := jsonx.MarshalIndent(session, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal session: %w", err)
	}

	if err := os.WriteFile(path, data, 0644); err != nil {
		return fmt.Errorf("write file %s: %w", path, err)
	}

	return nil
}

// ---------------------------------------------------------------------------
// Plain-text export (unified with TUI card copy via convformat)
// ---------------------------------------------------------------------------

// ExportToMarkdown converts an ExportedSession to Markdown for both people and models.
// Conversation blocks are separated with convformat.BlockSep; tool calls and
// tool results use Markdown headings and sections instead of raw label-only text.
func ExportToMarkdown(session *ExportedSession) string {
	if session == nil {
		return ""
	}

	var sb strings.Builder

	// Header (plain lines)
	sb.WriteString("Session Export\n\n")
	if model, ok := session.Metadata["model"]; ok && model != "" {
		fmt.Fprintf(&sb, "Model: %s\n", model)
	}
	fmt.Fprintf(&sb, "Date: %s\n", session.CreatedAt.Format(time.RFC3339))
	if project, ok := session.Metadata["project_path"]; ok && project != "" {
		fmt.Fprintf(&sb, "Project: %s\n", project)
	}
	if session.Stats != nil && session.Stats.EstimatedCost > 0 {
		fmt.Fprintf(&sb, "Cost: $%.4f\n", session.Stats.EstimatedCost)
	}
	if id, ok := session.Metadata[MetadataKeySessionID]; ok && id != "" {
		fmt.Fprintf(&sb, "Session ID: %s\n", id)
	} else if id, ok := session.Metadata[MetadataKeyInstanceID]; ok && id != "" {
		fmt.Fprintf(&sb, "Session ID: %s\n", id)
	}
	sb.WriteString(convformat.BlockSep)

	toolCallNames := make(map[string]string)
	ignoredToolArgs := make(map[string][]string)
	for _, em := range session.Messages {
		for _, tc := range em.ToolCalls {
			toolCallNames[tc.ID] = tc.Name
		}
		// The audit lives on the tool result, while the tool call is printed
		// with the assistant message, so collect the dropped arguments up front.
		if em.ToolCallID != "" {
			if lines := convformat.IgnoredArgLines(em.Audit); len(lines) > 0 {
				ignoredToolArgs[em.ToolCallID] = lines
			}
		}
	}

	var needSep bool
	for _, em := range session.Messages {
		if em.Kind == message.KindDirectoryInstructions || em.Kind == message.KindSkillDiscovery {
			continue
		}
		switch em.Role {
		case "system":
			continue

		case "user":
			if needSep {
				sb.WriteString(convformat.BlockSep)
			}
			if _, cmd, output, failed, ok := convformat.TryParseUserShellPersistedMessage(em.Content); ok {
				sb.WriteString(convformat.LocalShellBlockString(cmd, output, failed))
			} else {
				sb.WriteString(userRoleBlockLabel(em))
				sb.WriteString("\n\n")
				sb.WriteString(em.Content)
			}
			sb.WriteString("\n\n")
			needSep = true

		case "assistant":
			if needSep {
				sb.WriteString(convformat.BlockSep)
			}
			sb.WriteString(convformat.LabelAssistant)
			sb.WriteString("\n\n")
			for _, tb := range em.ThinkingBlocks {
				if tb.Thinking == "" {
					continue
				}
				sb.WriteString(convformat.LabelThinking)
				sb.WriteString("\n\n")
				sb.WriteString(tb.Thinking)
				sb.WriteString("\n\n")
			}
			if em.Content != "" {
				sb.WriteString(em.Content)
				sb.WriteString("\n\n")
			}
			writeNativeToolMarkdown(&sb, em.NativeTools)
			for _, tc := range em.ToolCalls {
				sb.WriteString(convformat.ToolCallMarkdown(tc.Name, tc.Args, ignoredToolArgs[tc.ID], "", ""))
				sb.WriteString("\n\n")
			}
			needSep = true

		case "tool":
			if needSep {
				sb.WriteString(convformat.BlockSep)
			}
			toolName := toolCallNames[em.ToolCallID]
			if toolName == "" {
				toolName = "unknown"
			}
			sb.WriteString(convformat.ToolResultMarkdown(toolName, em.Content, em.ToolDiff))
			switch em.ToolRecoveryState {
			case message.ToolRecoveryStateOutcomeUnknown:
				sb.WriteString("\n\n> ⚠ This tool had started before the session was interrupted and its result was not persisted; its side effects may be partially or fully applied. Verify the current state before retrying.")
			case message.ToolRecoveryStateNotStarted:
				sb.WriteString("\n\n> This tool had not started before the session was interrupted; no result was produced. Re-check preconditions before retrying.")
			}
			sb.WriteString("\n")
			needSep = true
		}
	}

	if session.Stats != nil {
		sb.WriteString(convformat.BlockSep)
		sb.WriteString("Session Statistics\n\n")
		fmt.Fprintf(&sb, "Input Tokens: %d\n", session.Stats.InputTokens)
		fmt.Fprintf(&sb, "Output Tokens: %d\n", session.Stats.OutputTokens)
		if session.Stats.CacheReadTokens > 0 {
			fmt.Fprintf(&sb, "Cache Read Tokens: %d\n", session.Stats.CacheReadTokens)
		}
		if session.Stats.CacheWriteTokens > 0 {
			fmt.Fprintf(&sb, "Cache Write Tokens: %d\n", session.Stats.CacheWriteTokens)
		}
		if session.Stats.ReasoningTokens > 0 {
			fmt.Fprintf(&sb, "Reasoning Tokens: %d\n", session.Stats.ReasoningTokens)
		}
		fmt.Fprintf(&sb, "LLM Calls: %d\n", session.Stats.LLMCalls)
		fmt.Fprintf(&sb, "Estimated Cost: $%.4f\n", session.Stats.EstimatedCost)
	}

	return sb.String()
}

// ExportMarkdownToFile renders the session as Markdown and writes it to the
// given path. Parent directories are NOT created — the caller should ensure
// they exist.
func ExportMarkdownToFile(session *ExportedSession, path string) error {
	if session == nil {
		return fmt.Errorf("session is nil")
	}
	md := ExportToMarkdown(session)
	if err := os.WriteFile(path, []byte(md), 0644); err != nil {
		return fmt.Errorf("write file %s: %w", path, err)
	}
	return nil
}

// ToMessages converts the exported messages back to internal Message format.
// Tool calls are restored from their simplified representation.
func (es *ExportedSession) ToMessages() []message.Message {
	if es == nil || len(es.Messages) == 0 {
		return nil
	}

	msgs := make([]message.Message, 0, len(es.Messages))
	for _, em := range es.Messages {
		var provenance *message.MessageProvenance
		if em.Provenance != nil {
			copy := *em.Provenance
			provenance = &copy
		}
		msg := message.Message{
			Role:                      em.Role,
			Content:                   em.Content,
			Kind:                      em.Kind,
			ToolCallID:                em.ToolCallID,
			ToolStatus:                em.ToolStatus,
			ToolDiff:                  em.ToolDiff,
			ToolDiffAdded:             em.ToolDiffAdded,
			ToolDiffRemoved:           em.ToolDiffRemoved,
			ToolDurationMs:            em.ToolDurationMs,
			LSPReviews:                append([]message.LSPReview(nil), em.LSPReviews...),
			Audit:                     em.Audit.Clone(),
			FileState:                 em.FileState.Clone(),
			FileAttributionIncomplete: em.FileAttributionIncomplete,
			ToolChangedPaths:          append([]string(nil), em.ToolChangedPaths...),
			ThinkingBlocks:            append([]message.ThinkingBlock(nil), em.ThinkingBlocks...),
			ResponsesOutput:           cloneResponsesOutput(em.ResponsesOutput),
			GeminiParts:               append([]message.GeminiReplayPart(nil), em.GeminiParts...),
			NativeTools:               em.NativeTools.Clone(),
			ReasoningContent:          em.ReasoningContent,
			Usage:                     em.Usage.Clone(),
			IsCompactionSummary:       em.IsCompactionSummary,
			DeliveredFiles:            message.CloneDeliveredFiles(em.DeliveredFiles),
			CompactionDeliveredFiles:  message.CloneDeliveredFiles(em.CompactionDeliveredFiles),
			FileLinkBaseDir:           em.FileLinkBaseDir,
			CompactionFileRevisions:   cloneStringMap(em.CompactionFileRevisions),
			CompactionRequestSources:  cloneStringMap(em.CompactionRequestSources),
			Provenance:                provenance,
			ToolRecoveryState:         em.ToolRecoveryState,
			DirectoryInstructions:     em.DirectoryInstructions.Clone(),
			SkillActivation:           em.SkillActivation.Clone(),
			SkillDiscovery:            em.SkillDiscovery.Clone(),
			CompactionSkillActivation: em.CompactionSkillActivation.Clone(),
			CompactionTaskEvidence:    em.CompactionTaskEvidence.Clone(),
		}

		// Restore tool calls.
		for _, etc := range em.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, message.ToolCall{
				ID:               etc.ID,
				Name:             etc.Name,
				Args:             json.RawMessage(etc.Args),
				ThoughtSignature: etc.ThoughtSignature,
			})
		}

		msgs = append(msgs, msg)
	}

	return msgs
}

// userRoleBlockLabel labels a user-role row. The user's own input keeps
// LabelUser; a row the runtime injected (mailbox, job result, notice,
// checkpoint) gets the runtime-notice label, decided by the same rule
// message.IsUserAuthored applies to live history.
func userRoleBlockLabel(em ExportedMessage) string {
	if em.IsCompactionSummary {
		return convformat.RuntimeNoticeLabel(exportCheckpointNoticeKind)
	}
	if message.IsUserAuthored(message.Message{Role: message.RoleUser, Kind: em.Kind}) {
		return convformat.LabelUser
	}
	return convformat.RuntimeNoticeLabel(em.Kind)
}

// exportCheckpointNoticeKind names a compaction checkpoint row in export
// labels; checkpoints carry no message kind of their own.
const exportCheckpointNoticeKind = "checkpoint"
