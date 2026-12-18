package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/keakon/chord/internal/pathutil"
)

func claimEvidenceText(claims map[string][]string) string {
	var parts []string
	for claim, refs := range claims {
		parts = append(parts, claim+"\n"+strings.Join(refs, ","))
	}
	slices.Sort(parts)
	return strings.Join(parts, "\n")
}

func claimKindsText(kinds map[string]string) string {
	parts := make([]string, 0, len(kinds))
	for claim, kind := range kinds {
		parts = append(parts, claim+"\n"+kind)
	}
	slices.Sort(parts)
	return strings.Join(parts, "\n")
}

// Claim-kind, checkpoint-kind and stage-status vocabulary of compact_context.
// These exported constants are the single definition of the enum values the
// tool schema declares and the MainAgent runtime enforces. The tool package
// cannot import the agent package, so the agent mirrors these values by
// referencing the exported constants instead of repeating the literals.
const (
	CompactContextClaimObserved = "observed"
	CompactContextClaimDerived  = "derived"
	CompactContextClaimAssumed  = "assumed"
	CompactContextClaimProposed = "proposed"

	CompactContextCheckpointKindProvisional = "provisional"
	CompactContextCheckpointKindCommitted   = "committed"

	CompactContextStageActive     = "active"
	CompactContextStageCandidate  = "candidate"
	CompactContextStageCompleted  = "completed"
	CompactContextStageBlocked    = "blocked"
	CompactContextStageSuperseded = "superseded"
)

var (
	compactContextClaimKinds      = []string{CompactContextClaimObserved, CompactContextClaimDerived, CompactContextClaimAssumed, CompactContextClaimProposed}
	compactContextCheckpointKinds = []string{CompactContextCheckpointKindProvisional, CompactContextCheckpointKindCommitted}
	compactContextStageStatuses   = []string{CompactContextStageActive, CompactContextStageCandidate, CompactContextStageCompleted, CompactContextStageBlocked, CompactContextStageSuperseded}
)

// CompactContextArgs is the structured continuation state the model submits
// when requesting a model-driven context checkpoint. Every field is
// model-authored; runtime facts (current user request, todos, subagents,
// anchors, history map) are captured separately at checkpoint build time.
type CompactContextArgs struct {
	ActiveObjective    string              `json:"active_objective"`
	Completed          []string            `json:"completed"`
	Decisions          []string            `json:"decisions"`
	Constraints        []string            `json:"constraints,omitempty"`
	OpenIssues         []string            `json:"open_issues"`
	OpenIssuesComplete bool                `json:"open_issues_complete"`
	RetiredItems       []string            `json:"retired_items"`
	NextStep           string              `json:"next_step"`
	StateFiles         []string            `json:"state_files"`
	PlannedStateFiles  []string            `json:"planned_state_files"`
	EvidenceRefs       []string            `json:"evidence_refs"`
	ClaimEvidence      map[string][]string `json:"claim_evidence"`
	ClaimKinds         map[string]string   `json:"claim_kinds"`
	StageID            string              `json:"stage_id"`
	StageStatus        string              `json:"stage_status"`
	CheckpointKind     string              `json:"checkpoint_kind"`
}

// TokenEstimator estimates the input-token cost of a string. Defaults to a
// conservative bytes/3 heuristic; the MainAgent runtime overrides it with the
// usage-calibrated estimator so the continuation-state budget uses the same
// accounting convention as other context-pressure decisions.
type TokenEstimator func(text string) int

// The continuation state has no per-field or per-item character caps: a
// dense single item (e.g. one bullet carrying several commit summaries) can
// legitimately exceed a few hundred characters, and rejecting it forces the
// model to rewrite an otherwise valid state on the compaction barrier's
// critical path — a full round trip that costs far more than the few extra
// tokens the item adds. The aggregated estimated-token budget
// (ContinuationStateMaxTokens) is the only length constraint, so the schema
// in Parameters() must stay in sync by declaring no maxLength values.

// CompactContextValidator validates CompactContext tool arguments without
// touching the filesystem or the permission system: state_files resolution is
// pure lexical work (tilde expansion via the environment, Clean/Join/Rel
// against the project root), so this tool can never act as a read-permission
// bypass, an existence probe, or a symlink-resolution oracle.
type CompactContextValidator struct {
	// WorkerSurface renders the worker variant used by SubAgents: a reduced
	// schema and a task-scoped description for workers that have no evidence
	// pack, no cross-generation carry, no todo snapshot and no planning-mode
	// state files. The worker tool takes strict arguments, so the pipeline
	// rejects any field the worker schema does not declare before execution
	// instead of silently dropping it.
	WorkerSurface bool
	// ContinuationStateMaxTokens caps the estimated token cost of all text
	// fields combined; zero means no cap. It is the only size limit on the
	// state — there are no per-field or per-item caps — and it is budgeted
	// independently of the evidence tier, so a long single field is fine as
	// long as the whole state fits.
	ContinuationStateMaxTokens int
	// EstimateTokens converts text to an estimated token count; nil falls
	// back to len(text)/3.
	EstimateTokens TokenEstimator
	// WorkDir returns the absolute working directory that state_files
	// spellings resolve against — the same base the file tools use. nil or an
	// empty result keeps the strict subset: only plain workspace-relative
	// entries are accepted. With a root, absolute and "~"/"./"/"../"-prefixed
	// spellings are accepted when they lexically resolve inside it and are
	// normalized to workspace-relative form before storage.
	WorkDir func() string
	// TodoWriteVisible reports whether todo_write is part of the same
	// live, model-appropriate tool surface the MainAgent builds for prompts
	// (registered and not denied). When true, Description() adds guidance to
	// sync the todo list with todo_write before requesting a checkpoint:
	// the deterministic checkpoint snapshots runtime todos verbatim, and a
	// list that has drifted behind actual progress misleads the
	// continuation after the reset. It is baked at registration time rather
	// than queried live so the tool description stays stable within a
	// session — the description participates in the tool-surface hash and
	// frozen prompt prefix, so a live value would churn both.
	TodoWriteVisible bool
}

