package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/keakon/chord/internal/jsonx"
)

const (
	QuestionPolicyUserRequired    = "user_required"
	QuestionPolicyDefaultAllowed  = "default_allowed"
	QuestionPolicyOptional        = "optional"
	QuestionOutcomeAnswered       = "answered"
	QuestionOutcomeDefaulted      = "defaulted"
	QuestionOutcomeNoResponse     = "no_response"
	QuestionOutcomeSuperseded     = "superseded"
	QuestionOutcomeCancelled      = "cancelled"
	QuestionOutcomeError          = "error"
	QuestionStatusAccepted        = "accepted"
	QuestionStatusResolved        = "resolved"
	QuestionStatusWaitInterrupted = "wait_interrupted"
	QuestionStatusWaitTimedOut    = "wait_timed_out"
	QuestionWaitTimeout           = 5 * time.Minute
	QuestionRequiredTimeout       = 5 * time.Minute
	MaxQuestionBatch              = 4
	MaxPendingQuestions           = 32
	MaxQuestionTextBytes          = 8192
	MaxQuestionHeaderBytes        = 256
	MaxQuestionOptionLabelBytes   = 1024
	MaxQuestionOptions            = 16
)

// QuestionWaitTimeoutGuidance is shared by the tool description and pending-question prompt.
const QuestionWaitTimeoutGuidance = "After wait_timed_out, pending_ids list questions unresolved when that wait ended; any answers returned with the result remain valid. This reports only the wait-end state, not what will happen next. Follow each question's response_policy and configured timer: user_required closes with no_response after 5 minutes without reported user activity, and reported activity resets its timer; a channel that cannot report activity uses a fixed 5-minute deadline from presentation. default_allowed may resolve to its explicit default when its timer expires, and optional may close with no_response when its timer expires. Only a pending user_required question requires user input and blocks completion. A required question that timed out has no answer; once observed, it does not by itself block completion. After receiving that result, decide according to the original request whether to make an in-scope decision, defer, or ask again; ask again only if the decision is needed, as a new question with its own timeout. Silence or a wait timeout is not an answer, consent, or authorization. An inactivity timeout, a configured default, or a missing answer is also not user consent or authorization, and none of them bypasses separate approval requirements. Do not present your own decision as the user's answer. A late answer to a closed question is a Question Result, not evidence that the user answered before the timeout. The timeout does not show whether the user is away; do not infer their availability. A required timeout may mean the user stepped away or a channel was still preparing an answer. Do not repeat wait_for automatically. Wait again only if the user asks or a concrete reason makes another bounded wait useful. Otherwise continue independent work; if blocked by a pending user_required question, leave it open and report that user input is still needed; if a required question timed out, report that no decision was received. If the user's request already explicitly authorizes this decision, stay within that scope instead of asking or waiting."

// questionPriorDecisionGuidance keeps an answered authorization from being
// asked for again: checkpoints carry answered questions as User decisions in
// the Session Anchors.
const questionPriorDecisionGuidance = "Before asking for authorization, check any Session Anchors and User decisions in context: an answered authorization covers repeated operations of the same class unless the user limited its scope."

type QuestionItem struct {
	Question        string           `json:"question"`
	Header          string           `json:"header"`
	Options         []QuestionOption `json:"options,omitempty"`
	Multiple        bool             `json:"multiple,omitzero"`
	ResponsePolicy  string           `json:"response_policy,omitempty"`
	DefaultOptionID string           `json:"default_option_id,omitempty"`
}

type QuestionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type QuestionAnswer struct {
	QuestionID  string   `json:"question_id"`
	ResultID    string   `json:"result_id,omitempty"`
	Header      string   `json:"header"`
	Selected    []string `json:"selected,omitempty"`
	SelectedIDs []string `json:"selected_ids,omitempty"`
	Outcome     string   `json:"outcome"`
	Reason      string   `json:"reason,omitempty"`
}

