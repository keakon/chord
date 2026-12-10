// Storyline for the landing-page terminal demo. It is an illustration built
// from Chord's real TUI vocabulary (cards, tool names, info-panel sections,
// status bar), not a recording; keep it to behaviour Chord actually has.
// The main agent delegates the change to coder and ends its turn; Enter on
// the delegate card opens coder's view, where apply_patch streams its diffs.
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
  | { t: 'focus'; view: string; name: string; key?: 'enter' | 'shift-tab' }
  | { t: 'git'; status: string }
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
  /** Repository state shown before the first conversation turn. */
  initialGit: string;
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
  reviewStatus: string;
  reviewCode: string;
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
    implReport: 'Added --json in cmd/root.go, output.WriteJSON in internal/output/json.go, and tests in internal/output/json_test.go.',
    handoff: 'The implementation is in. Handing it to reviewer.',
    reviewTask: 'Review uncommitted --json changes',
    reviewBrief:
      'Review the current project’s uncommitted changes in cmd/root.go, internal/output/json.go, and internal/output/json_test.go; report problems or confirm it is ready.',
    reviewStart: 'Starting the full test suite in the background; I’ll inspect the repository and diff while it runs.',
    reviewStatus: 'The branch is one commit ahead, with three changed files.',
    reviewCode: 'The diff adds the flag and routes JSON through the writer; the text path is intact, and the test checks the JSON field.',
    reviewReport: 'Approved. The inspected diff keeps text output unchanged, and the background go test ./... passed.',
    summary: 'Done. --json prints results as an indented JSON array, and text output is unchanged. reviewer approved it and go test ./... passes.',
  },
  zh: {
    charMs: 55,
    prompt: '给 CLI 加上 --json 输出，并补上测试',
    plan: '先让 coder 实现并补测试，完成后交给 reviewer 审查、跑测试。',
    implTask: '实现 --json 输出并补测试',
    implBrief: '实现 --json 输出：在 cmd/root.go 增加 --json 参数，通过 internal/output 把结果输出为缩进的 JSON 数组，并补充测试。默认文本输出保持不变。',
    implNote: '先在 cmd/root.go 加参数，再在 internal/output 写 JSON 输出和测试。',
    implReport: '已在 cmd/root.go 加上 --json，在 internal/output/json.go 实现 WriteJSON，并在 internal/output/json_test.go 补充测试。',
    handoff: '实现已完成，交给 reviewer 审查。',
    reviewTask: '审查未提交的 --json 改动',
    reviewBrief: '审查当前项目在 cmd/root.go、internal/output/json.go 和 internal/output/json_test.go 中的未提交改动，反馈问题或确认可以合并。',
    reviewStart: '先在后台跑完整测试，同时检查仓库状态并阅读 diff。',
    reviewStatus: '当前分支领先 1 个提交，有 3 个文件改动。',
    reviewCode: 'diff 显示新增 --json 参数并经由 writer 输出；默认文本路径不变，测试检查了 JSON 字段。',
    reviewReport: '审查通过：已检查 diff 和输出实现，默认文本输出不变；后台 go test ./... 全部通过。',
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
    { t: 'focus', view: 'a1', name: 'coder', key: 'enter' },
    { t: 'wait', ms: 500 },
    { t: 'say', view: 'a1', text: c.implNote, more: true },

    { t: 'chapter', n: 2 },
    { t: 'patch', view: 'a1', id: 'p1', file: 'cmd/root.go', op: 'Update', lines: rootPatch },
    { t: 'done', id: 'p1', meta: '+5 -4' },
    { t: 'file', name: 'root.go', add: 5, del: 4 },
    { t: 'git', status: 'main ↑1 !1' },
    { t: 'patch', view: 'a1', id: 'p2', file: 'internal/output/json.go', op: 'Add', lines: jsonPatch },
    { t: 'done', id: 'p2', meta: '+13' },
    { t: 'file', name: 'json.go', add: 13, del: 0 },
    { t: 'git', status: 'main ↑1 !2' },
    { t: 'patch', view: 'a1', id: 'p3', file: 'internal/output/json_test.go', op: 'Add', lines: testPatch },
    { t: 'done', id: 'p3', meta: '+17' },
    { t: 'file', name: 'json_test.go', add: 17, del: 0 },
    { t: 'git', status: 'main ↑1 !3' },
    { t: 'tool', view: 'a1', id: 'c1', name: 'complete', args: c.implReport },
    { t: 'done', id: 'c1' },
    { t: 'agent', id: 'a1', label: c.implTask, status: 'done', role: 'coder' },
    { t: 'mail', from: 'coder-1', text: c.implReport },
    { t: 'agent', id: 'main', label: 'builder', status: 'running' },
    { t: 'wait', ms: 600 },

    { t: 'chapter', n: 3 },
    { t: 'focus', view: 'main', name: 'builder', key: 'shift-tab' },
    { t: 'wait', ms: 400 },
    { t: 'say', view: 'main', text: c.handoff, more: true },
    { t: 'tool', view: 'main', id: 'd2', name: 'delegate', args: c.reviewTask, meta: 'reviewer' },
    { t: 'agent', id: 'a2', label: c.reviewTask, status: 'running', role: 'reviewer' },
    { t: 'brief', view: 'a2', text: c.reviewBrief },
    { t: 'done', id: 'd2' },
    { t: 'agent', id: 'main', label: 'builder', status: 'idle' },
    { t: 'wait', ms: 600 },
    { t: 'focus', view: 'a2', name: 'reviewer', key: 'enter' },
    { t: 'wait', ms: 400 },
    { t: 'say', view: 'a2', text: c.reviewStart, more: true },
    { t: 'tool', view: 'a2', id: 's3', name: 'shell', args: 'go test ./...', meta: 'background', more: true },
    { t: 'job', card: 's3', id: 'job-1', label: 'go test ./...' },
    { t: 'done', id: 's3' },
    { t: 'tool', view: 'a2', id: 's1', name: 'shell', args: 'git status --short --branch', more: true },
    {
      t: 'out',
      id: 's1',
      lines: [
        '## main...origin/main [ahead 1]',
        ' M cmd/root.go',
        ' M internal/output/json.go',
        ' M internal/output/json_test.go',
      ],
    },
    { t: 'done', id: 's1' },
    { t: 'say', view: 'a2', text: c.reviewStatus, more: true },
    { t: 'tool', view: 'a2', id: 's2', name: 'shell', args: 'git diff -- cmd/root.go internal/output/json.go internal/output/json_test.go', more: true },
    { t: 'wait', ms: 1500 },
    {
      t: 'out',
      id: 's2',
      lines: [
        'diff --git a/cmd/root.go b/cmd/root.go',
        '@@ -20,6 +20,8 @@ func newRootCmd() *cobra.Command {',
        '+ cmd.Flags().BoolVar(&opts.json, "json", false, "print results as JSON")',
        '@@ -42,4 +44,7 @@ func run(opts options) error {',
        '+ if opts.json {',
        '+     return output.WriteJSON(os.Stdout, results)',
        '+ }',
        '+ return output.WriteText(os.Stdout, results)',
        'diff --git a/internal/output/json.go b/internal/output/json.go',
        '+ func WriteJSON(w io.Writer, results []Result) error {',
        '+     enc.SetIndent("", "  ")',
        '+     return enc.Encode(results)',
        'diff --git a/internal/output/json_test.go b/internal/output/json_test.go',
        '+ func TestWriteJSON(t *testing.T) {',
        '+     if !strings.Contains(buf.String(), `"Name": "a"`) {',
      ],
    },
    { t: 'done', id: 's2' },
    { t: 'tool', view: 'a2', id: 's4', name: 'shell', args: "sed -n '1,80p' internal/output/json.go", more: true },
    {
      t: 'out',
      id: 's4',
      lines: [
        'func WriteJSON(w io.Writer, results []Result) error {',
        '    enc := json.NewEncoder(w)',
        '    enc.SetIndent("", "  ")',
        '    return enc.Encode(results)',
        '}',
      ],
    },
    { t: 'done', id: 's4' },
    { t: 'jobDone', id: 'job-1', output: ['?    example.com/my-cli/cmd              [no test files]', 'ok   example.com/my-cli/internal/output  0.11s'] },
    { t: 'say', view: 'a2', text: c.reviewCode },
    { t: 'deliver', view: 'a2' },
    { t: 'wait', ms: 500 },
    { t: 'tool', view: 'a2', id: 'r1', name: 'complete', args: c.reviewReport },
    { t: 'done', id: 'r1' },
    { t: 'agent', id: 'a2', label: c.reviewTask, status: 'done', role: 'reviewer' },
    { t: 'mail', from: 'reviewer-2', text: c.reviewReport },
    { t: 'agent', id: 'main', label: 'builder', status: 'running' },
    { t: 'wait', ms: 700 },

    { t: 'chapter', n: 4 },
    { t: 'focus', view: 'main', name: 'builder', key: 'shift-tab' },
    { t: 'wait', ms: 500 },
    { t: 'say', view: 'main', text: c.summary },
    { t: 'agent', id: 'main', label: 'builder', status: 'idle' },
    { t: 'mode', mode: 'INSERT' },
  ];
  // GPT models, because they stream apply_patch input as it is generated.
  return {
    charMs: c.charMs,
    initialGit: 'main ↑1',
    mainModel: 'gpt-6.2-astra',
    subagentModel: 'gpt-6.2-sol',
    mainSpeed: { tps: 28, ttft: 1.5 },
    subagentSpeed: { tps: 34, ttft: 1.3 },
    steps,
  };
}
