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
	// QuestionDecisionMaxRunes bounds one rendered user decision, so a long
	// free-text answer cannot grow every checkpoint that carries it.
	QuestionDecisionMaxRunes = 240
	// questionDecisionQuestionRunes bounds the question excerpt: the decision
	// needs enough of the question to say what was decided, not all of it.
	questionDecisionQuestionRunes = 120
	questionDecisionHeaderSep     = ": "
	questionDecisionAnswerSep     = " → "
)

// FormatQuestionDecision renders one answered question as a single-line user
// decision: "<header>: <question excerpt> → <answer>". The answer is the
// selected option labels or the free text the user entered. The header comes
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
	return singleLine(texttruncate.Snippet(b.String(), QuestionDecisionMaxRunes))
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
			} `json:"item"`
		} `json:"updates"`
		Result struct {
			QuestionID string   `json:"question_id"`
			Header     string   `json:"header"`
			Selected   []string `json:"selected"`
			Outcome    string   `json:"outcome"`
		} `json:"result"`
	}
	if json.Unmarshal(msg.Question, &fact) != nil || fact.Result.Outcome != questionOutcomeAnswered {
		return "", false
	}
	var header, question string
	for _, update := range fact.Updates {
		if update.ID == fact.Result.QuestionID {
			header, question = update.Item.Header, update.Item.Question
			break
		}
	}
	if strings.TrimSpace(header) == "" {
		header = fact.Result.Header
	}
	if strings.TrimSpace(header) == "" {
		header = fact.Result.QuestionID
	}
	text := FormatQuestionDecision(header, question, fact.Result.Selected)
	return text, text != ""
}

func singleLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
