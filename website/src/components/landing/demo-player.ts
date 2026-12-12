// Client-side player for TerminalDemo.astro. It walks the steps from
// demo-script.ts, building DOM that mirrors Chord's TUI. A single
// requestAnimationFrame clock drives every delay, so pausing (button, scrolled
// out of view, hidden tab) freezes the whole timeline. Jumping to a chapter
// replays the earlier steps instantly. With reduced motion the player renders
// final states without animating.

import type { AgentStatus, DemoScript, Step } from './demo-script';

const STATUS_MARK: Record<AgentStatus, string> = { running: '○', done: '✓', idle: '…' };
// Built-in role colours from internal/tui/sidebar_render.go (coder 81, reviewer 70).
const ROLE_COLOR: Record<string, string> = { coder: '#5fd7ff', reviewer: '#5faf00' };
const utf8 = new TextEncoder();
const LINE_MS = 120;
// MODEL and USAGE follow the focused agent, as in the TUI. Each agent's
// context starts from the system prompt and tool definitions it sends with
// every request and grows as its cards complete; the window matches the GPT
// models' context budget.
const CONTEXT_WINDOW = 900_000;
const CONTEXT_BASE: Record<string, number> = { main: 18_000 };
const SUBAGENT_CONTEXT_BASE = 14_000;
// tok/s and TTFT are per-agent averages over completed model requests and stay
// hidden until the focused agent has one. Each request varies a little around
// the model's typical speed.
const TPS_JITTER = [0, 0.05, -0.04, 0.03, -0.02];
const TTFT_JITTER = [0.2, -0.3, 0.1, -0.1, 0.3];
const LOOP_PAUSE_MS = 5000;
// A model request connects, waits for response headers, then for the first
// token (together the TTFT), then streams. Streamed sizes count the SSE
// framing: every event carries a JSON envelope of ids and indexes around its
// delta, and a response opens and closes with full response objects.
const CONNECT_MS = 300;
const HEADERS_SHARE = 0.45;
const EVENT_BYTES = 230;
const OPEN_BYTES = 2900;
const CLOSE_BYTES = 1900;
const CONNECT_FRAMES = ['⠋', '⠹', '⠴', '⠧'];
const CONNECT_FRAME_MS = 500;
// Token accounting for the panel: about four bytes of output per token and
// reasoning tokens alongside visible output. Prompt caching reuses everything
// the previous request sent and received, matched in 128-token blocks, so an
// agent's first request is uncached and later ones mostly hit. Prices per
// token are illustrative.
const BYTES_PER_TOKEN = 4;
const THINK_RATIO = 0.6;
const CACHE_BLOCK = 128;
const PRICE = { input: 1.25e-6, cacheRead: 0.125e-6, output: 10e-6 };
const START_RATIO = 0.35;
// IntersectionObserver can keep isIntersecting true while the ratio drops to 0
// without delivering a new entry, so geometry is rechecked periodically.
const AREA_RECHECK_MS = 250;

class Cancelled extends Error {}

/** Session IDs are the local start time plus milliseconds, as Chord names them. */
function sessionID(t: Date): string {
  const pad = (n: number, width = 2) => String(n).padStart(width, '0');
  return (
    `${t.getFullYear()}${pad(t.getMonth() + 1)}${pad(t.getDate())}` +
    `${pad(t.getHours())}${pad(t.getMinutes())}${pad(t.getSeconds())}${pad(t.getMilliseconds(), 3)}`
  );
}

/** Token counts as the info panel prints them: 512, 6.0k, 2.6M. */
function compactTokens(n: number): string {
  if (n < 1000) return String(Math.round(n));
  if (n < 1_000_000) return `${(n / 1000).toFixed(1)}k`;
  return `${(n / 1_000_000).toFixed(1)}M`;
}

/** Durations as the TUI prints them: 7s, then 1m05s. */
function formatElapsed(ms: number): string {
  const total = Math.floor(ms / 1000);
  if (total < 60) return `${total}s`;
  return `${Math.floor(total / 60)}m${String(total % 60).padStart(2, '0')}s`;
}

/** Byte sizes as the status bar prints them: binary units, one decimal below 10. */
function compactBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  const units = ['KB', 'MB', 'GB'];
  let value = n / 1024;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return `${value >= 10 ? value.toFixed(0) : value.toFixed(1)} ${units[unit]}`;
}

function field(label: string, value = ''): HTMLElement {
  const node = el('div', 'field');
  node.append(el('span', 'dim', '↳ '), label);
  if (value) node.append(el('span', 'value', value));
  return node;
}

// Go highlighting with the TUI's colours (Chord's Monokai variant): keywords,
// namespace keywords and operators, strings, numbers, comments, and calls.
const GO_TOKENS =
  /(\/\/.*$)|("(?:[^"\\]|\\.)*")|\b(package|import)\b|\b(func|return|if|else|for|range|const|type|var|struct|nil|true|false|bool|string|error|int|uint8|iota)\b|\b(\d+)\b|([A-Za-z_]\w*)(?=\()|(:=|==|!=|&&|\|\||[=&*<>!])/g;
const GO_CLASSES = ['c', 's', 'ns', 'k', 'num', 'fn', 'op'];

