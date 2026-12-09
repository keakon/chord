// Homepage benchmark data. Every value and multiplier is copied from the tables
// under "Measured results" in docs/performance.md and docs/performance_CN.md;
// update all three together. Multipliers stay as published because they are
// computed from unrounded estimates. Bar lengths are derived from `seconds`,
// `cny`, and `mb`.

export interface TaskRun {
  harness: string;
  time: string;
  seconds: number;
  timeRatio?: string;
  usd: string;
  cny: number;
  costRatio?: string;
  chord?: boolean;
}

export const taskRuns: TaskRun[] = [
  { harness: 'Chord 0.8.1', time: '6m37s', seconds: 397, usd: '$0.052', cny: 0.348, chord: true },
  { harness: 'deepseek-harness 0.1.5-rc.1', time: '9m50s', seconds: 590, timeRatio: '1.49×', usd: '$0.079', cny: 0.527, costRatio: '1.51×' },
  { harness: 'pi 0.85.1', time: '10m22s', seconds: 622, timeRatio: '1.57×', usd: '$0.086', cny: 0.576, costRatio: '1.65×' },
  { harness: 'codex 0.154.0', time: '17m01s', seconds: 1021, timeRatio: '2.57×', usd: '$0.139', cny: 0.929, costRatio: '2.67×' },
  { harness: 'mini-swe-agent 2.4.6', time: '18m29s', seconds: 1109, timeRatio: '2.79×', usd: '$0.125', cny: 0.835, costRatio: '2.40×' },
  { harness: 'claude code 2.1.272', time: '22m25s', seconds: 1345, timeRatio: '3.39×', usd: '$0.166', cny: 1.104, costRatio: '3.17×' },
];

export interface MemoryRun {
  harness: string;
  mb: number;
  chord?: boolean;
}

/** Memory after loading 200 messages. */
export const memoryRuns: MemoryRun[] = [
  { harness: 'Chord 0.8.1', mb: 39, chord: true },
  { harness: 'codex 0.154.0', mb: 47 },
  { harness: 'claude code 2.1.273', mb: 216 },
];
