// Storyline for the landing-page terminal demo. It is an illustration built
// from Chord's real TUI vocabulary (cards, tool names, info-panel sections,
// status bar), not a recording; keep it to behaviour Chord actually has.
// The main agent delegates the change to coder and ends its turn; the view
// switches to coder with Shift+Tab, where apply_patch streams its diffs.
// coder's completion report wakes the main agent, which delegates a review;
// reviewer runs the tests and reports back, and the main agent sums up.

export type DiffKind = '+' | '-' | ' ' | '@';
export type AgentStatus = 'running' | 'done' | 'idle';

export type Step =
  | { t: 'chapter'; n: number }
  | { t: 'type'; text: string }
  | { t: 'send' }
  /** The delegated task, which opens a subagent's transcript as its first USER card. */
  | { t: 'brief'; view: string; text: string }
  // Model output. Each starts a new model request unless the previous step
  // set `more`, meaning the same response continues with this step.
  | { t: 'say'; view: string; text: string; more?: boolean }
  | { t: 'tool'; view: string; id: string; name: string; args: string; meta?: string; more?: boolean }
  | { t: 'patch'; view: string; id: string; file: string; op: 'Update' | 'Add'; lines: [DiffKind, string][]; more?: boolean }
  | { t: 'out'; id: string; lines: string[] }
  | { t: 'done'; id: string; meta?: string }
  /** `role` picks the row colour the TUI gives that agent role, if any. */
  | { t: 'agent'; id: string; label: string; status: AgentStatus; role?: string }
  | { t: 'focus'; view: string; name: string }
  | { t: 'file'; name: string; add: number; del: number }
  /** Turns tool card `card` into background job `id`, listed under JOBS while it runs. */
  | { t: 'job'; card: string; id: string; label: string }
  /** The job finishes; its result waits in the agent's queue during the current request. */
  | { t: 'jobDone'; id: string; output: string[] }
  /** Queued results reach the agent once its current request ends, as JOB RESULT cards. */
  | { t: 'deliver'; view: string }
  /** A subagent's mailbox report, delivered to the main agent as an AGENT COMPLETE card. */
  | { t: 'mail'; from: string; text: string }
  | { t: 'mode'; mode: 'INSERT' | 'NORMAL' }
  | { t: 'wait'; ms: number };

export interface DemoScript {
  /** Per-character delay for typed and streamed prose; CJK needs a slower pace. */
  charMs: number;
  /** MODEL follows the focused agent, as in the TUI. */
  mainModel: string;
  subagentModel: string;
  /** Typical output speed and time to first output for each model, in tok/s and seconds. */
  mainSpeed: { tps: number; ttft: number };
  subagentSpeed: { tps: number; ttft: number };
  steps: Step[];
}

interface Copy {
  charMs: number;
  prompt: string;
  plan: string;
  implTask: string;
  implBrief: string;
  implNote: string;
  implReport: string;
  handoff: string;
  reviewTask: string;
  reviewBrief: string;
  reviewStart: string;
  reviewDiff: string;
  reviewReport: string;
  summary: string;
}

const copy: Record<'en' | 'zh', Copy> = {
  en: {
    charMs: 22,
    prompt: 'Add a --json flag to the CLI and cover it with tests',
    plan: 'coder will implement it with tests; then reviewer will review the change and run the tests.',
    implTask: 'Implement --json output with tests',
    implBrief:
      'Implement --json output: add a --json flag in cmd/root.go, print results as an indented JSON array through internal/output, and add tests. Keep the default text output unchanged.',
    implNote: 'Adding the flag in cmd/root.go, then a JSON writer in internal/output and its test.',
    implReport: 'Added --json in cmd/root.go, output.WriteJSON in internal/output/json.go, and tests in json_test.go.',
    handoff: 'The implementation is in. Handing it to reviewer.',
    reviewTask: 'Review the --json change and run tests',
    reviewBrief:
      'Review coder-1’s --json change (cmd/root.go, internal/output/json.go, json_test.go), run go test ./..., and report problems or confirm it passes.',
    reviewStart: 'Starting the tests in the background and reviewing the change meanwhile.',
    reviewDiff: 'While they run, checking the scope of the change.',
    reviewReport: 'Approved. --json prints an indented JSON array and text output is unchanged; go test ./... passes.',
    summary: 'Done. --json prints results as an indented JSON array, and text output is unchanged. reviewer approved it and go test ./... passes.',
  },
  zh: {
    charMs: 55,
    prompt: '给 CLI 加上 --json 输出，并补上测试',
    plan: '先让 coder 实现并补测试，完成后交给 reviewer 审查、跑测试。',
    implTask: '实现 --json 输出并补测试',
    implBrief: '实现 --json 输出：在 cmd/root.go 增加 --json 参数，通过 internal/output 把结果输出为缩进的 JSON 数组，并补充测试。默认文本输出保持不变。',
    implNote: '先在 cmd/root.go 加参数，再在 internal/output 写 JSON 输出和测试。',
    implReport: '已在 cmd/root.go 加上 --json，在 internal/output/json.go 实现 WriteJSON，并在 json_test.go 补充测试。',
    handoff: '实现已完成，交给 reviewer 审查。',
    reviewTask: '审查 --json 改动并运行测试',
    reviewBrief: '审查 coder-1 对 --json 的改动（cmd/root.go、internal/output/json.go、json_test.go），运行 go test ./...，反馈问题或确认通过。',
    reviewStart: '先在后台运行测试，同时审查改动。',
    reviewDiff: '测试在跑，先看改动范围。',
    reviewReport: '审查通过：--json 输出缩进的 JSON 数组，默认文本输出不变；go test ./... 全部通过。',
    summary: '已完成。--json 会把结果输出为缩进的 JSON 数组，文本输出保持不变。reviewer 审查通过，go test ./... 全部通过。',
  },
};

