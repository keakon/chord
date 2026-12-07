package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Candidate is one independent memory extracted from a session. Multiple
// candidates are returned per run; each is validated independently. Empty
// candidate lists are a legal no-op.
type Candidate struct {
	Type         Type       `json:"type"`
	Statement    string     `json:"statement"`
	Rationale    string     `json:"rationale"`
	Application  string     `json:"application"`
	Summary      string     `json:"summary"`
	SourceRole   string     `json:"source_role"`
	Confidence   Confidence `json:"confidence"`
	Outcome      Outcome    `json:"outcome"`
	ProjectPaths []string   `json:"project_paths,omitempty"`
	Supersedes   []string   `json:"supersedes,omitempty"`
}

// SourceRole values.
const (
	SourceRoleUser      = "user"
	SourceRoleAssistant = "assistant"
)

// Per-run allowances for retirements. A session-scoped extraction only sees one
// transcript, so it may only correct a few records; a whole-index review is
// expected to consolidate harder.
const (
	MaxRetirePerSessionRun = 3
	MaxRetirePerReviewRun  = 8
)

// RetireRequest asks for an active record to leave the managed index with no
// replacement conclusion.
//
// This is the channel for correcting memory that should never have been written.
// Supersedes can only trade an old record for a new one, so a conclusion that is
// simply wrong, out of scope, or already covered by project instructions had no
// way out of the index — including anything a weaker model wrote earlier.
type RetireRequest struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// PromotionTarget names the kind of home a conclusion belongs in instead of
// memory. It is deliberately semantic rather than a path: memory runs against
// arbitrary projects, so nothing here may assume a directory convention.
type PromotionTarget string

const (
	// PromotionProjectInstructions is the project's mandatory guidance file, for
	// rules that must be enforced whenever their conditions apply.
	PromotionProjectInstructions PromotionTarget = "project_instructions"
	// PromotionProjectDocs is the project's own documentation, for material that
	// stays useful but triggers rarely and should not spend reminder budget every
	// turn.
	PromotionProjectDocs PromotionTarget = "project_docs"
)

var validPromotionTargets = map[PromotionTarget]bool{
	PromotionProjectInstructions: true,
	PromotionProjectDocs:         true,
}

// Promotion proposes moving a conclusion out of memory into a more durable and
// more authoritative home.
//
// Chord never writes those files itself. Turning assistant-reported material
// into mandatory project guidance is an authority upgrade, so the suggestion is
// appended to a pending review file and the model's draft stays a draft.
type Promotion struct {
	// SourceID is the active record this replaces, when the promotion comes from
	// reviewing existing memory rather than from a fresh conclusion.
	SourceID string          `json:"source_id,omitempty"`
	Target   PromotionTarget `json:"target"`
	// Summary is a one-line heading for the pending review file.
	Summary string `json:"summary"`
	// SuggestedLocation is a free-form hint (section name, doc path) the model
	// may infer from repository instructions. Empty is normal and fine.
	SuggestedLocation string `json:"suggested_location,omitempty"`
	DraftText         string `json:"draft_text"`
	Reason            string `json:"reason"`
	Scope             string `json:"scope"`
	RegressionRisk    string `json:"regression_risk"`
	// Evidence is attributed support from the extraction input, not runtime
	// verification: tool calls and results are absent from that input.
	Evidence string `json:"evidence"`
}

// ExtractionOutput is the parsed, validated result of one extraction run.
type ExtractionOutput struct {
	Candidates []Candidate
	Retire     []RetireRequest
	Promotions []Promotion
	// Dropped lists per-item drop reasons. A non-empty Dropped alongside a
	// usable result is expected for partially valid model output.
	Dropped []string
}

// Empty reports whether the run produced nothing to commit.
func (o *ExtractionOutput) Empty() bool {
	return o == nil || (len(o.Candidates) == 0 && len(o.Retire) == 0 && len(o.Promotions) == 0)
}

