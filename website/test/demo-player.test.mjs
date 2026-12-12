// Focused browser-free harness for the landing demo's playback gate. It
// imports the real player through Node's type stripping and drives it with a
// minimal DOM, a fake IntersectionObserver, and a manual animation clock.
//
// Run: node --experimental-strip-types --test test/demo-player.test.mjs

import assert from 'node:assert/strict';
import test from 'node:test';

const VIEWPORT = { width: 1000, height: 800 };
const VISIBLE_RECT = { top: 100, bottom: 500, left: 0, right: VIEWPORT.width };
const EDGE_RECT = { top: VIEWPORT.height, bottom: VIEWPORT.height + 400, left: 0, right: VIEWPORT.width };

const SCRIPT = {
  charMs: 1,
  initialGit: 'main ↑1',
  mainModel: 'sample/main',
  subagentModel: 'sample/sub',
  mainSpeed: { tps: 10, ttft: 1 },
  subagentSpeed: { tps: 10, ttft: 1 },
  steps: [
    { t: 'chapter', n: 0 },
    { t: 'wait', ms: 100 },
    { t: 'chapter', n: 1 },
    { t: 'wait', ms: 200 },
  ],
};

class FakeElement {
  constructor(tag = 'div') {
    this.tagName = tag.toUpperCase();
    this.children = [];
    this.className = '';
    this.textContent = '';
    this.hidden = false;
    this.dataset = {};
    this.style = {};
    this.attributes = new Map();
    this.listeners = new Map();
    this.scrollTop = 0;
    this.scrollHeight = 0;
    this.rect = { ...VISIBLE_RECT };
    this.classList = { add() {}, remove() {}, toggle() {} };
  }

  append(...nodes) {
    this.children.push(...nodes);
  }

  appendChild(node) {
    this.children.push(node);
    return node;
  }

  replaceChildren(...nodes) {
    this.children = nodes;
  }

  setAttribute(name, value) {
    this.attributes.set(name, String(value));
  }

  getAttribute(name) {
    return this.attributes.get(name);
  }

  addEventListener(type, listener) {
    const listeners = this.listeners.get(type) ?? [];
    listeners.push(listener);
    this.listeners.set(type, listeners);
  }

  dispatchEvent(type, event = {}) {
    for (const listener of this.listeners.get(type) ?? []) listener(event);
  }

  querySelector(selector) {
    if (selector === 'b') {
      this.b ??= new FakeElement('b');
      return this.b;
    }
    return null;
  }

  querySelectorAll() {
    return [];
  }

  closest() {
    return null;
  }

  getBoundingClientRect() {
    return this.rect;
  }
}

function createRoot() {
  const nodes = new Map();
  const get = (selector) => {
    let node = nodes.get(selector);
    if (!node) {
      node = new FakeElement();
      if (selector === '[data-git]') node.hidden = true;
      nodes.set(selector, node);
    }
    return node;
  };
  const root = new FakeElement('div');
  root.dataset.script = JSON.stringify(SCRIPT);
  root.chapters = [new FakeElement('button'), new FakeElement('button')];
  root.querySelector = (selector) => get(selector);
  root.querySelectorAll = (selector) => (selector === '[data-chapter]' ? root.chapters : []);
  root.getBoundingClientRect = () => root.rect;
  const toggle = get('[data-toggle]');
  toggle.dataset.pauseLabel = 'Pause animation';
  toggle.dataset.playLabel = 'Play animation';
  toggle.dataset.state = 'playing';
  toggle.setAttribute('aria-label', 'Pause animation');
  return root;
}

class FakeIntersectionObserver {
  constructor(callback, options) {
    this.callback = callback;
    this.options = options;
    this.target = null;
    observers.push(this);
  }

  observe(target) {
    this.target = target;
  }

  disconnect() {}

  emit(ratio) {
    this.callback([{ intersectionRatio: ratio, isIntersecting: ratio > 0 }], this);
  }
}

class FakeMutationObserver {
  observe() {}
  disconnect() {}
}