function highlightGo(code: string): Node[] {
  const nodes: Node[] = [];
  let last = 0;
  for (const match of code.matchAll(GO_TOKENS)) {
    const index = match.index ?? 0;
    if (index > last) nodes.push(document.createTextNode(code.slice(last, index)));
    const group = match.slice(1).findIndex((part) => part !== undefined);
    nodes.push(el('span', `syn-${GO_CLASSES[group]}`, match[0]));
    last = index + match[0].length;
  }
  if (last < code.length) nodes.push(document.createTextNode(code.slice(last)));
  return nodes;
}

function el<K extends keyof HTMLElementTagNameMap>(tag: K, cls = '', text = ''): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  if (cls) node.className = cls;
  if (text) node.textContent = text;
  return node;
}

type Phase = 'connecting' | 'headers' | 'token' | 'streaming' | 'done' | 'executing';

/** An agent's latest model request, shown mid status bar. */
interface Request {
  phase: Phase;
  bytes: number;
  events: number;
  start: number;
  end?: number;
  /** When the tools this response called started running. */
  execStart?: number;
  /** TTFT this request waits for, in seconds. */
  ttft: number;
  /** Time skipped while replaying instantly, so jumps still show a duration. */
  skipped: number;
  /** Context sent with the request, in tokens. */
  input: number;
  /** Visible output generated so far, in tokens. */
  output: number;
}

/** Per-agent totals behind the TOKENS and TIME sections. */
interface Usage {
  input: number;
  cacheRead: number;
  output: number;
  think: number;
  calls: number;
  /** Tokens the previous request sent plus produced: the next request's cacheable prefix. */
  prefix: number;
  cost: number;
  modelMs: number;
  toolMs: number;
}

interface Waiter {
  remaining: number;
  resolve: () => void;
  reject: (err: Error) => void;
}

export class Player {
  private readonly root: HTMLElement;
  private readonly script: DemoScript;
  private readonly chapterStarts: number[];
  private readonly reduced = window.matchMedia('(prefers-reduced-motion: reduce)').matches;

  private readonly views: HTMLElement;
  private readonly typed: HTMLElement;
  private readonly keyHint: HTMLElement;
  private readonly agents: HTMLElement;
  private readonly agentsList: HTMLElement;
  private readonly agentsCount: HTMLElement;
  private readonly git: HTMLElement;
  private readonly gitStatus: HTMLElement;
  private readonly jobsSection: HTMLElement;
  private readonly jobsList: HTMLElement;
  private readonly jobsCount: HTMLElement;
  private readonly queue: HTMLElement;
  private readonly files: HTMLElement;
  private readonly filesList: HTMLElement;
  private readonly filesCount: HTMLElement;
  private readonly model: HTMLElement;
  private readonly tps: HTMLElement;
  private readonly ttft: HTMLElement;
  private readonly ctxText: HTMLElement;
  private readonly ctxBar: HTMLElement;
  private readonly tokens: HTMLElement;
  private readonly time: HTMLElement;
  private readonly timeToolsRow: HTMLElement;
  private readonly cacheRow: HTMLElement;
  private readonly ctxBytes: HTMLElement;
  private readonly ctxBytesRow: HTMLElement;
  private readonly msgs: HTMLElement;
  private readonly usageFields: Record<string, HTMLElement>;
  private readonly mode: HTMLElement;
  private readonly agentViewing: HTMLElement;
  private readonly agentName: HTMLElement;
  private readonly stream: HTMLElement;
  private readonly esc: HTMLElement;
  private readonly chapters: HTMLButtonElement[];
  private readonly toggle: HTMLButtonElement | null;
  private readonly expand: HTMLButtonElement | null;
  private readonly caret: HTMLElement;

  private gen = 0;
  private waiters: Waiter[] = [];
  private last = 0;
  private lastAreaCheck = -Infinity;
  private userPaused = false;
  private autoStarted = false;
  private manualIntent = false;
  private positiveArea = false;
  private documentHidden = document.visibilityState === 'hidden';
  private advancing = false;
  private instant = false;

  private viewEls = new Map<string, HTMLElement>();
  private cards = new Map<string, { view: string; mark: HTMLElement; meta: HTMLElement; body: HTMLElement }>();
  private agentRows = new Map<string, { row: HTMLElement; status: AgentStatus }>();
  private agentColors = new Map<string, string>();
  private cardSeq = new Map<string, number>();
  private focused = 'main';
  private clock = 0;
  private requests = new Map<string, Request>();
  private active: Request | null = null;
  private pendingTools = new Map<string, number>();
  private streamText = '';
  private context = new Map<string, number>();
  private jobs = new Map<string, { label: string; start: number; elapsed: HTMLElement; card: string }>();
  /** Finished jobs waiting for their agent's current request to end. */
  private queued = new Map<string, { id: string; label: string; seconds: number; output: string[] }[]>();
  private speed = new Map<string, { tps: number[]; ttft: number[] }>();
  private usage = new Map<string, Usage>();
  /** Messages in each agent's context: user input, each response, tool results, delivered notices. */
  private messages = new Map<string, number>();