// ErrInvalidExtraction marks structured extraction output that cannot be
// parsed as a valid candidate set (bad JSON, a non-object response, an unknown
// field, an unknown enum). It is a failure, never a no-op.
var ErrInvalidExtraction = errors.New("invalid memory extraction output")

var (
	pemBlockRe      = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+ PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]+ PRIVATE KEY-----`)
	urlCredentialRe = regexp.MustCompile(`\b((?:https?|ftp|ssh)://)[^\s/@]+:[^\s/@]+@`)
	authBearerRe    = regexp.MustCompile(`(?i)\b((?:authorization|proxy-authorization)\s*:\s*Bearer\s+)[A-Za-z0-9._~+/=-]+`)
	apiKeyHeaderRe  = regexp.MustCompile(`(?i)\b((?:x-api-key|x-auth-token)\s*:\s*)[A-Za-z0-9._~+/=-]+`)
	keyAssignRe     = regexp.MustCompile(`(?i)\b((?:api[_-]?key|secret|password|passwd|token|client[_-]?secret|access[_-]?token|refresh[_-]?token|private[_-]?key|session[_-]?token)\b\s*[=:]\s*['"]?)[A-Za-z0-9._~+/=-]{8,}`)
	envHighRiskRe   = regexp.MustCompile(`(?i)\b((?:export\s+)?(?:AWS_(?:SECRET_ACCESS_KEY|SESSION_TOKEN)|AZURE_(?:OPENAI|SUBSCRIPTION)_KEY|OPENAI_API_KEY|ANTHROPIC_API_KEY|GITHUB_TOKEN|GITLAB_TOKEN|GOOGLE_API_KEY|HF_TOKEN|HUGGING_FACE_HUB_TOKEN|SLACK_TOKEN|DISCORD_TOKEN|GCP_SERVICE_ACCOUNT)\b\s*=\s*['"]?)[A-Za-z0-9._~+/=-]+`)
	// bareSecretTokenRe catches well-known bare secret token shapes (OpenAI sk-,
	// GitHub ghp_/github_pat_, GitLab glpat-, Slack xox*, AWS AKIA) that are not
	// prefixed by an assignment keyword. The two-letter prefixes require their
	// separator so ordinary identifiers (skipLockedSessions, pkg_resources) are
	// not mistaken for keys and redacted or dropped.
	bareSecretTokenRe = regexp.MustCompile(`\b(?:(?:sk|pk|rk)[-_]|gh[pousr]_|glpat-|xox[baprs]-|AKIA)[A-Za-z0-9_-]{10,}`)
	// sessionSHALikeRe catches session-local commit SHAs in durable text. A match
	// counts only when it mixes hex letters and digits (see
	// containsSessionSHALike): pure-letter words (defaced, effaced) and
	// pure-digit tokens (issue numbers, timeouts, YYYYMMDD dates) are never
	// SHAs. Matching is case-insensitive so copied uppercase short SHAs are
	// dropped too. The residual miss is an all-digit short SHA (~3.7% of
	// 7-char SHAs); the avoided false positives are far more common in practice.
	sessionSHALikeRe = regexp.MustCompile(`(?i)\b[0-9a-f]{7,40}\b`)
	// absolutePathRe catches machine-local absolute paths in durable text, on a
	// best-effort prefix list, and windowsPathRe catches drive-letter paths.
	// Both match only a path that starts a token (see pathTokenStart): a
	// relative path such as cmd/run/main.go must not read as the absolute
	// /run/main.go, and a URL such as https://example.com/x must not read as
	// the drive-like s://example.com/x. project_paths entries already reject
	// absolute paths lexically; this covers the same shapes inside free text.
	// Home-relative (~/...) references are deliberately not matched: they stay
	// valid when the project moves between machines for the same user. /dev is
	// included so per-machine device and shared-memory paths (/dev/shm,
	// /dev/tty.*) drop. The three fixed POSIX names that travel between
	// machines are stripped first by portableDevPathRe.
	absolutePathRe    = regexp.MustCompile(`/(?:Users|home|tmp|var|private|etc|opt|data|root|mnt|srv|usr|proc|sys|dev|run|System|Library|Volumes|Applications)/\S*`)
	windowsPathRe     = regexp.MustCompile(`[A-Za-z]:[\\/][^\s]*`)
	portableDevPathRe = regexp.MustCompile(`/dev/(?:null|stdin|stdout)\b`)
)