const windowListeners = new Map();
const documentListeners = new Map();
const observers = [];
let rafCallbacks = [];

function listen(listeners, type, listener) {
  const entries = listeners.get(type) ?? [];
  entries.push(listener);
  listeners.set(type, entries);
}

function dispatch(listeners, type, event = {}) {
  for (const listener of listeners.get(type) ?? []) listener(event);
}

const window = {
  innerWidth: VIEWPORT.width,
  innerHeight: VIEWPORT.height,
  matchMedia: () => ({ matches: false }),
  addEventListener(type, listener) {
    listen(windowListeners, type, listener);
  },
  dispatchEvent(type, event) {
    dispatch(windowListeners, type, event);
  },
};

const document = {
  visibilityState: 'visible',
  documentElement: { clientWidth: VIEWPORT.width, clientHeight: VIEWPORT.height },
  querySelectorAll: () => [],
  createElement: (tag) => new FakeElement(tag),
  createTextNode: (text) => ({ textContent: text }),
  addEventListener(type, listener) {
    listen(documentListeners, type, listener);
  },
  dispatchEvent(type, event) {
    dispatch(documentListeners, type, event);
  },
};

globalThis.window = window;
globalThis.document = document;
globalThis.IntersectionObserver = FakeIntersectionObserver;
globalThis.MutationObserver = FakeMutationObserver;
globalThis.requestAnimationFrame = (callback) => {
  rafCallbacks.push(callback);
  return rafCallbacks.length;
};

const { Player } = await import('../src/components/landing/demo-player.ts');
const { demoScript } = await import('../src/components/landing/demo-script.ts');

function createPlayer({ reduced = false } = {}) {
  window.matchMedia = () => ({ matches: reduced });
  document.visibilityState = 'visible';
  windowListeners.clear();
  documentListeners.clear();
  observers.length = 0;
  rafCallbacks = [];
  const root = createRoot();
  const player = new Player(root);
  return {
    player,
    root,
    caret: root.querySelector('[data-caret]'),
    toggle: root.querySelector('[data-toggle]'),
    observer: observers.at(-1),
  };
}

function frame(now) {
  const callbacks = rafCallbacks;
  rafCallbacks = [];
  for (const callback of callbacks) callback(now);
}

const settle = () => new Promise((resolve) => setImmediate(resolve));

test('subagent rows retain role colours after completion', () => {
  const { player } = createPlayer();

  player.setAgent('main', 'builder', 'idle');
  player.setAgent('coder', 'Implement tests', 'running', 'coder');
  player.setAgent('reviewer', 'Review tests', 'running', 'reviewer');
  const coder = player.agentRows.get('coder').row;
  const reviewer = player.agentRows.get('reviewer').row;
  assert.equal(coder.style.color, '#5fd7ff');
  assert.equal(reviewer.style.color, '#5faf00');

  player.setAgent('coder', 'Implement tests', 'done', 'coder');
  player.setAgent('reviewer', 'Review tests', 'done', 'reviewer');
  assert.equal(coder.style.color, '#5fd7ff');
  assert.equal(reviewer.style.color, '#5faf00');
});

test('focused subagent colours the status bar and main agent stays default', async () => {
  const { player } = createPlayer();
  player.gen++;
  player.cancelWaits();
  player.instant = true;
  player.setAgent('main', 'builder', 'idle');
  player.setAgent('a1', 'Implement tests', 'running', 'coder');

  await player.exec({ t: 'focus', view: 'a1', name: 'coder' });
  assert.equal(player.agentName.textContent, 'coder');
  assert.equal(player.agentViewing.style.color, '#5fd7ff');
  assert.equal(player.agentName.style.color, '#5fd7ff');

  await player.exec({ t: 'focus', view: 'main', name: 'builder' });
  assert.equal(player.agentName.textContent, 'builder');
  assert.equal(player.agentViewing.style.color, '');
  assert.equal(player.agentName.style.color, '');
});