func (v CompactContextValidator) estimateTokens(text string) int {
	if v.EstimateTokens != nil {
		return v.EstimateTokens(text)
	}
	return len(text) / 3
}

// ParseCompactContextArgs trims all strings, rejects empty required fields,
// empty list items and arrays over their declared limits, validates
// state-file constraints lexically, and rejects state whose combined
// estimated token cost exceeds the configured budget. It never stats, reads,
// or resolves symlinks. The generic schema validator only enforces types and
// minItems, so the model-facing limits live here; both Execute and the
// MainAgent runtime barrier run this same parser.
func (v CompactContextValidator) ParseCompactContextArgs(raw json.RawMessage) (CompactContextArgs, error) {
	var args CompactContextArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return CompactContextArgs{}, fmt.Errorf("invalid arguments: %w", err)
	}
	args.ActiveObjective = strings.TrimSpace(args.ActiveObjective)
	args.NextStep = strings.TrimSpace(args.NextStep)
	args.StageID = strings.TrimSpace(args.StageID)
	args.StageStatus = strings.TrimSpace(args.StageStatus)
	args.CheckpointKind = strings.TrimSpace(args.CheckpointKind)
	if args.ActiveObjective == "" {
		return CompactContextArgs{}, fmt.Errorf("missing required argument: active_objective")
	}
	if args.NextStep == "" {
		return CompactContextArgs{}, fmt.Errorf("missing required argument: next_step")
	}
	if args.StageStatus != "" && !slices.Contains(compactContextStageStatuses, args.StageStatus) {
		return CompactContextArgs{}, fmt.Errorf("invalid stage_status %q", args.StageStatus)
	}
	if args.CheckpointKind != "" && !slices.Contains(compactContextCheckpointKinds, args.CheckpointKind) {
		return CompactContextArgs{}, fmt.Errorf("invalid checkpoint_kind %q", args.CheckpointKind)
	}
	var err error
	if args.Completed, err = validateCompactContextList(args.Completed, 12, "completed"); err != nil {
		return CompactContextArgs{}, err
	}
	if args.Decisions, err = validateCompactContextList(args.Decisions, 8, "decisions"); err != nil {
		return CompactContextArgs{}, err
	}
	if args.Constraints, err = validateCompactContextList(args.Constraints, MaxCompactContextConstraints, "constraints"); err != nil {
		return CompactContextArgs{}, err
	}
	if args.OpenIssues, err = validateCompactContextList(args.OpenIssues, MaxCompactContextOpenIssues, "open_issues"); err != nil {
		return CompactContextArgs{}, err
	}
	if args.RetiredItems, err = validateCompactContextList(args.RetiredItems, 40, "retired_items"); err != nil {
		return CompactContextArgs{}, err
	}
	stateFiles, err := validateStateFiles(args.StateFiles, 16, v.currentWorkDir())
	if err != nil {
		return CompactContextArgs{}, err
	}
	args.StateFiles = stateFiles
	plannedStateFiles, err := validateStateFiles(args.PlannedStateFiles, 16, v.currentWorkDir())
	if err != nil {
		return CompactContextArgs{}, fmt.Errorf("validate planned_state_files: %w", err)
	}
	args.PlannedStateFiles = plannedStateFiles
	args.PlannedStateFiles = removeRegisteredStateFiles(args.PlannedStateFiles, args.StateFiles)
	if args.EvidenceRefs, err = validateCompactContextEvidenceRefs(args.EvidenceRefs, 24, "evidence_refs", ""); err != nil {
		return CompactContextArgs{}, err
	}
	// Claim keys are natural-language assertions, not indices into
	// completed/decisions: the model may paraphrase an entry instead of
	// copying it verbatim, and downstream render/carry treat claim text as a
	// standalone key. Evidence-ID validity is still enforced in the
	// MainAgent runtime, so anchoring claim text to completed/decisions only
	// added critical-path friction (verbatim-copy failures) without a
	// functional payoff.
	claimEvidence, err := normalizeCompactContextClaims(args.ClaimEvidence, "claim_evidence")
	if err != nil {
		return CompactContextArgs{}, err
	}
	args.ClaimEvidence = claimEvidence
	for claim, refs := range claimEvidence {
		normalized, err := validateCompactContextEvidenceRefs(refs, 8, "claim_evidence", claim)
		if err != nil {
			return CompactContextArgs{}, err
		}
		claimEvidence[claim] = normalized
	}
	claimKinds, err := normalizeCompactContextClaims(args.ClaimKinds, "claim_kinds")
	if err != nil {
		return CompactContextArgs{}, err
	}
	args.ClaimKinds = claimKinds
	for claim, kind := range claimKinds {
		if !slices.Contains(compactContextClaimKinds, kind) {
			return CompactContextArgs{}, fmt.Errorf("invalid claim_kinds value %q for %q", kind, claim)
		}
	}
	refs := slices.Clone(args.EvidenceRefs)
	claimKeys := make([]string, 0, len(claimEvidence))
	for claim := range claimEvidence {
		claimKeys = append(claimKeys, claim)
	}
	slices.Sort(claimKeys)
	for _, claim := range claimKeys {
		for _, ref := range claimEvidence[claim] {
			if !slices.Contains(refs, ref) {
				refs = append(refs, ref)
			}
		}
	}
	if args.EvidenceRefs, err = validateCompactContextList(refs, 24, "evidence_refs"); err != nil {
		return CompactContextArgs{}, err
	}

	if err := v.ValidateContinuationStateBudget(args); err != nil {
		return CompactContextArgs{}, err
	}
	return args, nil
}