// SanitizeText redacts known high-risk secret shapes from text. It is the
// pre-model and pre-write cleanup layer. Each replacement keeps the matched
// prefix (scheme, header name, or assignment) and redacts only the credential
// so the surrounding text stays readable and greppable.
func SanitizeText(text string) string {
	out := pemBlockRe.ReplaceAllString(text, "[REDACTED PEM PRIVATE KEY]")
	out = urlCredentialRe.ReplaceAllString(out, "$1[REDACTED]@")
	out = authBearerRe.ReplaceAllString(out, "$1[REDACTED]")
	out = apiKeyHeaderRe.ReplaceAllString(out, "$1[REDACTED]")
	out = keyAssignRe.ReplaceAllString(out, "$1[REDACTED]")
	out = envHighRiskRe.ReplaceAllString(out, "$1[REDACTED]")
	out = bareSecretTokenRe.ReplaceAllString(out, "[REDACTED]")
	return out
}

// HighRisk reports whether text still carries a high-risk secret shape after
// sanitization. Messages/candidates that still match are dropped entirely.
func HighRisk(text string) bool {
	return pemBlockRe.MatchString(text) ||
		urlCredentialRe.MatchString(text) ||
		envHighRiskRe.MatchString(text) ||
		keyAssignRe.MatchString(text) ||
		bareSecretTokenRe.MatchString(text)
}

// extractionEnvelope is the wire shape of a structured extraction response.
// Every list is optional: a model with nothing for a list leaves it out, so a
// subset envelope (an empty object included) still means "nothing to record"
// rather than a response that went off the rails.
type extractionEnvelope struct {
	Candidates []Candidate     `json:"candidates"`
	Retire     []RetireRequest `json:"retire,omitempty"`
	Promotions []Promotion     `json:"promotions,omitempty"`
}

// extractionEnvelopeKeys is the envelope's complete key vocabulary. A response
// carrying a top-level key outside it is some other JSON object, not an
// extraction result that happened to find nothing to record.
var extractionEnvelopeKeys = map[string]bool{
	"candidates": true,
	"retire":     true,
	"promotions": true,
}