test('reset clears a subagent colour from the builder pill', async () => {
  const { player } = createPlayer();
  player.gen++;
  player.cancelWaits();
  player.instant = true;
  player.setAgent('main', 'builder', 'idle');
  player.setAgent('a1', 'Implement tests', 'running', 'coder');

  await player.exec({ t: 'focus', view: 'a1', name: 'coder' });
  assert.equal(player.agentViewing.style.color, '#5fd7ff');
  assert.equal(player.agentName.style.color, '#5fd7ff');

  player.reset();
  assert.equal(player.agentName.textContent, 'builder');
  assert.equal(player.agentViewing.style.color, '');
  assert.equal(player.agentName.style.color, '');
});

test('demo opens delegated tasks with Enter and cycles back with Shift+Tab', () => {
  for (const lang of ['en', 'zh']) {
    const focusSteps = demoScript(lang).steps.filter((step) => step.t === 'focus');
    assert.deepEqual(
      focusSteps.map((step) => [step.view, step.key]),
      [
        ['a1', 'enter'],
        ['main', 'shift-tab'],
        ['a2', 'enter'],
        ['main', 'shift-tab'],
      ],
    );
  }
});

test('reviewer delegation states the goal without prescribing the procedure', () => {
  for (const lang of ['en', 'zh']) {
    const steps = demoScript(lang).steps;
    const delegate = steps.find((step) => step.t === 'tool' && step.id === 'd2');
    const brief = steps.find((step) => step.t === 'brief' && step.view === 'a2');
    for (const text of [delegate.args, brief.text]) {
      assert.doesNotMatch(text, /go test|git status|git diff|第一步|第二步|run tests|运行测试|coder-1/i);
    }
    assert.match(brief.text, /uncommitted|未提交/);
    assert.match(brief.text, /cmd\/root\.go/);
    assert.match(brief.text, /internal\/output\/json\.go/);
    assert.match(brief.text, /internal\/output\/json_test\.go/);

    const report = steps.find((step) => step.t === 'mail' && step.from === 'coder-1');
    for (const file of ['cmd/root.go', 'internal/output/json.go', 'internal/output/json_test.go']) {
      assert.ok(report.text.includes(file), `coder report should mention ${file}`);
    }
  }
});

test('subagents complete before the builder receives their result', () => {
  for (const lang of ['en', 'zh']) {
    const steps = demoScript(lang).steps;
    for (const [view, id, from] of [
      ['a1', 'c1', 'coder-1'],
      ['a2', 'r1', 'reviewer-2'],
    ]) {
      const complete = steps.find((step) => step.t === 'tool' && step.id === id);
      const mail = steps.find((step) => step.t === 'mail' && step.from === from);
      assert.equal(complete.view, view);
      assert.equal(complete.name, 'complete');
      assert.ok(steps.indexOf(complete) < steps.indexOf(mail));
      assert.equal(mail.text, complete.args);
    }
  }
});

test('reviewer starts tests before inspecting Git status and the diff', async () => {
  const { player, root } = createPlayer();
  const steps = demoScript('en').steps;
  const findStep = (predicate) => steps.findIndex(predicate);
  const tests = findStep((step) => step.t === 'tool' && step.args === 'go test ./...');
  const status = findStep((step) => step.t === 'tool' && step.args === 'git status --short --branch');
  const diff = findStep((step) => step.t === 'tool' && step.args.startsWith('git diff --'));
  assert.ok(tests >= 0 && tests < status && status < diff, 'tests should start before review reads Git status and the diff');
  assert.ok(steps.some((step) => step.t === 'out' && step.id === 's2' && step.lines.some((line) => line.includes('WriteJSON'))));

  const gitStep = steps.find((step) => step.t === 'git' && step.status === 'main ↑1 !3');
  await player.exec(gitStep);
  assert.equal(root.querySelector('[data-git]').hidden, false);
  assert.equal(root.querySelector('[data-git-status]').textContent, 'main ↑1 !3');
});