  constructor(root: HTMLElement) {
    this.root = root;
    this.script = JSON.parse(root.dataset.script ?? '{}') as DemoScript;
    this.chapterStarts = this.script.steps.flatMap((s, i) => (s.t === 'chapter' ? [i] : []));
    const q = <T extends HTMLElement>(sel: string) => root.querySelector<T>(sel)!;
    this.views = q('[data-views]');
    this.typed = q('[data-typed]');
    this.keyHint = q('[data-keyhint]');
    this.agents = q('[data-agents]');
    this.agentsList = q('[data-agents-list]');
    this.agentsCount = q('[data-agents-count]');
    this.git = q('[data-git]');
    this.gitStatus = q('[data-git-status]');
    this.jobsSection = q('[data-jobs]');
    this.jobsList = q('[data-jobs-list]');
    this.jobsCount = q('[data-jobs-count]');
    this.queue = q('[data-queue]');
    this.files = q('[data-files]');
    this.filesList = q('[data-files-list]');
    this.filesCount = q('[data-files-count]');
    this.model = q('[data-model]');
    this.tps = q('[data-tps]');
    this.ttft = q('[data-ttft]');
    this.ctxText = q('[data-ctx]');
    this.ctxBar = q('[data-ctx-bar]');
    this.tokens = q('[data-tokens]');
    this.time = q('[data-time]');
    this.timeToolsRow = q('[data-time-tools-row]');
    this.cacheRow = q('[data-tok-cache-row]');
    this.ctxBytes = q('[data-ctx-bytes]');
    this.ctxBytesRow = q('[data-ctx-bytes-row]');
    this.msgs = q('[data-msgs]');
    this.usageFields = Object.fromEntries(
      ['tok-in', 'tok-out', 'tok-think', 'tok-cache', 'tok-calls', 'cost', 'time-model', 'time-tools'].map((key) => [
        key,
        q(`[data-${key}]`),
      ]),
    );
    this.mode = q('[data-mode]');
    this.agentViewing = q('[data-agent-viewing]');
    this.agentName = q('[data-agent-name]');
    this.stream = q('[data-stream]');
    this.esc = q('[data-esc]');
    this.chapters = [...root.querySelectorAll<HTMLButtonElement>('[data-chapter]')];
    this.toggle = root.querySelector<HTMLButtonElement>('[data-toggle]');
    this.expand = root.querySelector<HTMLButtonElement>('[data-expand]');
    this.caret = q('[data-caret]');

    q('[data-sid]').textContent = sessionID(new Date());
    this.chapters.forEach((button, n) =>
      button.addEventListener('click', () => {
        // A chapter click is explicit intent: it may start below the automatic
        // threshold, but it must not set the automatic-start latch.
        this.manualStart();
        this.jump(n);
      }),
    );
    this.toggle?.addEventListener('click', () => {
      this.userPaused = !this.userPaused;
      // Resuming after a deliberate pause is also explicit intent.
      if (!this.userPaused) this.manualStart();
      this.syncToggle();
      this.syncPlayback();
    });
    this.expand?.addEventListener('click', () => {
      const expanded = this.root.dataset.mobileExpanded !== 'true';
      this.root.dataset.mobileExpanded = String(expanded);
      this.expand?.setAttribute('aria-expanded', String(expanded));
      const label = expanded ? this.expand?.dataset.collapseLabel : this.expand?.dataset.expandLabel;
      this.expand?.setAttribute('aria-label', label ?? '');
      if (this.expand) this.expand.title = label ?? '';
    });
    if (this.reduced && this.toggle) this.toggle.hidden = true;

    // Start once the demo is meaningfully on screen, then keep playing while
    // any of it stays visible: pausing on a partial view reads as a stall.
    // Ratios arm the one-time start latch; actual overlap is checked separately
    // because an edge-adjacent target is intersecting with zero visible area.
    new IntersectionObserver(
      ([entry]) => {
        if (entry.intersectionRatio >= START_RATIO) this.autoStarted = true;
        // A ratio of 0 can mean the target merely touches the viewport edge;
        // only real overlap counts as visible.
        this.positiveArea = entry.intersectionRatio > 0 || this.intersectsViewport();
        this.syncPlayback();
      },
      { threshold: [0, START_RATIO] },
    ).observe(root);

    // Ratios alone can miss the edge-touching case, so recheck current geometry
    // on movement and periodically once a start permission exists.
    const recheckArea = () => {
      if (this.autoStarted || this.manualIntent) this.refreshGeometry();
    };
    window.addEventListener('scroll', recheckArea, { capture: true, passive: true });
    window.addEventListener('resize', recheckArea, { passive: true });
    document.addEventListener('visibilitychange', () => {
      this.documentHidden = document.visibilityState === 'hidden';
      this.positiveArea = this.intersectsViewport();
      this.syncPlayback();
    });
    requestAnimationFrame(this.tick);
    // Keep the focused view scrolled to its newest output after every change.
    new MutationObserver(() => this.followOutput()).observe(this.views, {
      childList: true,
      subtree: true,
      characterData: true,
    });

    this.syncPlayback();
    if (this.reduced) this.jump(this.chapterStarts.length - 1);
    else void this.play(0);
  }

  // --- clock ---------------------------------------------------------------