// ValidateContinuationStateBudget checks the combined text cost of normalized
// continuation arguments. The MainAgent also uses it after resolving source
// selectors, so complete instructions are budgeted before a checkpoint arms.
func (v CompactContextValidator) ValidateContinuationStateBudget(args CompactContextArgs) error {
	// The continuation-state budget uses the same usage-calibrated token
	// accounting as other context-pressure decisions. state_files paths are
	// model-authored text too and count against the budget, so a checkpoint's
	// self-description cannot crowd out an entire evidence tier.
	fields := []struct {
		name string
		text string
	}{
		{"active_objective", args.ActiveObjective},
		{"next_step", args.NextStep},
		{"completed", strings.Join(args.Completed, "\n")},
		{"decisions", strings.Join(args.Decisions, "\n")},
		{"constraints", strings.Join(args.Constraints, "\n")},
		{"open_issues", strings.Join(args.OpenIssues, "\n")},
		{"retired_items", strings.Join(args.RetiredItems, "\n")},
		{"state_files", strings.Join(args.StateFiles, "\n")},
		{"planned_state_files", strings.Join(args.PlannedStateFiles, "\n")},
		{"evidence_refs", strings.Join(args.EvidenceRefs, "\n")},
		{"stage_id", args.StageID},
		{"stage_status", args.StageStatus},
		{"checkpoint_kind", args.CheckpointKind},
		{"claim_evidence", claimEvidenceText(args.ClaimEvidence)},
		{"claim_kinds", claimKindsText(args.ClaimKinds)},
	}
	texts := make([]string, len(fields))
	for i, f := range fields {
		texts[i] = f.text
	}
	aggregated := strings.Join(texts, "\n")
	cost := v.estimateTokens(aggregated)
	if limit := v.ContinuationStateMaxTokens; limit > 0 && cost > limit {
		// Name the heaviest fields. With no per-field cap left, one dense
		// field can consume the whole budget on its own, and a rejection that
		// only lists every field name makes the model shorten the state
		// blindly — usually trimming the fields that were never the problem.
		type fieldCost struct {
			name string
			cost int
		}
		costs := make([]fieldCost, 0, len(fields))
		for _, f := range fields {
			if f.text == "" {
				continue
			}
			costs = append(costs, fieldCost{name: f.name, cost: v.estimateTokens(f.text)})
		}
		// Descending by cost, ties by field order, so the message is stable.
		slices.SortStableFunc(costs, func(a, b fieldCost) int { return cmp.Compare(b.cost, a.cost) })
		largest := ""
		if len(costs) > 0 {
			parts := make([]string, 0, 2)
			for _, c := range costs[:min(2, len(costs))] {
				parts = append(parts, fmt.Sprintf("%s≈%d", c.name, c.cost))
			}
			largest = fmt.Sprintf("; largest: %s", strings.Join(parts, ", "))
		}
		// Name exactly the fields that carry cost (stage_id/stage_status/
		// checkpoint_kind are budgeted like every other field), so the model
		// shortens what the budget actually counted; empty fields are omitted
		// because there is nothing to shorten in them.
		shorten := make([]string, 0, len(costs))
		for _, c := range costs {
			shorten = append(shorten, c.name)
		}
		// Two compliant ways out of the overflow are named: shortening the
		// inline text, and externalizing the detail to a workspace file the
		// checkpoint references. Without the second option the only route the
		// model can see is a shorter retry, which silently drops the facts the
		// checkpoint existed to preserve.
		//
		// The second route is stated in the order it has to be walked, because
		// state_files references existing files and this call cannot create
		// one: a model told only "list it in state_files" would retry with a
		// path that does not exist yet. Naming the order also keeps this text
		// consistent with the description's ban on inventing files just to
		// fill the field.
		return fmt.Errorf("continuation state exceeds the token budget (estimated_cost=%d, budget=%d)%s; shorten %s and retry, or externalize the detail instead of deleting it: write it to a file inside the workspace you would keep anyway, then retry with that path in state_files (the file must exist before the checkpoint is submitted)", cost, limit, largest, strings.Join(shorten, "/"))
	}
	return nil
}