// ParseExtractionOutput parses and validates a structured extraction response.
// maxRetire bounds removals for this run (see MaxRetirePerSessionRun /
// MaxRetirePerReviewRun): retire requests and promotions carrying a source_id
// share the same allowance, so wrapping retirements as promotions cannot
// multiply it.
//
//   - A list that is absent or empty means the model had nothing for it, so a
//     subset envelope (an empty object included) is a legal no-op.
//   - malformed JSON, a response that is not a JSON object, an unknown top-level
//     key, or an unknown enum value is a failure (ErrInvalidExtraction), never a
//     no-op: reading some unrelated object as "nothing to record" would advance
//     the checkpoint and skip the session without a trace.
//   - per-item validation (lengths, paths, cognitive state consistency, secrets)
//     drops only the offending item; the survivors are still returned with their
//     drop reasons so callers can commit the rest.
//
// Retirement targets are only checked for shape here. Whether an ID is still
// active, and whether it is allowed to be retired at all, needs the active
// snapshot and is enforced at commit time.
func ParseExtractionOutput(data []byte, maxRetire int) (*ExtractionOutput, error) {
	// The response has to be this envelope, so a document that is not a JSON
	// object, or an object carrying a key outside the envelope, is a failure
	// rather than a no-op. Lists are the exception: a model with nothing for a
	// list omits it, which is why the key check must not require them.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidExtraction, err)
	}
	if keys == nil {
		return nil, fmt.Errorf("%w: response is not a JSON object", ErrInvalidExtraction)
	}
	for key := range keys {
		if !extractionEnvelopeKeys[key] {
			return nil, fmt.Errorf("%w: unknown field %q", ErrInvalidExtraction, key)
		}
	}
	var env extractionEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidExtraction, err)
	}
	out := &ExtractionOutput{}
	for i, c := range env.Candidates {
		// Schema-level problems (unknown enum, role mismatch) invalidate the
		// whole output; content-level problems drop only the offending
		// candidate so the survivors can still be committed.
		if err := validateCandidateStructural(c); err != nil {
			return nil, fmt.Errorf("%w: candidate %d: %v", ErrInvalidExtraction, i, err)
		}
		if err := validateCandidateDroppable(c); err != nil {
			out.Dropped = append(out.Dropped, fmt.Sprintf("candidate %d dropped: %v", i, err))
			continue
		}
		// Second-layer secret cleaning: a candidate whose raw text still carries
		// a high-risk secret shape is dropped entirely (a sanitized quote still
		// leaks that a secret exists and where); survivors are re-sanitized
		// before anything is written to disk.
		if HighRisk(c.Statement) || HighRisk(c.Rationale) || HighRisk(c.Application) || HighRisk(c.Summary) || HighRisk(strings.Join(c.ProjectPaths, " ")) {
			out.Dropped = append(out.Dropped, fmt.Sprintf("candidate %d dropped: high-risk secret pattern", i))
			continue
		}
		c.Statement = SanitizeText(c.Statement)
		c.Rationale = SanitizeText(c.Rationale)
		c.Application = SanitizeText(c.Application)
		c.Summary = SanitizeText(c.Summary)
		out.Candidates = append(out.Candidates, c)
	}
	seenRetire := make(map[string]bool, len(env.Retire))
	for i, r := range env.Retire {
		// A retirement is a removal, so an unusable one is always dropped rather
		// than failing the batch: refusing the whole run would also discard the
		// valid additions, and the retry would hit the same bad item.
		if err := validateRetireDroppable(r, seenRetire); err != nil {
			out.Dropped = append(out.Dropped, fmt.Sprintf("retire %d dropped: %v", i, err))
			continue
		}
		if len(out.Retire) >= maxRetire {
			out.Dropped = append(out.Dropped, fmt.Sprintf("retire %d dropped: over per-run limit (%d)", i, maxRetire))
			continue
		}
		seenRetire[r.ID] = true
		r.Reason = SanitizeText(r.Reason)
		out.Retire = append(out.Retire, r)
	}
	sourceRemovals := 0
	for i, p := range env.Promotions {
		if !validPromotionTargets[p.Target] {
			return nil, fmt.Errorf("%w: promotion %d: unknown target %q", ErrInvalidExtraction, i, p.Target)
		}
		if err := validatePromotionDroppable(p); err != nil {
			out.Dropped = append(out.Dropped, fmt.Sprintf("promotion %d dropped: %v", i, err))
			continue
		}
		// A promotion that unindexes its active source is a removal like any
		// retire and shares the same per-run allowance: otherwise wrapping
		// retirements as promotions would multiply the removal budget. Whether
		// a specific source may leave at all (still active, not user-stated)
		// needs the active snapshot and is enforced at commit time.
		if p.SourceID != "" && len(out.Retire)+sourceRemovals >= maxRetire {
			out.Dropped = append(out.Dropped, fmt.Sprintf("promotion %d dropped: source removal over per-run retire limit (%d)", i, maxRetire))
			continue
		}
		if len(out.Promotions) >= maxPromotionsPerRun {
			out.Dropped = append(out.Dropped, fmt.Sprintf("promotion %d dropped: over per-run limit (%d)", i, maxPromotionsPerRun))
			continue
		}
		if HighRisk(p.DraftText) || HighRisk(p.Reason) || HighRisk(p.SuggestedLocation) || HighRisk(p.Summary) ||
			HighRisk(p.Scope) || HighRisk(p.RegressionRisk) || HighRisk(p.Evidence) {
			out.Dropped = append(out.Dropped, fmt.Sprintf("promotion %d dropped: high-risk secret pattern", i))
			continue
		}
		p.DraftText = SanitizeText(p.DraftText)
		p.Reason = SanitizeText(p.Reason)
		p.SuggestedLocation = SanitizeText(p.SuggestedLocation)
		p.Summary = SanitizeText(p.Summary)
		p.Scope = SanitizeText(p.Scope)
		p.RegressionRisk = SanitizeText(p.RegressionRisk)
		p.Evidence = SanitizeText(p.Evidence)
		if p.SourceID != "" {
			sourceRemovals++
		}
		out.Promotions = append(out.Promotions, p)
	}
	return out, nil
}