  private tick = (now: number) => {
    if ((this.autoStarted || this.manualIntent) && now - this.lastAreaCheck >= AREA_RECHECK_MS) {
      this.lastAreaCheck = now;
      this.refreshGeometry();
    }
    const dt = this.last ? Math.min(now - this.last, 100) : 0;
    this.last = now;
    const playing = this.advancing;
    if (playing) {
      this.clock += dt;
      if (this.requests.get(this.focused)?.phase !== 'done') this.renderStream();
      if (this.jobs.size) this.renderJobs();
    }
    if (playing && this.waiters.length) {
      const due: Waiter[] = [];
      for (const w of this.waiters) {
        w.remaining -= dt;
        if (w.remaining <= 0) due.push(w);
      }
      this.waiters = this.waiters.filter((w) => w.remaining > 0);
      due.forEach((w) => w.resolve());
    }
    requestAnimationFrame(this.tick);
  };

  private sleep(ms: number): Promise<void> {
    if (this.instant) {
      if (this.active) this.active.skipped += ms;
      return Promise.resolve();
    }
    return new Promise((resolve, reject) => this.waiters.push({ remaining: ms, resolve, reject }));
  }

  private cancelWaits() {
    const pending = this.waiters;
    this.waiters = [];
    pending.forEach((w) => w.reject(new Cancelled()));
  }

  private syncToggle() {
    if (!this.toggle) return;
    const label = this.userPaused ? this.toggle.dataset.playLabel : this.toggle.dataset.pauseLabel;
    this.toggle.setAttribute('aria-label', label ?? '');
    this.toggle.title = label ?? '';
    this.toggle.dataset.state = this.userPaused ? 'paused' : 'playing';
  }

  private canAdvance(): boolean {
    return (
      !this.reduced &&
      !this.userPaused &&
      !this.documentHidden &&
      this.positiveArea &&
      (this.autoStarted || this.manualIntent)
    );
  }

  /** One effective state drives the timeline, waiters, and the CSS caret. */
  private syncPlayback() {
    const advancing = this.canAdvance();
    if (advancing !== this.advancing) {
      this.advancing = advancing;
      // Drop the gap since the last frame so resuming consumes no frozen time.
      if (advancing) this.last = 0;
    }
    if (this.reduced) {
      this.caret.style.animation = 'none';
    } else {
      this.caret.style.animationPlayState = advancing ? 'running' : 'paused';
    }
  }

  private manualStart() {
    this.manualIntent = true;
    this.positiveArea = this.intersectsViewport();
    this.syncPlayback();
  }

  private refreshGeometry() {
    const positive = this.intersectsViewport();
    if (positive === this.positiveArea) return;
    this.positiveArea = positive;
    this.syncPlayback();
  }

  private intersectsViewport(): boolean {
    const rect = this.root.getBoundingClientRect();
    const width = document.documentElement.clientWidth || window.innerWidth;
    const height = document.documentElement.clientHeight || window.innerHeight;
    const visibleWidth = Math.min(rect.right, width) - Math.max(rect.left, 0);
    const visibleHeight = Math.min(rect.bottom, height) - Math.max(rect.top, 0);
    return visibleWidth > 0 && visibleHeight > 0;
  }

  // --- timeline ------------------------------------------------------------

  private jump(chapter: number) {
    if (this.reduced) {
      // Show the chapter's end state: run through it without animating.
      const end = this.chapterStarts[chapter + 1] ?? this.script.steps.length;
      void this.play(end, end);
      this.setChapter(chapter);
      return;
    }
    void this.play(this.chapterStarts[chapter]);
  }

  private async play(from: number, stop = this.script.steps.length) {
    const gen = ++this.gen;
    this.cancelWaits();
    this.reset();
    try {
      for (let i = 0; i < stop; i++) {
        this.instant = i < from;
        await this.exec(this.script.steps[i]);
        if (gen !== this.gen) return;
      }
      this.instant = false;
      if (this.reduced) return;
      await this.sleep(LOOP_PAUSE_MS);
      if (gen === this.gen) void this.play(0);
    } catch (err) {
      if (!(err instanceof Cancelled)) throw err;
    }
  }

  private reset() {
    this.views.replaceChildren();
    this.viewEls.clear();
    this.cards.clear();
    this.agentRows.clear();
    this.agentColors.clear();
    this.cardSeq.clear();
    this.agentsList.replaceChildren();
    this.filesList.replaceChildren();
    this.agents.hidden = true;
    this.git.hidden = !this.script.initialGit;
    this.gitStatus.textContent = this.script.initialGit ?? '';
    this.files.hidden = true;
    this.typed.textContent = '';
    this.keyHint.hidden = true;
    this.requests.clear();
    this.active = null;
    this.pendingTools.clear();
    this.context.clear();
    this.speed.clear();
    this.usage.clear();
    this.messages.clear();
    this.jobs.clear();
    this.queued.clear();
    this.jobsList.replaceChildren();
    this.jobsSection.hidden = true;
    this.renderQueue();
    this.setMode('INSERT');
    this.focused = 'main';
    this.renderFocusedUsage();
    this.renderStream();
    this.renderAgentName('main', 'builder');
    this.view('main').hidden = false;
  }

  private setChapter(n: number) {
    this.chapters.forEach((button, i) => button.setAttribute('aria-current', i === n ? 'step' : 'false'));
  }