type QuestionArgs struct {
	Questions []QuestionItem `json:"questions,omitempty"`
	Wait      *bool          `json:"wait,omitzero"`
	WaitFor   []string       `json:"wait_for,omitempty"`
}

func (a QuestionArgs) Waits() bool { return a.Wait == nil || *a.Wait }

type QuestionResult struct {
	Status      string           `json:"status"`
	BatchID     string           `json:"batch_id,omitempty"`
	QuestionIDs []string         `json:"question_ids,omitempty"`
	Answers     []QuestionAnswer `json:"answers,omitempty"`
	PendingIDs  []string         `json:"pending_ids,omitempty"`
}

type QuestionFunc func(context.Context, QuestionArgs) (QuestionResult, error)

type QuestionTool struct {
	questionFn  QuestionFunc
	synchronous bool
}

func NewQuestionTool(fn QuestionFunc) *QuestionTool { return &QuestionTool{questionFn: fn} }
func (t *QuestionTool) Synchronous() *QuestionTool {
	return &QuestionTool{questionFn: t.questionFn, synchronous: true}
}
func (QuestionTool) Name() string         { return NameQuestion }
func (QuestionTool) IsReadOnly() bool     { return true }
func (t *QuestionTool) IsAvailable() bool { return t.questionFn != nil }
func (t *QuestionTool) Description() string {
	s := fmt.Sprintf("Ask for user decisions in the user's language. Users can select options or enter text. user_required is the default policy. Each blocking wait lasts up to %s and may return wait_timed_out with pending_ids. A wait timeout ends only the wait; it does not answer or close the question. ", QuestionWaitTimeout)
	s += QuestionWaitTimeoutGuidance + " default_allowed requires an explicit single-choice default; optional may close unanswered. " + questionPriorDecisionGuidance
	if !t.synchronous {
		// The wait contract has to be spelled out here: nothing else tells the
		// model what a wait returns. A later wait reports only outcomes already
		// delivered on earlier requests, and can stop early when another
		// decision in the task arrives.
		s += " Supply questions to create and wait, set wait=false to create and continue independent work, or supply wait_for IDs to block for those decisions. During the wait, mailbox notifications are queued for the next request. wait_for is an argument of this tool, never a field of a question object; questions and wait_for are exclusive; wait applies only to creation. A wait for questions this call did not ask reports only their outcome, because the chosen values were delivered when each decision was made; a wait also returns early with pending_ids when another decision in the task arrives. Never poll or recreate pending questions."
	} else {
		s += " questions and wait_for are mutually exclusive; provide only one. wait_for may reference only existing questions owned by this task; do not recreate pending questions."
	}
	return s
}

