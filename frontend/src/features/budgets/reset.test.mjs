import assert from 'node:assert/strict';
import test from 'node:test';
import { alternativeAction, defaultReset, isSliding, resetInput, resetWindows } from './reset.ts';

const deadline = '2026-12-18T00:00:00+08:00';
const daily = { period: 'daily', mode: 'fixed', windowEnd: deadline, temporaryUntil: deadline };
const weekly = { period: 'weekly', mode: 'rolling', recurring: false, windowEnd: '2026-12-17T20:00:00+08:00', temporaryUntil: null };
const total = { period: 'total', mode: 'fixed', windowEnd: null, temporaryUntil: null };
const view = { revision: 7, windows: [daily, weekly, total] };

test('停用限额后可在高级设置清零历史用量，快捷入口仍只针对启用中的周期', () => {
  const paused = { ...weekly, limit: '0', settled: '12' };
  const active = { ...daily, limit: '40' };
  const tracked = { ...view, accountingStartedAt: '2026-12-01T00:00:00Z', windows: [active, paused] };
  assert.deepEqual(resetWindows(tracked), [active, paused]);
  assert.deepEqual(resetWindows(tracked, 'weekly'), []);
  assert.deepEqual(resetWindows(tracked, 'daily'), [active]);
  assert.deepEqual(resetWindows({ ...tracked, windows: [paused] }), [paused]);
  assert.deepEqual(resetWindows({ ...tracked, windows: [paused], accountingStartedAt: null }), []);
});

test('快捷重置默认只清零当前格，保留临时加额和原截止时间', () => {
  const input = resetInput(view, { daily: defaultReset(daily) }, 'op');
  assert.deepEqual(input.periods, ['daily']);
  assert.deepEqual(input.options, [
    { period: 'daily', mode: 'fixed', expectedEnd: deadline, action: 'clear', keepTemporary: true, temporaryUntil: deadline },
  ]);
  assert.equal(input.revision, 7);
  assert.equal(input.operationID, 'op');
  assert.equal(input.resetCycle, false);
});

test('多周期各自选策略，逐笔释放窗口没有统一刷新时间', () => {
  const choices = {
    weekly: { action: alternativeAction(weekly), keepTemporary: false },
    daily: { action: alternativeAction(daily), keepTemporary: false },
    total: undefined,
  };
  const input = resetInput(view, choices, 'op');
  assert.deepEqual(input.periods, ['daily', 'weekly']);
  assert.deepEqual(
    input.options.map((o) => [o.period, o.action, o.expectedEnd, o.keepTemporary]),
    [
      ['daily', 'skip', deadline, false],
      ['weekly', 'restart', null, false],
    ]
  );
  assert.equal(isSliding(weekly), true);
  const recurring = { ...weekly, recurring: true, windowEnd: deadline };
  assert.equal(isSliding(recurring), false);
  assert.equal(resetInput({ ...view, windows: [recurring] }, choices, 'op').options[0].expectedEnd, deadline);
});

test('自然周月只允许跳过一次，固定 5H 和滚动周期重新计时，总额只能清零', () => {
  for (const period of ['daily', 'weekly', 'monthly']) {
    assert.equal(alternativeAction({ period, mode: 'fixed' }), 'skip');
    assert.equal(alternativeAction({ period, mode: 'rolling' }), 'restart');
  }
  assert.equal(alternativeAction({ period: 'five_hour', mode: 'fixed' }), 'restart');
  assert.equal(alternativeAction(total), null);
  assert.deepEqual(defaultReset(total), { action: 'clear', keepTemporary: false });
});