  /** Opens a model request, or continues the open one for `more` steps. */
  private async request(view: string) {
    const open = this.requests.get(view);
    if (open && open.phase === 'streaming') return;
    const ttft = this.nextTTFT(view);
    const request: Request = {
      phase: 'connecting',
      bytes: 0,
      events: 0,
      start: this.clock,
      ttft,
      skipped: 0,
      input: this.contextOf(view),
      output: 0,
    };
    this.requests.set(view, request);
    this.active = request;
    this.addMessage(view);
    if (view === this.focused) this.renderCtx();
    this.renderStream();
    // Only the focused agent's waits are on screen; others wait off camera.
    if (view === this.focused) {
      await this.sleep(CONNECT_MS);
      request.phase = 'headers';
      this.renderStream();
      await this.sleep(Math.max(ttft * 1000 * HEADERS_SHARE - CONNECT_MS, 0));
      request.phase = 'token';
      this.received(view, OPEN_BYTES, 2);
      await this.sleep(ttft * 1000 * (1 - HEADERS_SHARE));
    } else {
      request.skipped += ttft * 1000;
      this.received(view, OPEN_BYTES, 2);
    }
    request.phase = 'streaming';
    this.renderStream();
  }

  private received(view: string, bytes: number, events = 1) {
    const request = this.requests.get(view);
    if (!request) return;
    request.bytes += bytes;
    request.events += events;
    if (view === this.focused) this.renderStream();
  }

  /** Records streamed text as `events` SSE deltas. */
  private streamed(view: string, text: string, events: number) {
    const bytes = utf8.encode(text).length;
    const request = this.requests.get(view);
    if (request) request.output += bytes / BYTES_PER_TOKEN;
    this.received(view, bytes + events * EVENT_BYTES, events);
  }

  /** Closes the response unless the next step continues it; called tools then run. */
  private finish(view: string, more?: boolean) {
    const request = this.requests.get(view);
    if (more || !request) return;
    this.received(view, CLOSE_BYTES, 1);
    request.end = this.clock;
    this.addSample(view, request.ttft);
    this.recordRequest(view, request);
    if (this.pendingTools.get(view)) {
      request.phase = 'executing';
      request.execStart = this.clock;
    } else {
      request.phase = 'done';
    }
    this.active = null;
    if (view === this.focused) this.renderStream();
  }

  private toolFinished(view: string) {
    const left = (this.pendingTools.get(view) ?? 1) - 1;
    this.pendingTools.set(view, left);
    const request = this.requests.get(view);
    if (left === 0 && request?.phase === 'executing') {
      this.usageOf(view).toolMs += this.clock - (request.execStart ?? this.clock);
      if (view === this.focused) this.renderUsage();
      request.phase = 'done';
      if (view === this.focused) this.renderStream();
    }
  }