// compactContextAgentGateDecisions tells the model that its own gates are
// working memory it may retire, not user instructions the checkpoint must
// keep enforcing; the decisions and retired_items descriptions share it.
const compactContextAgentGateDecisions = "Gates you introduced yourself (authorization scope, run-once limits, resource thresholds) are decisions, not user constraints."

// MaxCompactContextOpenIssues caps open_issues in the schema, the parser and
// the carried checkpoint state.
const MaxCompactContextOpenIssues = 12

// MaxCompactContextConstraints matches the durable session-anchor capacity.
const MaxCompactContextConstraints = 12

// compactContextWorkerRemovedProperties are the schema properties the worker
// surface does not declare. They mirror the removed fields of
// CompactContextArgs: a worker has no evidence pack (evidence_refs,
// claim_evidence, claim_kinds), no cross-generation carry (retired_items,
// open_issues_complete, checkpoint_kind, stage_id, stage_status), no
// planning-mode state (planned_state_files) and no session anchors the
// owner-level constraints field feeds (constraints). Parameters() deletes
// exactly these keys from the worker schema; the worker tool's strict
// arguments then reject any of them a model still sends.
var compactContextWorkerRemovedProperties = []string{
	"open_issues_complete",
	"retired_items",
	"planned_state_files",
	"evidence_refs",
	"claim_evidence",
	"claim_kinds",
	"stage_id",
	"stage_status",
	"checkpoint_kind",
	"constraints",
}

func removeRegisteredStateFiles(planned, registered []string) []string {
	if len(planned) == 0 || len(registered) == 0 {
		return planned
	}
	seen := make(map[string]struct{}, len(registered))
	for _, path := range registered {
		seen[path] = struct{}{}
	}
	kept := planned[:0]
	for _, path := range planned {
		if _, exists := seen[path]; !exists {
			kept = append(kept, path)
		}
	}
	return kept
}

// maxCompactContextClaims caps how many claims claim_evidence and claim_kinds
// may carry. It is the same limit the schema in Parameters() declares as
// maxProperties for both objects.
const maxCompactContextClaims = 20

// normalizeCompactContextClaims trims every claim key, rejects empty keys,
// caps the claim count at maxCompactContextClaims, and returns a new map.
// claim_evidence and claim_kinds join on exact claim keys downstream (an
// observed claim_kinds entry must line up with the claim_evidence entry that
// carries its evidence), so both maps must go through the same
// normalization: a whitespace-padded key surviving in one map but not the
// other would otherwise surface as a false "observed claim has no evidence"
// rejection, or split one claim across two entries.
func normalizeCompactContextClaims[V any](claims map[string]V, name string) (map[string]V, error) {
	normalized := make(map[string]V, len(claims))
	for claim, value := range claims {
		claim = strings.TrimSpace(claim)
		if claim == "" {
			return nil, fmt.Errorf("%s contains an empty claim", name)
		}
		normalized[claim] = value
	}
	if len(normalized) > maxCompactContextClaims {
		return nil, fmt.Errorf("%s contains %d claims, exceeding the maximum of %d", name, len(normalized), maxCompactContextClaims)
	}
	return normalized, nil
}

// EvidenceIDShape is the only evidence-reference spelling the runtime
// resolves: every ID is minted as "ev-" plus the first six bytes of a SHA-256
// digest in lowercase hex, and both resolution sources — the live evidence
// tracker and the Evidence ID lines rendered by checkpoint packs — carry
// exactly that form. It is exported so a scanner of already-rendered
// checkpoint text recognizes the same spelling a submitted list is validated
// against instead of re-deriving it.
var EvidenceIDShape = regexp.MustCompile(`^ev-[0-9a-f]{12}$`)

// validateCompactContextEvidenceRefs applies the list contract plus the
// evidence-ID shape to one reference list. field is the argument the list came
// from and claim, when non-empty, is the claim_evidence key, so a rejection
// names the entry the model has to edit: the runtime validates the merged
// evidence_refs union, where a value authored under a claim is indistinguishable
// from a top-level one. Values that can never resolve (a claim kind, a path, a
// paraphrase) are rejected here instead of coming back as an unknown-ID
// rejection against the wrong field.
func validateCompactContextEvidenceRefs(refs []string, maxItems int, field, claim string) ([]string, error) {
	out, err := validateCompactContextList(refs, maxItems, field)
	if err != nil {
		return nil, err
	}
	where := "argument " + field
	if claim != "" {
		where = fmt.Sprintf("%s for claim %q", field, claim)
	}
	for _, ref := range out {
		if EvidenceIDShape.MatchString(ref) {
			continue
		}
		return nil, fmt.Errorf("%s: %q is not an evidence ID (an ID is ev- followed by 12 lowercase hex characters, copied from an Evidence ID line visible in this conversation); cite such an ID or omit the entry", where, ref)
	}
	return out, nil
}