// validateRetireDroppable checks a retirement request's shape. Activity and
// eligibility of the target need the active snapshot and are checked at commit.
func validateRetireDroppable(r RetireRequest, seen map[string]bool) error {
	if !ValidateRecordID(r.ID) {
		return fmt.Errorf("invalid record id %q", r.ID)
	}
	if seen[r.ID] {
		return fmt.Errorf("duplicate retire target %q", r.ID)
	}
	if strings.TrimSpace(r.Reason) == "" {
		return errors.New("empty reason")
	}
	if len(r.Reason) > maxRetireReasonLen {
		return fmt.Errorf("reason too long (%d > %d)", len(r.Reason), maxRetireReasonLen)
	}
	if !summaryUsable(r.Reason) {
		return errors.New("reason must be a single line without managed markers")
	}
	return nil
}

// validatePromotionDroppable checks a promotion suggestion's content bounds.
func validatePromotionDroppable(p Promotion) error {
	if p.SourceID != "" && !ValidateRecordID(p.SourceID) {
		return fmt.Errorf("invalid source id %q", p.SourceID)
	}
	if strings.TrimSpace(p.Summary) == "" {
		return errors.New("empty summary")
	}
	if len(p.Summary) > maxSummaryLen {
		return fmt.Errorf("summary too long (%d > %d)", len(p.Summary), maxSummaryLen)
	}
	if !summaryUsable(p.Summary) {
		return errors.New("summary must be a single line without managed markers")
	}
	if strings.TrimSpace(p.Reason) == "" {
		return errors.New("empty reason")
	}
	if len(p.Reason) > maxRetireReasonLen {
		return fmt.Errorf("reason too long (%d > %d)", len(p.Reason), maxRetireReasonLen)
	}
	if len(p.SuggestedLocation) > maxSummaryLen {
		return fmt.Errorf("suggested_location too long (%d > %d)", len(p.SuggestedLocation), maxSummaryLen)
	}
	if !summaryUsable(p.SuggestedLocation) {
		return errors.New("suggested_location must be a single line without managed markers")
	}
	for _, field := range []struct {
		name string
		text string
	}{
		{"draft_text", p.DraftText},
		{"scope", p.Scope},
		{"regression_risk", p.RegressionRisk},
		{"evidence", p.Evidence},
	} {
		if strings.TrimSpace(field.text) == "" {
			return fmt.Errorf("empty %s", field.name)
		}
		if len(field.text) > maxPromotionTextLen {
			return fmt.Errorf("%s too long (%d > %d)", field.name, len(field.text), maxPromotionTextLen)
		}
		if strings.ContainsRune(field.text, '\r') {
			return fmt.Errorf("%s must not contain carriage returns", field.name)
		}
		if strings.Contains(field.text, managedStartMarker) || strings.Contains(field.text, managedEndMarker) {
			return fmt.Errorf("%s must not contain managed markers", field.name)
		}
	}
	return nil
}

// summaryUsable reports whether a summary is safe to embed as a single managed
// index line: no line breaks and no managed markers that could close or nest
// the Chord-managed section.
func summaryUsable(s string) bool {
	return !strings.ContainsAny(s, "\r\n") &&
		!strings.Contains(s, managedStartMarker) &&
		!strings.Contains(s, managedEndMarker)
}