  private async exec(step: Step) {
    switch (step.t) {
      case 'chapter':
        this.setChapter(step.n);
        return;
      case 'wait':
        return this.sleep(step.ms);
      case 'type':
        for (const ch of step.text) {
          this.typed.textContent += ch;
          await this.sleep(this.script.charMs);
        }
        return;
      case 'send': {
        const card = this.card('main', 'user', 'USER');
        const text = this.typed.textContent ?? '';
        card.append(el('p', 'prose', text));
        this.typed.textContent = '';
        this.setMode('NORMAL');
        this.addMessage('main');
        this.addCtx('main', 40 + text.length);
        return this.sleep(500);
      }
      case 'brief': {
        const card = this.card(step.view, 'user', 'USER');
        card.append(el('p', 'prose', step.text));
        this.addMessage(step.view);
        this.addCtx(step.view, 40 + step.text.length);
        return;
      }
      case 'say': {
        await this.request(step.view);
        const card = this.card(step.view, 'assistant', 'ASSISTANT');
        const p = card.appendChild(el('p', 'prose'));
        if (step.view === this.focused) {
          let i = 0;
          for (const ch of step.text) {
            p.textContent += ch;
            // Deltas arrive a few characters at a time.
            this.streamed(step.view, ch, i++ % 4 === 0 ? 1 : 0);
            await this.sleep(this.script.charMs);
          }
        } else {
          // Output in a view nobody is watching arrives whole, without holding
          // up the visible timeline.
          p.textContent = step.text;
          this.streamed(step.view, step.text, Math.ceil(step.text.length / 4));
        }
        this.finish(step.view, step.more);
        this.addCtx(step.view, 60 + step.text.length);
        return this.sleep(400);
      }
      case 'tool': {
        await this.request(step.view);
        this.toolCard(step.view, step.id, step.name, step.args, step.meta);
        this.streamed(step.view, `{"name":"${step.name}","arguments":"${step.args}"}`, 4);
        this.finish(step.view, step.more);
        this.addCtx(step.view, 120);
        return this.sleep(500);
      }
      case 'patch': {
        await this.request(step.view);
        const body = this.toolCard(step.view, step.id, 'apply_patch', step.file, '1 file');
        body.append(field('Requested patch:'));
        body.append(el('div', 'line dim', `*** ${step.op} File: ${step.file}`));
        for (const [kind, text] of step.lines) {
          const cls = kind === '+' ? 'add' : kind === '-' ? 'del' : kind === '@' ? 'hunk' : 'keep';
          const line = el('div', `line diff ${cls}`);
          line.append(el('span', 'sign', kind === '@' ? '@@' : kind));
          if (kind === '@') line.append(` ${text}`);
          else line.append(...highlightGo(text));
          body.append(line);
          // apply_patch input streams as argument deltas of a few tokens each.
          this.streamed(step.view, `${kind}${text}\n`, Math.ceil((text.length + 2) / 12));
          await this.sleep(LINE_MS);
        }
        this.finish(step.view, step.more);
        this.addCtx(step.view, 150 + step.lines.length * 18);
        return this.sleep(300);
      }
      case 'out': {
        const card = this.cards.get(step.id);
        if (!card) return;
        card.body.append(field('Output:'));
        for (const text of step.lines) card.body.append(el('div', 'line out', text));
        this.addCtx(card.view, step.lines.length * 40);
        return this.sleep(300);
      }
      case 'done': {
        const card = this.cards.get(step.id);
        if (!card) return;
        card.mark.textContent = '✓';
        card.mark.classList.add('ok');
        if (step.meta) card.meta.textContent = ` · ${step.meta}`;
        this.addMessage(card.view);
        this.addCtx(card.view, 180);
        this.toolFinished(card.view);
        return this.sleep(350);
      }
      case 'agent':
        this.setAgent(step.id, step.label, step.status, step.role);
        return this.sleep(200);
      case 'git':
        this.gitStatus.textContent = step.status;
        this.git.hidden = false;
        return;
      case 'focus': {
        this.keyHint.textContent = step.key === 'enter' ? 'enter ↠ open task' : 'Shift+Tab';
        this.keyHint.hidden = false;
        await this.sleep(700);
        this.viewEls.forEach((v, id) => (v.hidden = id !== step.view));
        this.view(step.view).hidden = false;
        this.focused = step.view;
        this.followOutput();
        this.renderAgentName(step.view, step.name);
        this.renderFocusedUsage();
        this.renderStream();
        this.renderQueue();
        this.agentRows.forEach((entry, id) => this.renderAgent(id, entry.row, entry.status));
        await this.sleep(500);
        this.keyHint.hidden = true;
        return;
      }
      case 'file': {
        this.files.hidden = false;
        const row = el('li');
        row.append(el('span', 'file', step.name));
        if (step.add) row.append(el('span', 'added', ` +${step.add}`));
        if (step.del) row.append(el('span', 'removed', ` -${step.del}`));
        this.filesList.append(row);
        this.filesCount.textContent = String(this.filesList.children.length);
        return this.sleep(250);
      }
      case 'job': {
        const card = this.cards.get(step.card);
        if (!card) return;
        card.body.append(field('Job: ', step.id));
        const row = el('li');
        const elapsed = el('span', 'elapsed', '0s');
        row.append(el('span', 'label', step.label), elapsed, el('span', 'stop', 'x'));
        this.jobsList.append(row);
        this.jobs.set(step.id, { label: step.label, start: this.clock, elapsed, card: step.card });
        this.renderJobs();
        return;
      }
      case 'jobDone': {
        const job = this.jobs.get(step.id);
        if (!job) return;
        const view = this.cards.get(job.card)?.view ?? 'main';
        job.elapsed.closest('li')?.remove();
        this.jobs.delete(step.id);
        this.renderJobs();
        const items = this.queued.get(view) ?? [];
        items.push({ id: step.id, label: job.label, seconds: Math.max(1, Math.round((this.clock - job.start) / 1000)), output: step.output });
        this.queued.set(view, items);
        this.renderQueue();
        return this.sleep(300);
      }
      case 'deliver': {
        for (const item of this.queued.get(step.view) ?? []) {
          const card = this.card(step.view, 'job', 'JOB RESULT');
          const head = el('div', 'line');
          head.append(el('span', 'mark ok', '✓'), ` ${item.id} · ${item.label}`, el('span', 'dim', ` · ⏱ ${item.seconds}s`));
          card.append(head);
          for (const text of item.output) card.append(el('div', 'line out', text));
          this.addMessage(step.view);
          this.addCtx(step.view, 80 + item.output.join('').length / 3);
        }
        this.queued.delete(step.view);
        this.renderQueue();
        return this.sleep(300);
      }
      case 'mail': {
        const card = this.card('main', 'mailbox', 'AGENT COMPLETE');
        card.append(field('From: ', step.from), field('Kind: ', 'completed'));
        card.append(el('p', 'prose nested', step.text));
        this.addMessage('main');
        this.addCtx('main', 120 + step.text.length);
        return this.sleep(300);
      }
      case 'mode':
        this.setMode(step.mode);
        return;
    }
  }

  // --- rendering -----------------------------------------------------------

  private renderJobs() {
    this.jobsSection.hidden = this.jobs.size === 0;
    this.jobsCount.textContent = String(this.jobs.size);
    for (const job of this.jobs.values()) {
      job.elapsed.textContent = `${Math.floor((this.clock - job.start) / 1000)}s`;
    }
  }

  // Queued messages for the focused agent, listed above the input as in the TUI.
  private renderQueue() {
    const items = this.queued.get(this.focused) ?? [];
    this.queue.textContent = items.map((item, i) => `  [mailbox ${i + 1}] ✓ ${item.id} · ${item.label} [waiting]`).join('\n');
  }

  private followOutput() {
    const view = this.viewEls.get(this.focused);
    if (view) view.scrollTop = view.scrollHeight;
  }