// questionItemSchema describes one entry of "questions". A create needs
// question and header, but the requirement is declared as an alternative rather
// than as the item's own required pair: a model waiting for a question it has
// already asked tends to hang wait_for off the question object it is looking at,
// and that item then carries wait_for and nothing else. DecodeQuestionArgs
// accepts that spelling and hoists the IDs, so the item schema has to admit it —
// the validator strips an undeclared field silently, and the call that follows
// then reads as "create", which is how one pending question becomes two.
// The provider-specific Gemini converter normalizes these branches on the wire;
// do not assume every backend accepts a branch carrying only "required".
func questionItemSchema(allowWaitFor bool) map[string]any {
	props := map[string]any{
		"question": map[string]any{"type": "string"}, "header": map[string]any{"type": "string", "description": "Short display label"},
		"options":           map[string]any{"type": "array", "maxItems": MaxQuestionOptions, "items": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string", "description": "Unique stable option ID"}, "label": map[string]any{"type": "string"}, "description": map[string]any{"type": "string"}}, "required": []string{"id", "label"}, "additionalProperties": false}},
		"multiple":          map[string]any{"type": "boolean", "description": "Allow multiple choices. Defaults to false."},
		"response_policy":   map[string]any{"type": "string", "enum": []string{QuestionPolicyUserRequired, QuestionPolicyDefaultAllowed, QuestionPolicyOptional}},
		"default_option_id": map[string]any{"type": "string", "description": "Required only for default_allowed; references options.id"},
	}
	alternatives := []map[string]any{{"required": []string{"question", "header"}}}
	if allowWaitFor {
		props["wait_for"] = map[string]any{"type": "array", "minItems": 1, "maxItems": MaxPendingQuestions, "items": map[string]any{"type": "string"}, "description": "Existing question IDs to wait for. Prefer the top-level wait_for; this spelling is accepted only on an item that carries nothing else, and is then treated exactly like the top-level argument."}
		alternatives = append(alternatives, map[string]any{"required": []string{"wait_for"}})
	}
	return map[string]any{"type": "object", "properties": props, "anyOf": alternatives, "additionalProperties": false}
}

func (t *QuestionTool) Parameters() map[string]any {
	properties := map[string]any{
		"questions": map[string]any{"type": "array", "minItems": 1, "maxItems": MaxQuestionBatch, "coerceFromObject": true, "items": questionItemSchema(true)},
	}
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if t.synchronous {
		properties["wait_for"] = map[string]any{"type": "array", "minItems": 1, "maxItems": MaxPendingQuestions, "items": map[string]any{"type": "string"}, "description": "Existing question IDs owned by the current task"}
	} else {
		properties["wait"] = map[string]any{"type": "boolean", "description": "Creation only; default true"}
		properties["wait_for"] = map[string]any{"type": "array", "minItems": 1, "maxItems": MaxPendingQuestions, "items": map[string]any{"type": "string"}, "description": "Existing question IDs owned by the current task"}
	}
	return schema
}

func ValidateQuestionItems(items []QuestionItem) error {
	if len(items) == 0 || len(items) > MaxQuestionBatch {
		return fmt.Errorf("questions must contain 1 to %d items", MaxQuestionBatch)
	}
	for i, q := range items {
		if strings.TrimSpace(q.Question) == "" || strings.TrimSpace(q.Header) == "" {
			return fmt.Errorf("question[%d]: question and header are required", i)
		}
		if len(q.Question) > MaxQuestionTextBytes || len(q.Header) > MaxQuestionHeaderBytes || len(q.Options) > MaxQuestionOptions {
			return fmt.Errorf("question[%d]: size limit exceeded", i)
		}
		ids := map[string]bool{}
		for _, o := range q.Options {
			if strings.TrimSpace(o.ID) == "" || strings.TrimSpace(o.Label) == "" || ids[o.ID] || len(o.ID) > 128 || len(o.Label) > MaxQuestionOptionLabelBytes || len(o.Description) > MaxQuestionTextBytes {
				return fmt.Errorf("question[%d]: options require unique nonempty IDs and bounded labels/descriptions", i)
			}
			ids[o.ID] = true
		}
		switch q.ResponsePolicy {
		case "", QuestionPolicyUserRequired, QuestionPolicyOptional:
			if q.DefaultOptionID != "" {
				return fmt.Errorf("question[%d]: default requires default_allowed", i)
			}
		case QuestionPolicyDefaultAllowed:
			if q.Multiple || !ids[q.DefaultOptionID] {
				return fmt.Errorf("question[%d]: default_allowed requires a valid single-choice default", i)
			}
		default:
			return fmt.Errorf("question[%d]: unknown response_policy", i)
		}
	}
	return nil
}
func (t *QuestionTool) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	args, err := DecodeQuestionArgs(raw)
	if err != nil {
		return "", err
	}
	if t.synchronous && (len(args.WaitFor) == 0 && !args.Waits()) {
		return "", fmt.Errorf("asynchronous questions are available only to the main agent")
	}
	if t.questionFn == nil {
		return "", fmt.Errorf("question is unavailable")
	}
	result, err := t.questionFn(ctx, args)
	if err != nil {
		return "", fmt.Errorf("question failed: %w", err)
	}
	data, err := jsonx.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("marshal question result: %w", err)
	}
	return string(data), nil
}