// pathUsable reports whether a project path is safe to embed in a record's
// Markdown backtick list: no line breaks, control characters, or backticks.
func pathUsable(p string) bool {
	for _, r := range p {
		if r == '`' || r == '\r' || r == '\n' || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// validateCandidateStructural applies the schema-level checks shared by the
// whole extraction run. A violation is a run-level failure (unknown enums,
// source role mismatches) never a per-candidate drop.
func validateCandidateStructural(c Candidate) error {
	if !validTypes[c.Type] {
		return fmt.Errorf("unknown type %q", c.Type)
	}
	if !validConfidences[c.Confidence] {
		return fmt.Errorf("unknown confidence %q", c.Confidence)
	}
	if !validOutcomes[c.Outcome] {
		return fmt.Errorf("unknown outcome %q", c.Outcome)
	}
	if c.SourceRole != SourceRoleUser && c.SourceRole != SourceRoleAssistant {
		return fmt.Errorf("unknown source_role %q", c.SourceRole)
	}
	if c.Confidence == ConfidenceUserStated && c.SourceRole != SourceRoleUser {
		return fmt.Errorf("confidence user_stated requires source_role user")
	}
	return nil
}

// validateCandidateDroppable applies the per-candidate content checks: field
// presence and length bounds, path/ID shape, session-local identifiers that
// must never become durable text, and characters that would break the managed
// index or record Markdown. A violation drops only the offending candidate;
// the surviving candidates are still committed.
func validateCandidateDroppable(c Candidate) error {
	if strings.TrimSpace(c.Statement) == "" {
		return errors.New("empty statement")
	}
	if len(c.Statement) > maxStatementLen {
		return fmt.Errorf("statement too long (%d > %d)", len(c.Statement), maxStatementLen)
	}
	if strings.TrimSpace(c.Rationale) == "" {
		return errors.New("empty rationale")
	}
	if len(c.Rationale) > maxRationaleLen {
		return fmt.Errorf("rationale too long (%d > %d)", len(c.Rationale), maxRationaleLen)
	}
	if strings.TrimSpace(c.Application) == "" {
		return errors.New("empty application")
	}
	if len(c.Application) > maxApplicationLen {
		return fmt.Errorf("application too long (%d > %d)", len(c.Application), maxApplicationLen)
	}
	if strings.TrimSpace(c.Summary) == "" {
		return errors.New("empty summary")
	}
	if len(c.Summary) > maxSummaryLen {
		return fmt.Errorf("summary too long (%d > %d)", len(c.Summary), maxSummaryLen)
	}
	if !summaryUsable(c.Summary) {
		return errors.New("summary must be a single line without managed markers")
	}
	if len(c.ProjectPaths) > maxProjectPaths {
		return fmt.Errorf("too many project paths (%d > %d)", len(c.ProjectPaths), maxProjectPaths)
	}
	// A pitfall claims something about this codebase, so it must be able to point
	// at the code it is about. Without a path it is generic advice or a note about
	// the assistant's own output, which belongs in project instructions rather
	// than in per-turn memory. Other types legitimately have no path: an
	// environment fact or a stated preference need not map to a file.
	if c.Type == TypePitfall && len(c.ProjectPaths) == 0 {
		return errors.New("pitfall without project paths")
	}
	if len(c.Supersedes) > maxSupersedes {
		return fmt.Errorf("too many supersedes (%d > %d)", len(c.Supersedes), maxSupersedes)
	}
	for _, p := range c.ProjectPaths {
		if err := validateProjectPathString(p); err != nil {
			return err
		}
		if !pathUsable(p) {
			return fmt.Errorf("project path %q contains forbidden characters", p)
		}
	}
	for _, s := range c.Supersedes {
		if !ValidateRecordID(s) {
			return fmt.Errorf("invalid supersedes record id %q", s)
		}
	}
	// Session-local identifiers are prompt-discouraged and partly
	// machine-checkable, so the checkable shapes are dropped deterministically:
	// a commit SHA or machine-absolute path in durable text would either go
	// stale or leak a local layout into every later session. Temporary pins and
	// one-off flaky-test noise have no stable machine-checkable shape (version
	// strings and the word "flaky" also appear in legitimate durable text), so
	// they stay at the prompt level only.
	for _, field := range []struct {
		name  string
		value string
	}{
		{"statement", c.Statement},
		{"rationale", c.Rationale},
		{"application", c.Application},
		{"summary", c.Summary},
	} {
		if containsSessionSHALike(field.value) {
			return fmt.Errorf("%s contains a session-local commit SHA", field.name)
		}
		if containsMachineAbsolutePath(field.value) {
			return fmt.Errorf("%s contains a machine-absolute path", field.name)
		}
	}
	return nil
}

// containsMachineAbsolutePath reports a host-local absolute path in durable
// text. /dev/null, /dev/stdin and /dev/stdout are stripped first because they
// are fixed POSIX names that travel between machines; remaining /dev paths
// still match the path patterns.
func containsMachineAbsolutePath(text string) bool {
	text = portableDevPathRe.ReplaceAllString(text, "")
	for _, loc := range absolutePathRe.FindAllStringIndex(text, -1) {
		if pathTokenStart(text, loc[0]) {
			return true
		}
	}
	for _, loc := range windowsPathRe.FindAllStringIndex(text, -1) {
		if pathTokenStart(text, loc[0]) {
			return true
		}
	}
	return false
}

// pathTokenStart reports whether offset begins a path token rather than
// continuing a relative path, an identifier, or a URL. A token starts at the
// beginning of the text or after a character that cannot be part of a path:
// cmd/run/main.go must not read as the absolute /run/main.go, and
// https://example.com/x must not read as the drive-like s://example.com/x.
func pathTokenStart(text string, offset int) bool {
	if offset == 0 {
		return true
	}
	c := text[offset-1]
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return false
	case c == '_' || c == '-' || c == '.' || c == '+' || c == '/' || c == '\\':
		return false
	}
	return true
}

// containsSessionSHALike reports whether text carries a hex token shaped like a
// session commit SHA: at least 7 hex chars mixing a-f letters and digits.
// Pure-letter matches are ordinary English words (defaced, effaced) and
// pure-digit matches are issue numbers, counts, timeouts, or dates, so neither
// trips the check.
//
// A hex run glued to a longer identifier by '-' or '_' is not a bare commit
// SHA: UUID segments ("550e8400-e29b-41d4-...") and this store's own
// "<slug>--<hash>" record ids are durable references a later session still
// resolves, so a candidate that cites one must not be dropped — otherwise a
// record could never point at the record it supersedes.
func containsSessionSHALike(text string) bool {
	for _, loc := range sessionSHALikeRe.FindAllStringIndex(text, -1) {
		start, end := loc[0], loc[1]
		if hexRunJoinedToIdentifier(text, start, end) {
			continue
		}
		m := text[start:end]
		// The regex is case-insensitive, so the hex-letter half must accept
		// uppercase matches too.
		if strings.ContainsAny(m, "abcdefABCDEF") && strings.ContainsAny(m, "0123456789") {
			return true
		}
	}
	return false
}

// hexRunJoinedToIdentifier reports whether the hex run at [start,end) is one
// segment of a longer identifier: a '-' or '_' directly before or after it
// means the run belongs to a UUID or a record id, not to a bare SHA. Sentence
// punctuation is deliberately not a joiner, so "use e127cde6." still drops.
func hexRunJoinedToIdentifier(text string, start, end int) bool {
	if start > 0 && isIdentifierJoinByte(text[start-1]) {
		return true
	}
	return end < len(text) && isIdentifierJoinByte(text[end])
}

func isIdentifierJoinByte(c byte) bool { return c == '-' || c == '_' }