test('git status tracks file changes as the coder makes them', () => {
  for (const lang of ['en', 'zh']) {
    const script = demoScript(lang);
    assert.equal(script.initialGit, 'main ↑1');
    for (const [file, status] of [
      ['root.go', 'main ↑1 !1'],
      ['json.go', 'main ↑1 !2'],
      ['json_test.go', 'main ↑1 !3'],
    ]) {
      const fileStep = script.steps.findIndex((step) => step.t === 'file' && step.name === file);
      const gitStep = script.steps.findIndex((step) => step.t === 'git' && step.status === status);
      assert.ok(fileStep >= 0 && gitStep > fileStep, `${file} should update Git before the next file change`);
    }
  }
});

test('reset restores the initial Git status', async () => {
  const { player, root } = createPlayer();
  const git = root.querySelector('[data-git]');
  const status = root.querySelector('[data-git-status]');

  await player.exec({ t: 'git', status: 'main ↑1 !3' });
  assert.equal(git.hidden, false);
  assert.equal(status.textContent, 'main ↑1 !3');

  player.reset();
  assert.equal(git.hidden, false);
  assert.equal(status.textContent, 'main ↑1');
});

test('reviewer queues test completion and delivers the card before the next request', async () => {
  const steps = demoScript('en').steps;
  const findStep = (predicate) => steps.findIndex(predicate);
  const read = findStep((step) => step.t === 'tool' && step.id === 's4');
  const jobDone = findStep((step) => step.t === 'jobDone' && step.id === 'job-1');
  const deliver = findStep((step) => step.t === 'deliver' && step.view === 'a2');
  const previousSay = steps.findLastIndex((step, i) => i < deliver && step.t === 'say' && step.view === 'a2');
  const complete = findStep((step) => step.t === 'tool' && step.id === 'r1');
  const mail = findStep((step) => step.t === 'mail' && step.from === 'reviewer-2');
  assert.ok(read >= 0 && read < jobDone && jobDone < previousSay, 'test completion should be queued after the file read and before the final review text');
  assert.ok(jobDone >= 0 && jobDone < deliver, 'test completion should be queued during review');
  assert.ok(deliver < complete && complete < mail, 'delivered result should precede completion and the builder notification');
  assert.notEqual(steps[previousSay].more, true, 'the review response should close before delivery');
  assert.equal(steps[complete].args, steps[mail].text, 'complete summary should be what the builder receives');

  const { player } = createPlayer();
  player.gen++;
  player.cancelWaits();
  player.instant = true;
  player.focused = 'a2';
  player.setAgent('a2', 'Review the change', 'running', 'reviewer');
  await player.exec({ t: 'tool', view: 'a2', id: 's3', name: 'shell', args: 'go test ./...', meta: 'background', more: true });
  await player.exec({ t: 'job', card: 's3', id: 'job-1', label: 'go test ./...' });
  await player.exec({ t: 'done', id: 's3' });
  await player.exec({ t: 'jobDone', id: 'job-1', output: ['ok   example.com/my-cli/internal/output  0.11s'] });
  assert.equal(player.queued.get('a2')?.length, 1);
  assert.match(player.queue.textContent, /\[mailbox 1\].*waiting/);
  const cardsBefore = player.view('a2').children.length;
  await player.exec({ t: 'deliver', view: 'a2' });
  assert.equal(player.queued.has('a2'), false);
  assert.equal(player.view('a2').children.length, cardsBefore + 1);
});

test('initial partial view without intent stays stopped', async () => {
  const { player, caret, observer } = createPlayer();
  observer.emit(0.2);
  await settle();

  frame(1000);
  frame(1016);

  assert.equal(player.clock, 0);
  assert.equal(player.autoStarted, false);
  assert.equal(player.waiters.length, 1);
  assert.equal(caret.style.animationPlayState, 'paused');
});

test('automatic start only at the 35% threshold', async () => {
  const { player, caret, observer } = createPlayer();
  observer.emit(0.34);
  await settle();

  frame(1000);
  frame(1016);
  assert.equal(player.clock, 0);
  assert.equal(player.autoStarted, false);
  assert.equal(caret.style.animationPlayState, 'paused');

  observer.emit(0.35);
  assert.equal(player.autoStarted, true);
  assert.equal(caret.style.animationPlayState, 'running');

  frame(1032);
  assert.equal(player.clock, 0);
  frame(1048);
  assert.equal(player.clock, 16);
});