const rootPatch: [DiffKind, string][] = [
  ['@', 'func newRootCmd() *cobra.Command {'],
  [' ', '	cmd.Flags().StringVar(&opts.config, "config", "", "config file")'],
  ['+', '	cmd.Flags().BoolVar(&opts.json, "json", false, "print results as JSON")'],
  [' ', '	return cmd'],
  ['@', 'func run(opts options) error {'],
  ['-', '	for _, r := range results {'],
  ['-', '		fmt.Println(r.Name, r.Status)'],
  ['-', '	}'],
  ['-', '	return nil'],
  ['+', '	if opts.json {'],
  ['+', '		return output.WriteJSON(os.Stdout, results)'],
  ['+', '	}'],
  ['+', '	return output.WriteText(os.Stdout, results)'],
];

const jsonPatch: [DiffKind, string][] = [
  ['+', 'package output'],
  ['+', ''],
  ['+', 'import ('],
  ['+', '	"encoding/json"'],
  ['+', '	"io"'],
  ['+', ')'],
  ['+', ''],
  ['+', '// WriteJSON prints results as one indented JSON array.'],
  ['+', 'func WriteJSON(w io.Writer, results []Result) error {'],
  ['+', '	enc := json.NewEncoder(w)'],
  ['+', '	enc.SetIndent("", "  ")'],
  ['+', '	return enc.Encode(results)'],
  ['+', '}'],
];

const testPatch: [DiffKind, string][] = [
  ['+', 'package output'],
  ['+', ''],
  ['+', 'import ('],
  ['+', '	"bytes"'],
  ['+', '	"strings"'],
  ['+', '	"testing"'],
  ['+', ')'],
  ['+', ''],
  ['+', 'func TestWriteJSON(t *testing.T) {'],
  ['+', '	var buf bytes.Buffer'],
  ['+', '	if err := WriteJSON(&buf, []Result{{Name: "a", Status: "ok"}}); err != nil {'],
  ['+', '		t.Fatal(err)'],
  ['+', '	}'],
  ['+', '	if !strings.Contains(buf.String(), `"Name": "a"`) {'],
  ['+', '		t.Fatalf("unexpected output: %s", buf.String())'],
  ['+', '	}'],
  ['+', '}'],
];