  private view(id: string): HTMLElement {
    let view = this.viewEls.get(id);
    if (!view) {
      view = el('div', 'view');
      view.hidden = id !== this.focused;
      this.viewEls.set(id, view);
      this.views.append(view);
    }
    return view;
  }

  // Every card in a view carries the view's next display number, as in the TUI.
  private card(viewId: string, kind: string, label: string): HTMLElement {
    const n = (this.cardSeq.get(viewId) ?? 0) + 1;
    this.cardSeq.set(viewId, n);
    const card = el('div', `card ${kind}`);
    card.append(el('span', 'badge', `${label} #${n}`));
    this.view(viewId).append(card);
    return card;
  }

  private toolCard(viewId: string, id: string, name: string, args: string, meta?: string): HTMLElement {
    const card = this.card(viewId, 'tool', 'TOOL CALL');
    const head = el('div', 'line');
    const mark = el('span', 'mark', '○');
    const metaEl = el('span', 'dim', meta ? ` · ${meta}` : '');
    head.append(mark, ' ', el('span', 'tname', name), ' ', el('span', 'args', args), metaEl);
    card.append(head);
    this.cards.set(id, { view: viewId, mark, meta: metaEl, body: card });
    this.pendingTools.set(viewId, (this.pendingTools.get(viewId) ?? 0) + 1);
    return card;
  }

  private setAgent(id: string, label: string, status: AgentStatus, role?: string) {
    let entry = this.agentRows.get(id);
    if (!entry) {
      const row = el('li');
      row.dataset.label = label;
      entry = { row, status };
      this.agentRows.set(id, entry);
      this.agentsList.append(row);
    }
    if (role && ROLE_COLOR[role]) {
      const color = ROLE_COLOR[role];
      entry.row.dataset.roleColor = color;
      this.agentColors.set(id, color);
    }
    entry.status = status;
    // Like the TUI, AGENTS appears only once a subagent exists.
    this.agents.hidden = this.agentRows.size < 2;
    this.renderAgent(id, entry.row, status);
    const done = [...this.agentRows].filter(([key, e]) => (key === 'main' ? e.status === 'idle' : e.status === 'done')).length;
    this.agentsCount.textContent = `${done}/${this.agentRows.size}`;
  }

  private renderAgent(id: string, row: HTMLElement, status: AgentStatus) {
    const focused = id === this.focused;
    row.style.color = row.dataset.roleColor ?? '';
    row.className = `${focused ? 'focused' : ''} ${status}`;
    row.textContent = `${focused ? '▸' : ' '} ${STATUS_MARK[status]} ${row.dataset.label}`;
  }

  private renderAgentName(view: string, name: string) {
    this.agentName.textContent = name;
    const color = this.agentColors.get(view) ?? '';
    this.agentViewing.style.color = color;
    this.agentName.style.color = color;
  }

  private addCtx(view: string, tokens: number) {
    this.context.set(view, this.contextOf(view) + tokens);
    if (view === this.focused) this.renderCtx();
  }

  private addMessage(view: string) {
    this.messages.set(view, (this.messages.get(view) ?? 0) + 1);
    if (view === this.focused) this.renderCtx();
  }

  private contextOf(view: string): number {
    return this.context.get(view) ?? CONTEXT_BASE[view] ?? SUBAGENT_CONTEXT_BASE;
  }

  private renderFocusedUsage() {
    this.model.textContent = this.focused === 'main' ? this.script.mainModel : this.script.subagentModel;
    this.renderSpeed();
    this.renderCtx();
    this.renderUsage();
  }

  private usageOf(view: string): Usage {
    let usage = this.usage.get(view);
    if (!usage) {
      usage = { input: 0, cacheRead: 0, output: 0, think: 0, calls: 0, prefix: 0, cost: 0, modelMs: 0, toolMs: 0 };
      this.usage.set(view, usage);
    }
    return usage;
  }

  private recordRequest(view: string, request: Request) {
    const usage = this.usageOf(view);
    const output = Math.round(request.output);
    const think = Math.round(output * THINK_RATIO);
    const cached = Math.floor(Math.min(request.input, usage.prefix) / CACHE_BLOCK) * CACHE_BLOCK;
    usage.prefix = request.input + output;
    usage.calls += 1;
    usage.input += request.input;
    usage.cacheRead += cached;
    usage.output += output;
    usage.think += think;
    usage.cost += (request.input - cached) * PRICE.input + cached * PRICE.cacheRead + (output + think) * PRICE.output;
    usage.modelMs += (request.end ?? this.clock) - request.start + request.skipped;
    if (view === this.focused) this.renderUsage();
  }

  // TOKENS and TIME as the TUI prints them; both stay hidden until the focused
  // agent has finished a request.
  private renderUsage() {
    const usage = this.usage.get(this.focused);
    this.tokens.hidden = this.time.hidden = !usage;
    if (!usage) return;
    const f = this.usageFields;
    f['tok-in'].textContent = compactTokens(usage.input);
    f['tok-out'].textContent = compactTokens(usage.output);
    f['tok-think'].textContent = compactTokens(usage.think);
    this.cacheRow.hidden = usage.cacheRead === 0;
    f['tok-cache'].textContent = `${compactTokens(usage.cacheRead)} (${Math.round((usage.cacheRead / usage.input) * 100)}%)`;
    f['tok-calls'].textContent = String(usage.calls);
    f['cost'].textContent = usage.cost.toFixed(4);
    // As in the TUI, each share divides by the sum of the buckets on display,
    // so a hidden Tools bucket leaves Model at 100%.
    const showTools = usage.toolMs >= 1000;
    const total = usage.modelMs + (showTools ? usage.toolMs : 0);
    const share = (ms: number) => `${formatElapsed(ms)} (${Math.round((ms / total) * 100)}%)`;
    f['time-model'].textContent = share(usage.modelMs);
    this.timeToolsRow.hidden = !showTools;
    f['time-tools'].textContent = share(usage.toolMs);
  }