test('pause then play at 20% counts as manual intent', async () => {
  const { player, caret, toggle, observer } = createPlayer();
  observer.emit(0.2);
  await settle();

  frame(1000);
  frame(1016);
  assert.equal(player.clock, 0);

  toggle.dispatchEvent('click');
  assert.equal(player.userPaused, true);

  toggle.dispatchEvent('click');
  assert.equal(player.userPaused, false);
  assert.equal(player.manualIntent, true);
  assert.equal(player.autoStarted, false);
  assert.equal(caret.style.animationPlayState, 'running');

  frame(1032);
  assert.equal(player.clock, 0);
  frame(1048);
  assert.equal(player.clock, 16);
});

test('manual chapter selection at 20% starts that chapter without arming auto-start', async () => {
  const { player, root, caret, observer } = createPlayer();
  observer.emit(0.2);
  await settle();

  frame(1000);
  frame(1016);
  assert.equal(player.clock, 0);

  root.chapters[1].dispatchEvent('click');
  await settle();

  assert.equal(player.autoStarted, false);
  assert.equal(player.manualIntent, true);
  assert.equal(root.chapters[0].getAttribute('aria-current'), 'false');
  assert.equal(root.chapters[1].getAttribute('aria-current'), 'step');
  assert.equal(caret.style.animationPlayState, 'running');

  frame(1032);
  assert.equal(player.clock, 0);
  frame(1048);
  assert.equal(player.clock, 16);
  assert.equal(player.autoStarted, false);
});

test('pause freezes timeline and caret, then play resumes both', async () => {
  const { player, caret, toggle, observer } = createPlayer();
  observer.emit(0.35);
  await settle();

  frame(1000);
  frame(1016);
  assert.equal(player.clock, 16);
  const remaining = player.waiters[0].remaining;

  toggle.dispatchEvent('click');
  assert.equal(player.userPaused, true);
  assert.equal(toggle.dataset.state, 'paused');
  assert.equal(toggle.getAttribute('aria-label'), 'Play animation');
  assert.equal(caret.style.animationPlayState, 'paused');

  frame(1032);
  frame(1048);
  assert.equal(player.clock, 16);
  assert.equal(player.waiters[0].remaining, remaining);

  toggle.dispatchEvent('click');
  assert.equal(player.userPaused, false);
  assert.equal(player.manualIntent, true);
  assert.equal(toggle.dataset.state, 'playing');
  assert.equal(toggle.getAttribute('aria-label'), 'Pause animation');
  assert.equal(caret.style.animationPlayState, 'running');

  frame(1064);
  assert.equal(player.clock, 16);
  frame(1080);
  assert.equal(player.clock, 32);
  assert.ok(player.waiters[0].remaining < remaining);
});

test('selecting a chapter while user-paused repositions content but keeps the pause', async () => {
  const { player, root, caret, toggle, observer } = createPlayer();
  observer.emit(0.35);
  await settle();
  frame(1000);
  frame(1016);

  toggle.dispatchEvent('click');
  const pausedAt = player.clock;
  root.chapters[1].dispatchEvent('click');
  await settle();

  assert.equal(player.userPaused, true);
  assert.equal(player.manualIntent, true);
  assert.equal(caret.style.animationPlayState, 'paused');
  assert.equal(root.chapters[1].getAttribute('aria-current'), 'step');

  frame(1032);
  frame(1048);
  assert.equal(player.clock, pausedAt);

  toggle.dispatchEvent('click');
  assert.equal(caret.style.animationPlayState, 'running');
  frame(1064);
  frame(1080);
  assert.ok(player.clock > pausedAt);
});