export function demoScript(lang: 'en' | 'zh'): DemoScript {
  const c = copy[lang];
  const steps: Step[] = [
    { t: 'chapter', n: 0 },
    { t: 'agent', id: 'main', label: 'builder', status: 'idle' },
    { t: 'wait', ms: 600 },
    { t: 'type', text: c.prompt },
    { t: 'wait', ms: 400 },
    { t: 'send' },
    { t: 'agent', id: 'main', label: 'builder', status: 'running' },
    { t: 'say', view: 'main', text: c.plan, more: true },
    { t: 'tool', view: 'main', id: 'd1', name: 'delegate', args: c.implTask, meta: 'coder' },
    { t: 'agent', id: 'a1', label: c.implTask, status: 'running', role: 'coder' },
    { t: 'brief', view: 'a1', text: c.implBrief },
    { t: 'done', id: 'd1' },
    { t: 'agent', id: 'main', label: 'builder', status: 'idle' },
    { t: 'wait', ms: 900 },

    { t: 'chapter', n: 1 },
    { t: 'focus', view: 'a1', name: 'coder' },
    { t: 'wait', ms: 500 },
    { t: 'say', view: 'a1', text: c.implNote, more: true },

    { t: 'chapter', n: 2 },
    { t: 'patch', view: 'a1', id: 'p1', file: 'cmd/root.go', op: 'Update', lines: rootPatch },
    { t: 'done', id: 'p1', meta: '+5 -4' },
    { t: 'file', name: 'root.go', add: 5, del: 4 },
    { t: 'patch', view: 'a1', id: 'p2', file: 'internal/output/json.go', op: 'Add', lines: jsonPatch },
    { t: 'done', id: 'p2', meta: '+13' },
    { t: 'file', name: 'json.go', add: 13, del: 0 },
    { t: 'patch', view: 'a1', id: 'p3', file: 'internal/output/json_test.go', op: 'Add', lines: testPatch },
    { t: 'done', id: 'p3', meta: '+17' },
    { t: 'file', name: 'json_test.go', add: 17, del: 0 },
    { t: 'agent', id: 'a1', label: c.implTask, status: 'done', role: 'coder' },
    { t: 'mail', from: 'coder-1', text: c.implReport },
    { t: 'agent', id: 'main', label: 'builder', status: 'running' },
    { t: 'wait', ms: 600 },

    { t: 'chapter', n: 3 },
    { t: 'focus', view: 'main', name: 'builder' },
    { t: 'wait', ms: 400 },
    { t: 'say', view: 'main', text: c.handoff, more: true },
    { t: 'tool', view: 'main', id: 'd2', name: 'delegate', args: c.reviewTask, meta: 'reviewer' },
    { t: 'agent', id: 'a2', label: c.reviewTask, status: 'running', role: 'reviewer' },
    { t: 'brief', view: 'a2', text: c.reviewBrief },
    { t: 'done', id: 'd2' },
    { t: 'agent', id: 'main', label: 'builder', status: 'idle' },
    { t: 'wait', ms: 600 },
    { t: 'focus', view: 'a2', name: 'reviewer' },
    { t: 'wait', ms: 400 },
    { t: 'say', view: 'a2', text: c.reviewStart, more: true },
    { t: 'tool', view: 'a2', id: 's1', name: 'shell', args: 'go test ./...', meta: 'background' },
    { t: 'job', card: 's1', id: 'job-1', label: 'go test ./...' },
    { t: 'done', id: 's1' },
    { t: 'say', view: 'a2', text: c.reviewDiff, more: true },
    {
      t: 'jobDone',
      id: 'job-1',
      output: ['?    example.com/my-cli/cmd              [no test files]', 'ok   example.com/my-cli/internal/output  0.11s'],
    },
    { t: 'tool', view: 'a2', id: 's2', name: 'shell', args: 'git diff --stat' },
    // The finished job's result stays queued above the input while this
    // response's tool runs; it is delivered only once the step completes.
    { t: 'wait', ms: 1500 },
    {
      t: 'out',
      id: 's2',
      lines: [
        ' cmd/root.go                  |  9 +++++----',
        ' internal/output/json.go      | 13 +++++++++++++',
        ' internal/output/json_test.go | 17 +++++++++++++++++',
        ' 3 files changed, 35 insertions(+), 4 deletions(-)',
      ],
    },
    { t: 'done', id: 's2' },
    { t: 'wait', ms: 1200 },
    { t: 'deliver', view: 'a2' },
    { t: 'wait', ms: 500 },
    { t: 'say', view: 'a2', text: c.reviewReport },
    { t: 'agent', id: 'a2', label: c.reviewTask, status: 'done', role: 'reviewer' },
    { t: 'mail', from: 'reviewer-2', text: c.reviewReport },
    { t: 'agent', id: 'main', label: 'builder', status: 'running' },
    { t: 'wait', ms: 700 },

    { t: 'chapter', n: 4 },
    { t: 'focus', view: 'main', name: 'builder' },
    { t: 'wait', ms: 500 },
    { t: 'say', view: 'main', text: c.summary },
    { t: 'agent', id: 'main', label: 'builder', status: 'idle' },
    { t: 'mode', mode: 'INSERT' },
  ];
  // GPT models, because they stream apply_patch input as it is generated.
  return {
    charMs: c.charMs,
    mainModel: 'gpt-6.2-astra',
    subagentModel: 'gpt-6.2-sol',
    mainSpeed: { tps: 28, ttft: 1.5 },
    subagentSpeed: { tps: 34, ttft: 1.3 },
    steps,
  };
}