  private speedOf(view: string) {
    return view === 'main' ? this.script.mainSpeed : this.script.subagentSpeed;
  }

  /** TTFT for the agent's next request; the request waits exactly this long. */
  private nextTTFT(view: string): number {
    const i = (this.speed.get(view)?.ttft.length ?? 0) % TTFT_JITTER.length;
    return this.speedOf(view).ttft + TTFT_JITTER[i];
  }

  private addSample(view: string, ttft: number) {
    const samples = this.speed.get(view) ?? { tps: [], ttft: [] };
    const i = samples.tps.length % TPS_JITTER.length;
    samples.tps.push(this.speedOf(view).tps * (1 + TPS_JITTER[i]));
    samples.ttft.push(ttft);
    this.speed.set(view, samples);
    if (view === this.focused) this.renderSpeed();
  }

  private renderSpeed() {
    const samples = this.speed.get(this.focused);
    const mean = (values: number[]) => values.reduce((a, b) => a + b, 0) / values.length;
    // Same formatting as the TUI: whole numbers from 10 up, otherwise one
    // decimal without a trailing ".0".
    const metric = (value: number) => (value >= 10 ? value.toFixed(0) : value.toFixed(1).replace(/\.0$/, ''));
    this.tps.hidden = this.ttft.hidden = !samples;
    if (!samples) return;
    this.tps.querySelector('b')!.textContent = metric(mean(samples.tps));
    this.ttft.querySelector('b')!.textContent = `${metric(mean(samples.ttft))}s`;
  }

  // Context counts only what the agent has sent: before its first request it
  // reads 0 (0%) with an empty gauge, and Bytes stays hidden.
  private renderCtx() {
    const tokens = this.requests.has(this.focused) ? this.contextOf(this.focused) : 0;
    const pct = (tokens / CONTEXT_WINDOW) * 100;
    const shownPct = tokens ? Math.max(1, Math.round(pct)) : 0;
    this.ctxText.textContent = tokens ? `${(tokens / 1000).toFixed(1)}k (${shownPct}%)` : '0 (0%)';
    const cells = 20;
    const filled = tokens ? Math.max(1, Math.round((pct / 100) * cells)) : 0;
    this.ctxBar.textContent = `[${'■'.repeat(filled)}${'□'.repeat(cells - filled)}]`;
    // Bytes estimates the context's size; one decimal, as bytefmt.Short prints it.
    const bytes = tokens * BYTES_PER_TOKEN;
    this.ctxBytesRow.hidden = bytes === 0;
    this.ctxBytes.textContent = bytes < 1024 ? `${bytes} B` : `${(bytes / 1024).toFixed(1)} KB`;
    this.msgs.textContent = String(this.messages.get(this.focused) ?? 0);
  }

  // Mirrors the status bar activity lane: a spinner while connecting, ◷ while
  // waiting for headers, ◌ while waiting for the first token, ↓ with transfer
  // stats while streaming (kept after the response ends), ⚙ while tools run.
  private renderStream() {
    const request = this.requests.get(this.focused);
    let text = '';
    if (request) {
      const since = (from: number) => `${Math.floor((this.clock - from + request.skipped) / 1000)}s`;
      const elapsed = request.end === undefined ? since(request.start) : `${Math.floor((request.end - request.start + request.skipped) / 1000)}s`;
      const transfer = `${compactBytes(request.bytes)} · ${request.events} ${request.events === 1 ? 'event' : 'events'}`;
      switch (request.phase) {
        case 'connecting':
          text = `${CONNECT_FRAMES[Math.floor(this.clock / CONNECT_FRAME_MS) % CONNECT_FRAMES.length]} ${elapsed}`;
          break;
        case 'headers':
          text = `◷ ${elapsed}`;
          break;
        case 'token':
          text = `◌ ${transfer} · ${elapsed}`;
          break;
        case 'streaming':
        case 'done':
          text = `↓ ${transfer} · ${elapsed}`;
          break;
        case 'executing':
          text = `⚙ ${Math.floor((this.clock - (request.execStart ?? this.clock)) / 1000)}s`;
          break;
      }
    }
    if (text !== this.streamText) this.stream.textContent = this.streamText = text;
  }

  private setMode(mode: 'INSERT' | 'NORMAL') {
    this.mode.textContent = mode;
    this.mode.dataset.mode = mode;
    // Esc leaves insert mode; in normal mode during a turn it cancels the turn.
    this.esc.textContent = mode === 'INSERT' ? 'normal mode' : 'cancel turn';
  }
}

for (const root of document.querySelectorAll<HTMLElement>('[data-terminal-demo]')) new Player(root);