// validateCompactContextList trims every item, rejects empty items and arrays
// over the declared maxItems, and returns the trimmed items. Items carry no
// length cap of their own; the aggregated token budget bounds them.
func validateCompactContextList(items []string, maxItems int, name string) ([]string, error) {
	out := make([]string, 0, len(items))
	for i, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("argument %s contains an empty item at index %d", name, i)
		}
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	if len(out) > maxItems {
		if name == "constraints" {
			return nil, fmt.Errorf("argument constraints contains %d items, exceeding the maximum of %d; existing active constraints are carried automatically, so include only new user constraints since the latest checkpoint", len(out), maxItems)
		}
		return nil, fmt.Errorf("argument %s contains %d items, exceeding the maximum of %d", name, len(out), maxItems)
	}
	return out, nil
}

// currentWorkDir returns the working directory state_files spellings resolve
// against, or "" when no provider is wired (strict plain-relative mode).
func (v CompactContextValidator) currentWorkDir() string {
	if v.WorkDir == nil {
		return ""
	}
	return v.WorkDir()
}

// validateStateFiles applies the lexical project-root path contract to
// state_files. Entries may be workspace-relative or absolute / "~"-prefixed /
// "./"- / "../"-prefixed spellings of files inside the project root; accepted
// entries are normalized to their workspace-relative form so equivalent
// spellings deduplicate and the reference stays valid after the project moves
// or a session is restored elsewhere. Spellings that resolve outside the root
// are rejected. The filesystem is never touched: resolution is pure lexical
// (tilde expansion via the environment, Clean/Join/Rel), so the tool cannot
// act as an existence probe or read-permission bypass. Without a project root
// only plain relative entries are accepted (cleaned and escape-checked).
func validateStateFiles(paths []string, maxItems int, projectRoot string) ([]string, error) {
	if len(paths) > maxItems {
		return nil, fmt.Errorf("state_files contains %d paths, exceeding the maximum of %d", len(paths), maxItems)
	}
	root := ""
	if trimmed := strings.TrimSpace(projectRoot); trimmed != "" {
		if abs, err := filepath.Abs(filepath.Clean(trimmed)); err == nil {
			root = abs
		}
	}
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for i, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, fmt.Errorf("state_files contains an empty path at index %d", i)
		}
		if hasControlChars(p) {
			return nil, fmt.Errorf("state_files path %q must not contain control characters or newlines", p)
		}
		if strings.Contains(p, `\`) {
			return nil, fmt.Errorf("state_files path %q must use '/' separators", p)
		}
		expanded, err := expandTildePath(p)
		if err != nil {
			return nil, fmt.Errorf("state_files path %q starts with \"~\" but the home directory is unavailable; pass a workspace-relative path (e.g. \"docs/usage.md\"), or remove the entry and capture the state in completed/decisions/open_issues text instead", p)
		}
		candidate := expanded
		if root != "" && !filepath.IsAbs(expanded) {
			// Relative spellings (including "./" and "../" forms) anchor at
			// the project root, matching the root-relative contract.
			candidate = filepath.Join(root, expanded)
		}
		cleaned := filepath.Clean(candidate)
		var rel string
		within := false
		if root != "" {
			rel, within = pathutil.RelToBase(cleaned, root)
		} else if !filepath.IsAbs(cleaned) {
			// Without a root only plain relative spellings are verifiable;
			// require the clean form not to walk above the (unknown) root.
			rel = cleaned
			within = rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		}
		if !within {
			return nil, fmt.Errorf("state_files path %q must resolve inside the project root: pass a workspace-relative path (e.g. \"docs/usage.md\") or an absolute / \"~\" / \"./\" / \"../\" spelling of a file inside the project; state outside the project cannot be referenced, so remove the entry and capture it in completed/decisions/open_issues text instead", p)
		}
		if rel == "." {
			return nil, fmt.Errorf("state_files path %q resolves to the project root directory itself; list a file or directory inside it", p)
		}
		// Store the normalized workspace-relative form so equivalent
		// spellings (absolute, ~-, ./-, ../-, plain) collapse to one entry.
		// Paths carry no length cap of their own; the aggregated token budget
		// bounds them like any other model-authored text.
		normalized := filepath.ToSlash(rel)
		if !seen[normalized] {
			seen[normalized] = true
			out = append(out, normalized)
		}
	}
	return out, nil
}

// hasControlChars reports whether s contains C0 control characters or
// newlines. Model-authored state paths must never smuggle formatting that
// could break out of the checkpoint's Externalized State section.
func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// CompactContextTool requests a model-driven context checkpoint from the
// MainAgent runtime. Its Execute only validates the request and returns an
// "accepted" signal; the actual checkpoint barrier runs on the main event
// loop, so this tool never mutates session state by itself.
type CompactContextTool struct {
	validator CompactContextValidator
}

func NewCompactContextTool(validator CompactContextValidator) CompactContextTool {
	return CompactContextTool{validator: validator}
}

func (CompactContextTool) Name() string { return NameCompactContext }

func (t CompactContextTool) Description() string {
	if t.validator.WorkerSurface {
		return t.workerDescription()
	}
	// The combined continuation-state budget is the only length limit, so the
	// model is told it up front instead of learning it from a rejection after
	// it has already authored the whole state.
	budget := ""
	if limit := t.validator.ContinuationStateMaxTokens; limit > 0 {
		budget = fmt.Sprintf("All text fields together must fit about %d estimated tokens; individual strings have no character caps, but schema array item limits still apply.\n", limit)
	}
	// The todo-sync line is rendered only when todo_write is visible in the
	// same surface, so the description never pushes a tool the model cannot
	// call. Like the budget, it is baked at registration time.
	todoSync := ""
	if t.validator.TodoWriteVisible {
		todoSync = "Before requesting, sync drifted entries with todo_write: the checkpoint snapshots runtime todos verbatim.\n"
	}
	// Timing and preparation under pressure are repeated by the context
	// reminder when it fires, each evidence rule is restated by the rejection
	// that enforces it, and every field-level rule lives in the matching
	// parameter description, so this always-sent text keeps only the call
	// contract.
	return "Request a durable context checkpoint: the runtime rewrites session history from these arguments plus runtime facts and continues the same turn. It is a costed state transition, not a routine progress save. A checkpoint never completes the task or replaces the final response.\n" +
		"Do not call it when the task is complete and only the final response remains, or to wait for input (deliver the question to the user and wait). A terminal TODO state alone is not a reason to checkpoint. Without context pressure, finish a remaining commit, handoff, or final response directly instead of checkpointing solely for closure; under pressure, preserve a safe continuation even near completion. " +
		"Call it alone (no sibling tool calls) at a safe stop: without context pressure, after the current atomic operation; when a pressure notice fires, the notice sets the stopping point. Under context pressure, a provisional checkpoint is expected even if the stage remains active or candidate.\n" +
		"A minimal checkpoint can be {\"active_objective\":\"Verify parsing\",\"next_step\":\"Run parser tests\"}. All other fields are optional. Report new progress and changed decisions, and keep the structured fields a concise handoff: objective, verified progress, current blockers, next action, and the relevant notes section to read. Use constraints only for new explicit user instructions since the latest checkpoint; existing active anchors carry automatically, so do not repeat them. Use the schema's exact JSON types; never encode an object or array as a JSON string.\n" +
		"The runtime records observed file mutations, shell tool outcomes, the todo snapshot and build-time repository state in bounded historical sections, where newer runtime state and tool results take precedence. Keep your fields for semantic progress, decisions, open questions and next steps rather than restating those mechanical facts.\n" +
		"For a long task with reusable findings, update the task notes before checkpointing and include their path in state_files.\n" +
		"When recovery state is genuinely small or file writing is unavailable, carry it fully in structured arguments and leave state_files empty.\n" +
		todoSync +
		"Acceptance is not application: a later model-driven [Context Summary] checkpoint confirms the reset was applied. A skip is a normal policy result, not an error: continue the work or deliver the final response.\n" +
		budget +
		"If the arguments are rejected, fix the reported problem and retry; re-submitting the same values cannot succeed, and splitting the checkpoint cannot work."
}

// workerDescription renders the SubAgent variant of the tool description. It
// is rewritten rather than trimmed from the MainAgent text: a worker has no
// todo snapshot to sync, no user-facing final response, no planning-mode
// state files and no post-reset file injection, and every one of those
// concepts would read as a promise the worker surface does not keep.
func (t CompactContextTool) workerDescription() string {
	budget := ""
	if limit := t.validator.ContinuationStateMaxTokens; limit > 0 {
		budget = fmt.Sprintf("All text fields together must fit about %d estimated tokens; individual strings have no character caps, but schema array item limits still apply.\n", limit)
	}
	return "Request a durable context checkpoint of this delegated task: the runtime rewrites this session's history from these arguments plus runtime facts and continues the same turn. It is a costed state transition, not a routine progress save. A checkpoint never completes the task and never replaces the final report.\n" +
		"Do not call it when the task is complete and only the final report remains, or to wait for owner input (report to the owner and wait). A terminal milestone alone is not a reason to checkpoint. Without context pressure, finish a remaining unit of work or the final report directly instead of checkpointing solely for closure; under pressure, preserve a safe continuation even near completion. " +
		"Call it alone (no sibling tool calls) at a safe stop: without context pressure, after the current atomic operation; when a pressure notice fires, the notice sets the stopping point. Under context pressure, checkpoint even if the task stage remains active.\n" +
		"A minimal checkpoint can be {\"active_objective\":\"Verify parsing\",\"next_step\":\"Run parser tests\"}. All other fields are optional. The active objective must serve the delegated task, not the owner's overall request. Report new progress and changed decisions, and keep the structured fields a concise handoff: objective, verified progress, current blockers, next action, and the relevant notes section to read. Use the schema's exact JSON types; never encode an object or array as a JSON string.\n" +
		"The runtime records observed file mutations, tool outcomes and the latest owner instruction as the checkpoint's runtime facts, where newer tool results take precedence. Keep your fields for semantic progress, decisions, open problems and next steps rather than restating those mechanical facts.\n" +
		"For a long task with reusable findings, update the task notes before checkpointing and include their path in state_files.\n" +
		"When recovery state is genuinely small or file writing is unavailable, carry it fully in structured arguments and leave state_files empty.\n" +
		"Acceptance is not application: the continued context confirms the reset was applied. A skip is a normal policy result, not an error: continue the work or deliver the final report.\n" +
		budget +
		"If the arguments are rejected, fix the reported problem and retry; re-submitting the same values cannot succeed, and splitting the checkpoint cannot work."
}

func (t CompactContextTool) Parameters() map[string]any {
	properties := compactContextToolProperties()
	if t.validator.WorkerSurface {
		for _, name := range compactContextWorkerRemovedProperties {
			delete(properties, name)
		}
		// The worker serves a delegated task and has no todo snapshot, so the
		// fields that name the user request or the todo list get worker wording.
		properties["active_objective"] = map[string]any{
			"type":        "string",
			"minLength":   1,
			"description": "The single current goal of the delegated task to keep advancing after the reset. When the owner has changed the task, replace the old goal instead of carrying it.",
		}
		properties["completed"] = map[string]any{
			"type":        "array",
			"maxItems":    12,
			"items":       map[string]any{"type": "string", "minLength": 1},
			"description": "Verified outcomes of the delegated task and how each was verified. Record whether verified changes were committed; do not infer it from a clean tree.",
		}
		properties["next_step"] = map[string]any{
			"type":        "string",
			"minLength":   1,
			"description": "One concrete action executable immediately after the checkpoint applies, subordinate to the delegated task.",
		}
		// The worker surface has no retired_items, so its decisions wording
		// keeps the gate rule without pointing at a field it cannot send.
		properties["decisions"] = map[string]any{
			"type":        "array",
			"maxItems":    8,
			"items":       map[string]any{"type": "string", "minLength": 1},
			"description": "Important decisions, each one plain string with an optional one-line reason (not an object); at most 8 items. " + compactContextAgentGateDecisions,
		}
		properties["state_files"] = map[string]any{
			"type":     "array",
			"maxItems": 16,
			"items":    map[string]any{"type": "string", "minLength": 1},
			// The worker surface never re-injects file content after the
			// reset, so the description asks the model to read the paths
			// instead of promising an automatic head.
			"description": "Existing files inside the project carrying recovery state. The tool never reads them and never verifies that they exist; a referenced file must be written before the checkpoint is submitted. The checkpoint lists these paths; after the reset, read them before relying on their contents. Leave empty when structured arguments carry the state.",
		}
	}
	return map[string]any{
		"type":                 "object",
		"properties":           properties,
		"required":             []string{"active_objective", "next_step"},
		"additionalProperties": false,
	}
}

// compactContextToolProperties builds the full MainAgent property set. The
// worker variant prunes compactContextWorkerRemovedProperties from this same
// map, so a property added here is automatically offered to both surfaces
// unless it is also listed as worker-removed.
func compactContextToolProperties() map[string]any {
	return map[string]any{
		"active_objective": map[string]any{
			"type":        "string",
			"minLength":   1,
			"description": "The single current goal to keep advancing after the reset. It must serve the latest user request; when the user has changed the subject, replace the old goal instead of carrying it.",
		},
		"completed": map[string]any{
			"type":        "array",
			"maxItems":    12,
			"items":       map[string]any{"type": "string", "minLength": 1},
			"description": "Verified outcomes and how each was verified. Record whether verified changes were committed, pushed, opened for review, or merged; do not infer it from a clean tree. Do not restate the todo list; it is snapshotted automatically.",
		},
		"decisions": map[string]any{
			"type":        "array",
			"maxItems":    8,
			"items":       map[string]any{"type": "string", "minLength": 1},
			"description": "Important decisions, each one plain string with an optional one-line reason (not an object); at most 8 items. " + compactContextAgentGateDecisions + " When a later user instruction relaxes one, copy the old entry into retired_items.",
		},
		"constraints": map[string]any{
			"type":        "array",
			"maxItems":    MaxCompactContextConstraints,
			"items":       map[string]any{"type": "string", "minLength": 1},
			"description": "Select only new explicit standing requirements by quoting text from real user instructions after the latest checkpoint; at most 12 strings. Existing active anchors carry automatically, so do not repeat them. The runtime resolves each quote to its complete matching instruction unit, including conditions and scope, and carries it only if the complete unit is at most 240 Unicode characters. Ambiguous or missing sources and longer units are rejected; omit a longer selection and preserve its full wording in task notes referenced by state_files. A quote may also name part of a question the user answered after the latest checkpoint (its header, question or chosen answer); that answer is then carried as a user decision. File contents, tool output, historical quotes, your preferences, plans and claims are not user instructions. This field does not retire constraints or resolve arbitrary semantic contradictions.",
		},
		"open_issues": map[string]any{
			"type":        "array",
			"maxItems":    MaxCompactContextOpenIssues,
			"items":       map[string]any{"type": "string", "minLength": 1},
			"description": "Blockers, risks, unfinished work or facts to verify for the current request. A delivered review finding is not unfinished implementation unless implementation was requested.",
		},
		"open_issues_complete": map[string]any{
			"type":        "boolean",
			"description": "When true, open_issues is the complete current issue set and omitted carried issues may move to historical status. When absent or false, earlier open issues carry forward until explicitly retired.",
		},
		"next_step": map[string]any{
			"type":        "string",
			"minLength":   1,
			"description": "One concrete action executable immediately after the checkpoint applies, subordinate to the latest user request.",
		},
		"retired_items": map[string]any{
			"type": "array", "maxItems": 40,
			"items":       map[string]any{"type": "string", "minLength": 1},
			"description": "Copy exact earlier completed, decision, open issue or claim entries here when resolving or replacing them. A newer progress entry does not replace an older one automatically; omission alone never deletes it. " + compactContextAgentGateDecisions + " When a later user instruction relaxes such a gate, copy the old entry here. Retirement removes only matching entries, never runtime facts or user instructions; nonmatches are harmless.",
		},
		"state_files": map[string]any{
			"type":     "array",
			"maxItems": 16,
			"items":    map[string]any{"type": "string", "minLength": 1},
			// The existence wording here is the single home for the rule:
			// the runtime does not verify references, but every referenced
			// file must be written before the checkpoint is submitted.
			"description": "Existing files inside the project carrying recovery state. The tool never reads them and never verifies that they exist; a referenced file must be written before the checkpoint is submitted. Refresh the files you rely on before referencing their contents. After the reset a bounded head may be injected when the current read permission allows it, so keep the head self-contained. Leave empty when structured arguments carry the state.",
		},
		"planned_state_files": map[string]any{
			"type": "array", "maxItems": 16,
			"items":       map[string]any{"type": "string", "minLength": 1},
			"description": "Project paths planned for future state; they do not externalize state and are not evidence that a file exists or that work is complete.",
		},
		"evidence_refs": map[string]any{
			"type": "array", "maxItems": 24,
			"items": map[string]any{"type": "string", "minLength": 1},
			// The evidence rule (copy only visible ev- IDs; without one,
			// omit evidence fields and classify as derived/assumed/
			// proposed) is stated here once; claim_evidence and claim_kinds
			// only point at it.
			"description": "Evidence IDs (ev- plus 12 hex characters) copied verbatim from Evidence ID lines visible in this conversation. File paths, tool names, descriptions and claim kinds are not evidence IDs; copy only complete visible IDs, and with none visible, omit the evidence fields and classify the claims as derived, assumed or proposed. IDs in claim_evidence are automatically included in evidence_refs.",
		},
		"stage_id":        map[string]any{"type": "string", "description": "Stable identifier for the current work stage."},
		"stage_status":    map[string]any{"type": "string", "enum": compactContextStageStatuses, "description": "State of this work stage, not of the whole request."},
		"checkpoint_kind": map[string]any{"type": "string", "enum": compactContextCheckpointKinds, "description": "provisional reduces context; committed also requires stage_status=completed and an evidence_refs entry."},
		"claim_evidence":  map[string]any{"type": "object", "maxProperties": maxCompactContextClaims, "additionalProperties": map[string]any{"type": "array", "maxItems": 8, "items": map[string]any{"type": "string", "minLength": 1}}, "description": "Maps a natural-language claim to the evidence IDs visible in this conversation that support it, following the evidence rule under evidence_refs. These IDs are automatically included in evidence_refs."},
		"claim_kinds":     map[string]any{"type": "object", "maxProperties": maxCompactContextClaims, "additionalProperties": map[string]any{"type": "string", "enum": compactContextClaimKinds}, "description": "Classifies a claim; observed requires an evidence ID visible in this conversation in claim_evidence (see the evidence rule under evidence_refs), otherwise use derived, assumed or proposed; a provisional checkpoint records an observed claim without usable evidence as derived. Label unverified assumptions explicitly, including carried decisions; do not turn them into requirements or omit unfinished work on their basis."},
	}
}

func (CompactContextTool) IsReadOnly() bool { return false }

// StrictArguments makes the worker variant reject fields its schema does not
// declare: they are MainAgent-only state a worker checkpoint cannot carry, so
// dropping them silently would lose what the model meant to record.
func (t CompactContextTool) StrictArguments() bool { return t.validator.WorkerSurface }

// ConcurrencyPolicy declares exclusive scheduling: compact_context rewrites
// session history and must never run alongside sibling tool calls.
func (CompactContextTool) ConcurrencyPolicy(_ json.RawMessage) ConcurrencyPolicy {
	return ConcurrencyPolicy{Resources: []string{"tool:" + NameCompactContext}, Mode: ConcurrencyModeExclusive}
}

func (t CompactContextTool) Execute(_ context.Context, raw json.RawMessage) (string, error) {
	if _, err := t.validator.ParseCompactContextArgs(raw); err != nil {
		return "", err
	}
	return "Context checkpoint request accepted. No reset has occurred yet; only a later model-driven context checkpoint confirms successful application. state_files are recorded as model-declared references; the tool did not read or verify them.", nil
}