test('manual intent freezes at zero visible area and resumes with positive area', async () => {
  const { player, root, caret, observer } = createPlayer();
  observer.emit(0.2);
  await settle();
  root.chapters[1].dispatchEvent('click');
  await settle();

  frame(1000);
  frame(1016);
  assert.equal(player.clock, 16);

  root.rect = { ...EDGE_RECT };
  observer.emit(0);
  assert.equal(player.positiveArea, false);
  assert.equal(caret.style.animationPlayState, 'paused');

  frame(1032);
  frame(1048);
  assert.equal(player.clock, 16);

  root.rect = { ...VISIBLE_RECT };
  observer.emit(0.2);
  assert.equal(player.positiveArea, true);
  assert.equal(caret.style.animationPlayState, 'running');

  frame(1064);
  assert.equal(player.clock, 16);
  frame(1080);
  assert.equal(player.clock, 32);
});

test('a hidden document freezes without consuming hidden time', async () => {
  const { player, caret, toggle, observer } = createPlayer();
  observer.emit(0.35);
  await settle();
  frame(1000);
  frame(1016);
  assert.equal(player.clock, 16);

  document.visibilityState = 'hidden';
  document.dispatchEvent('visibilitychange');
  assert.equal(player.documentHidden, true);
  assert.equal(caret.style.animationPlayState, 'paused');
  assert.equal(toggle.dataset.state, 'playing');
  assert.equal(toggle.getAttribute('aria-label'), 'Pause animation');

  frame(5000);
  assert.equal(player.clock, 16);

  document.visibilityState = 'visible';
  document.dispatchEvent('visibilitychange');
  assert.equal(player.documentHidden, false);
  assert.equal(caret.style.animationPlayState, 'running');

  frame(5016);
  assert.equal(player.clock, 16);
  frame(5032);
  assert.equal(player.clock, 32);
});

test('ratio .1 to edge-touch with no new IO entry freezes at zero area', async () => {
  const { player, root, caret, observer } = createPlayer();
  observer.emit(0.2);
  await settle();
  root.chapters[1].dispatchEvent('click');
  await settle();
  observer.emit(0.1);

  frame(1000);
  frame(1016);
  assert.equal(player.clock, 16);

  // The observer stays silent as the target merely touches the viewport edge.
  root.rect = { ...EDGE_RECT };
  frame(1300);
  assert.equal(player.positiveArea, false);
  assert.equal(caret.style.animationPlayState, 'paused');
  assert.equal(player.clock, 16);

  frame(1316);
  assert.equal(player.clock, 16);

  root.rect = { ...VISIBLE_RECT };
  frame(1600);
  assert.equal(caret.style.animationPlayState, 'running');
  assert.equal(player.clock, 16);
  frame(1616);
  assert.equal(player.clock, 32);
});

test('reduced motion stays static with a hidden toggle and no caret animation', async () => {
  const { player, root, caret, toggle, observer } = createPlayer({ reduced: true });
  await settle();
  observer.emit(0.35);

  assert.equal(toggle.hidden, true);
  assert.equal(caret.style.animation, 'none');
  assert.equal(root.chapters.at(-1).getAttribute('aria-current'), 'step');
  assert.equal(player.advancing, false);
  assert.equal(player.clock, 0);

  frame(1000);
  frame(1016);
  assert.equal(player.clock, 0);
});

test('mobile demo expansion toggles the info panel state accessibly', () => {
  const { root } = createPlayer();
  const expand = root.querySelector('[data-expand]');

  expand.dataset.expandLabel = 'Expand demo';
  expand.dataset.collapseLabel = 'Collapse demo';
  expand.dispatchEvent('click');
  assert.equal(root.dataset.mobileExpanded, 'true');
  assert.equal(expand.getAttribute('aria-expanded'), 'true');
  assert.equal(expand.getAttribute('aria-label'), 'Collapse demo');

  expand.dispatchEvent('click');
  assert.equal(root.dataset.mobileExpanded, 'false');
  assert.equal(expand.getAttribute('aria-expanded'), 'false');
  assert.equal(expand.getAttribute('aria-label'), 'Expand demo');
});
