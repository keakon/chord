package message

import (
	"encoding/json"
	"strings"

	"github.com/keakon/chord/internal/texttruncate"
)

// IsQuestionDecision identifies a visible decision from its durable fact. The
// kind controls local-only state visibility; a result without a user-text
// source is a recorded decision regardless of the message's role or prose.
// Withdrawals and replacements carry source_id and remain user-authored input.
func IsQuestionDecision(msg Message) bool {
	if msg.Kind == KindQuestionState || len(msg.Question) == 0 {
		return false
	}
	var fact struct {
		Result   *struct{} `json:"result"`
		SourceID string    `json:"source_id"`
	}
	return json.Unmarshal(msg.Question, &fact) == nil && fact.Result != nil && fact.SourceID == ""
}

// questionOutcomeAnswered is the only question outcome that records a choice
// the user made. It mirrors tools.QuestionOutcomeAnswered, which this package
// cannot import; defaulted, no_response, cancelled and superseded outcomes are
// never user consent.
const questionOutcomeAnswered = "answered"

const (
	// questionDecisionQuestionRunes bounds the question excerpt: the decision
	// needs enough of the question to say what was decided, not all of it.
	// Answers remain whole because an option description can define the scope
	// of the user's consent.
	questionDecisionQuestionRunes = 120
	questionDecisionHeaderSep     = ": "
	questionDecisionAnswerSep     = " → "
)

// FormatQuestionDecision renders one answered question as a single-line user
// decision: "<header>: <question excerpt> → <answer>". The answer is the
// selected option labels or the free text the user entered, kept whole because
// an option description can define the scope of consent. The header comes
// first so QuestionDecisionHeader can recover it as the decision's identity:
// a later answer to a question with the same header replaces the earlier one.
// It returns "" when the header or the answer is empty.
func FormatQuestionDecision(header, question string, answers []string) string {
	header = singleLine(header)
	question = singleLine(question)
	parts := make([]string, 0, len(answers))
	for _, answer := range answers {
		if answer = singleLine(answer); answer != "" {
			parts = append(parts, answer)
		}
	}
	answer := strings.Join(parts, "; ")
	if header == "" || answer == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(header)
	b.WriteString(questionDecisionHeaderSep)
	if question != "" {
		b.WriteString(texttruncate.Runes(question, questionDecisionQuestionRunes, "..."))
		b.WriteString(questionDecisionAnswerSep)
	}
	b.WriteString(answer)
	return singleLine(b.String())
}

// QuestionAnswerText renders one selected option for a decision line: its
// label, followed by the option description, which usually states the scope
// of what the user chose (an authorization's bounds, say). Without it a carried
// "Yes" would outlive the conditions it was given under.
func QuestionAnswerText(label, description string) string {
	label = singleLine(label)
	description = singleLine(description)
	switch {
	case description == "" || description == label:
		return label
	case label == "":
		return description
	default:
		return label + " (" + description + ")"
	}
}

// QuestionDecisionHeader returns the header a FormatQuestionDecision line
// starts with, or "" when the line has no header separator.
func QuestionDecisionHeader(line string) string {
	header, _, ok := strings.Cut(strings.TrimSpace(line), questionDecisionHeaderSep)
	if !ok {
		return ""
	}
	return strings.TrimSpace(header)
}

// AnsweredQuestionDecisionText renders the user decision a recorded question
// result carries (an asynchronous answer, a late answer after a wait ended, or
// a revision). Only the answered outcome counts: a system default, a question
// closed without a response, and a cancelled or superseded question are not
// decisions the user made, so they report false. The synchronous answer that
// travels in the question tool result is paired with its call by the agent.
func AnsweredQuestionDecisionText(msg Message) (string, bool) {
	if !IsQuestionDecision(msg) {
		return "", false
	}
	var fact struct {
		Updates []struct {
			ID   string `json:"request_id"`
			Item struct {
				Question string `json:"question"`
				Header   string `json:"header"`
				Options  []struct {
					ID          string `json:"id"`
					Label       string `json:"label"`
					Description string `json:"description"`
				} `json:"options"`
			} `json:"item"`
		} `json:"updates"`
		Result struct {
			QuestionID  string   `json:"question_id"`
			Header      string   `json:"header"`
			Selected    []string `json:"selected"`
			SelectedIDs []string `json:"selected_ids"`
			Outcome     string   `json:"outcome"`
		} `json:"result"`
	}
	if json.Unmarshal(msg.Question, &fact) != nil || fact.Result.Outcome != questionOutcomeAnswered {
		return "", false
	}
	var header, question string
	answers := fact.Result.Selected
	for _, update := range fact.Updates {
		if update.ID != fact.Result.QuestionID {
			continue
		}
		header, question = update.Item.Header, update.Item.Question
		if len(fact.Result.SelectedIDs) == 0 {
			break
		}
		// Selected IDs resolve against the question snapshot, the same way
		// the model-facing decision text pairs each choice with its option.
		answers = make([]string, 0, len(fact.Result.SelectedIDs))
		for i, id := range fact.Result.SelectedIDs {
			label, description := "", ""
			if i < len(fact.Result.Selected) {
				label = fact.Result.Selected[i]
			}
			for _, option := range update.Item.Options {
				if option.ID == id {
					label, description = option.Label, option.Description
					break
				}
			}
			answers = append(answers, QuestionAnswerText(label, description))
		}
		break
	}
	if strings.TrimSpace(header) == "" {
		header = fact.Result.Header
	}
	if strings.TrimSpace(header) == "" {
		header = fact.Result.QuestionID
	}
	text := FormatQuestionDecision(header, question, answers)
	return text, text != ""
}

func singleLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
