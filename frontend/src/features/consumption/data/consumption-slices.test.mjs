import { QueryClient } from '@tanstack/react-query';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';

const source = ts.transpileModule(readFileSync(new URL('./consumption-slices.ts', import.meta.url), 'utf8'), {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
}).outputText;
const { combineConsumptionSlices, getCachedConsumptionRange, reportingMidnight, loadConsumptionSlices } = await import(
  `data:text/javascript;base64,${Buffer.from(source).toString('base64')}`
);
const metric = (overrides = {}) => ({
  ...Object.fromEntries(
    [
      'requestCount',
      'totalTokens',
      'totalCost',
      'unpricedRequestCount',
      'pricedRequestCount',
      'tokenPricedRequestCount',
      'speedSampleCount',
      'cacheRequests',
      'cacheReadTokens',
      'cacheInputTokens',
      'cacheCreationCost',
      'pricedCost',
      'tokenPricedCost',
      'pricedTokens',
      'successCount',
      'outcomeCount',
      'firstTokenSum',
      'firstTokenCount',
      'speedSum',
      'coefficientSamples',
      'coefficientEligible',
      'coefficientTheoretical',
      'coefficientObserved',
    ].map((k) => [k, 0])
  ),
  cacheHitRate: null,
  billedCost: null,
  channelCost: null,
  successRate: null,
  avgFirstTokenMs: null,
  avgTokensPerSecond: null,
  avgCostPerRequest: null,
  avgCostPerMillionTokens: null,
  cacheCoefficient: null,
  ...overrides,
});
const day = (date, metrics) => ({
  revision: date,
  cacheSamples: [],
  performanceSamples: [],
  entries: [{ id: '1', name: '测试', metrics, models: [{ model: 'model-a', metrics: { ...metrics } }] }],
  generatedAt: new Date().toISOString(),
  rangeStart: `${date}T00:00:00.000Z`,
  rangeEnd: new Date(Date.parse(`${date}T00:00:00Z`) + 86400000).toISOString(),
  timezone: 'UTC',
  currencyCode: 'USD',
});

test('模型费用并列时，按与服务端一致的模型名称顺序取前 N 名', () => {
  const fixture = day('2026-11-01', metric({ totalCost: 1 }));
  fixture.entries = ['model-2', 'model-10'].map(name => ({ id: name, name, metrics: metric({ totalCost: 1 }), models: [] }));
  const result = combineConsumptionSlices([fixture], fixture, { metric: 'COST', dimension: 'MODEL' });
  assert.deepEqual(result.entries.map(entry => entry.name), ['model-10', 'model-2']);
});

test('合并使用真实样本分子分母并保留未计价和模型', () => {
  const a = day(
    '2026-11-01',
    metric({
      requestCount: 10,
      totalCost: 20,
      channelCost: 8,
      pricedCost: 20,
      pricedRequestCount: 10,
      speedSum: 1000,
      speedSampleCount: 10,
      cacheReadTokens: 50,
      cacheInputTokens: 100,
      cacheRequests: 1,
    })
  );
  const b = day(
    '2026-11-02',
    metric({
      requestCount: 2,
      totalCost: 1,
      channelCost: 0.5,
      pricedCost: 1,
      pricedRequestCount: 1,
      unpricedRequestCount: 1,
      speedSum: 10,
      speedSampleCount: 1,
      cacheReadTokens: 20,
      cacheInputTokens: 100,
      cacheRequests: 1,
    })
  );
  const before = JSON.stringify([a, b]);
  const result = combineConsumptionSlices([a, b], { ...a, rangeEnd: b.rangeEnd }, { metric: 'COST', dimension: 'API_KEY_GROUP' });
  const m = result.entries[0].metrics;
  assert.equal(m.requestCount, 12);
  assert.equal(m.channelCost, 8.5);
  assert.equal(result.entries[0].models[0].metrics.channelCost, 8.5);
  assert.equal(m.avgCostPerRequest, 21 / 11);
  assert.equal(m.avgTokensPerSecond, 1010 / 11);
  assert.equal(m.cacheHitRate, 0.35);
  assert.equal(m.unpricedRequestCount, 1);
  assert.equal(result.entries[0].models.length, 1);
  assert.equal(JSON.stringify([a, b]), before);
});

test('系统自然日覆盖夏令时和半小时时区', () => {
  assert.equal(reportingMidnight('2018-11-04', 'America/Sao_Paulo'), '2018-11-04T03:00:00.000Z');
  assert.equal(reportingMidnight('2026-03-08', 'America/New_York'), '2026-03-08T05:00:00.000Z');
  assert.equal(reportingMidnight('2026-03-09', 'America/New_York'), '2026-03-09T04:00:00.000Z');
  assert.equal(reportingMidnight('2026-11-13', 'Asia/Kolkata'), '2026-11-12T18:30:00.000Z');
});

test('渠道速度样本到达次序不同，显示的平均速度和并列名次仍一致', () => {
  const d = day('2026-11-01', metric());
  const speeds = { a: 40.1, b: 40.1, c: 100.4 };
  d.entries = ['2', '1'].map(id => ({ id, name: id, metrics: metric(), models: Object.keys(speeds).map(model => ({ model, metrics: metric() })) }));
  for (const [id, order] of [['2', 'cab'], ['1', 'abc']]) {
    for (const model of order) d.performanceSamples.push({ channelID: id, model, metrics: metric({ speedSum: speeds[model], speedSampleCount: 1 }) });
  }
  const ranking = combineConsumptionSlices([d], d, { dimension: 'CHANNEL', metric: 'COST' });
  assert.deepEqual(ranking.entries.map(e => e.metrics.avgTokensPerSecond), Array(2).fill((speeds.a + speeds.b + speeds.c) / 3));
});

test('导出保留午夜调钟时服务端返回的每个日期版本', async () => {
  const client = new QueryClient();
  const key = ['midnight-transition'];
  const filter = { period: 'CUSTOM', startDate: '2018-11-03', endDate: '2018-11-06', dimension: 'CHANNEL', metric: 'COST' };
  const starts = ['2018-11-03T03:00:00Z', '2018-11-04T02:00:00Z', '2018-11-05T01:00:00Z', '2018-11-06T01:00:00Z'];
  const slices = starts.map((rangeStart, i) => ({
    ...day('2018-11-03', metric({ totalCost: i + 1 })), revision: String(i + 1), rangeStart,
  }));
  const states = slices.map(d => ({ start: d.rangeStart, revision: d.revision }));
  const result = await loadConsumptionSlices(client, key, filter, async () => ({
    days: states, slices, pending: false, next: null, resolvedAt: '2018-11-10T12:00:00Z',
    rangeStart: starts[0], rangeEnd: '2018-11-07T02:00:00Z', timezone: 'America/Sao_Paulo', currencyCode: 'USD',
  }), new AbortController().signal);
  assert.deepEqual(result.dayRevisions, Object.fromEntries(starts.map((start, i) => [start, String(i + 1)])));
  assert.equal(result.entries[0].metrics.totalCost, 10);
  assert.equal(getCachedConsumptionRange(client, key, { ...filter, startDate: '2018-11-05', endDate: '2018-11-05' }), null);
  assert.equal(getCachedConsumptionRange(client, key, { ...filter, endDate: '2018-11-03' }), null);
  client.clear();
});

test('渠道榜按跨日计费金额排列，保留显式零和缺价', () => {
  const build = (date, values) => {
    const result = day(date, metric());
    result.entries = values.map(([id, supply, billedCost]) => ({
      id, name: id, metrics: metric({ totalCost: supply, billedCost }),
      models: [{ model: 'demo', metrics: metric({ totalCost: supply, billedCost }) }],
    }));
    return result;
  };
  const first = build('2026-11-01', [['a', 2, 3], ['b', 4, 6], ['c', 8, 0], ['d', 9, null]]);
  const second = build('2026-11-02', [['a', 2, 5], ['b', 1, null]]);
  const result = combineConsumptionSlices([first, second], first, { dimension: 'CHANNEL', metric: 'COST' });
  assert.deepEqual(result.entries.map(e => [e.id, e.metrics.billedCost, e.metrics.totalCost, e.models[0].metrics.billedCost]),
    [['a', 8, 4, 8], ['b', 6, 5, 6], ['c', 0, 8, 0], ['d', null, 9, null]]);
});

test('月数据覆盖的历史范围直接复用，刷新失败不交付部分总额', async () => {
  const client = new QueryClient();
  const key = ['test-days'];
  let calls = 0;
  const d1 = day('2026-11-01', metric({ totalCost: 1 })),
    d2 = day('2026-11-02', metric({ totalCost: 2 }));
  const metadata = { rangeStart: d1.rangeStart, rangeEnd: d2.rangeEnd, timezone: 'UTC', currencyCode: 'USD' };
  const fetchPage = async (after, known, asOf, verify) => {
    calls++;
    const d = after ? d2 : d1;
    return {
      ...metadata,
      resolvedAt: '2026-11-13T00:00:00Z',
      pending: false,
      days: [{ start: d.rangeStart, revision: d.revision }],
      slices: verify ? [] : [d],
      next: verify || after ? null : d2.rangeStart,
    };
  };
  const filter = { period: 'CUSTOM', startDate: '2026-11-01', endDate: '2026-11-02', dimension: 'API_KEY_GROUP', metric: 'COST' };
  const result = await loadConsumptionSlices(client, key, filter, fetchPage, new AbortController().signal);
  assert.equal(result.entries[0].metrics.totalCost, 3);
  assert.equal(calls, 3);
  const cached = getCachedConsumptionRange(client, key, { ...filter, endDate: '2026-11-01' });
  const reused = combineConsumptionSlices(cached.days, cached.metadata, filter);
  assert.equal(reused.entries[0].metrics.totalCost, 1);
  await assert.rejects(
    loadConsumptionSlices(
      client,
      ['failure'],
      filter,
      async (after) => {
        if (after) throw Error('timeout');
        return {
          ...metadata,
          resolvedAt: '2026-11-13T00:00:00Z',
          pending: false,
          days: [{ start: d1.rangeStart, revision: d1.revision }],
          slices: [d1],
          next: d2.rangeStart,
        };
      },
      new AbortController().signal
    ),
    /timeout/
  );
  client.clear();
});

test('缓存系数合并原始样本后再应用整数阈值', () => {
  const m = metric({ coefficientSamples: 20, coefficientEligible: 20, coefficientTheoretical: 10000, coefficientObserved: 5000 });
  const a = day('2026-11-01', m),
    b = day('2026-11-02', m);
  for (const d of [a, b])
    d.cacheSamples = [{ channelID: '1', model: 'model-a', samples: 20, eligible: 20, theoretical: 10000, observed: 5000 }];
  const result = combineConsumptionSlices([a, b], a, { metric: 'CACHE', dimension: 'CHANNEL' });
  assert.equal(result.entries[0].metrics.cacheCoefficient, 3000);
});

test('跨日保留当天没有可见缓存行的窗口样本', () => {
  const a = day('2026-11-01', metric());
  a.entries = [];
  a.cacheSamples = [{ channelID: '1', model: 'model-a', samples: 10, eligible: 10, theoretical: 10000, observed: 0 }];
  const b = day('2026-11-02', metric({ requestCount: 1, totalCost: 2, cacheRequests: 1 }));
  b.cacheSamples = [{ channelID: '1', model: 'model-a', samples: 1, eligible: 1, theoretical: 1000, observed: 1000 }];
  const result = combineConsumptionSlices([a, b], b, { metric: 'CACHE', dimension: 'CHANNEL' });
  assert.equal(result.entries[0].metrics.coefficientSamples, 11);
  assert.equal(result.entries[0].metrics.cacheCoefficient, 272);
  assert.equal(result.entries[0].models[0].metrics.cacheCoefficient, 272);
  assert.equal(result.entries[0].metrics.totalCost, 2);
});

test('版本未变化不重复下载，分页间修正后重新组合完整结果', async () => {
  const client = new QueryClient();
  const key = ['consumptionDays', 'manifest'];
  let revision = 'old',
    checked = 0,
    downloads = 0;
  const filter = { period: 'CUSTOM', startDate: '2026-11-01', endDate: '2026-11-02', dimension: 'API_KEY_GROUP', metric: 'COST' };
  const fetchPage = async (after, known = [], asOf, verify) => {
    if (verify) {
      checked++;
      if (checked === 1) {
        revision = 'new';
        return { pending: true };
      }
      return { pending: false };
    }
    const date = after ? '2026-11-02' : '2026-11-01';
    const d = day(date, metric({ totalCost: revision === 'old' ? 1 : 2 }));
    d.revision = revision;
    const unchanged = known.some((k) => k.start === d.rangeStart && k.revision === d.revision);
    if (!unchanged) downloads++;
    return {
      rangeStart: '2026-11-01T00:00:00.000Z',
      rangeEnd: '2026-11-03T00:00:00.000Z',
      timezone: 'UTC',
      currencyCode: 'USD',
      resolvedAt: '2026-11-13T00:00:00Z',
      pending: false,
      days: [{ start: d.rangeStart, revision }],
      slices: unchanged ? [] : [d],
      next: after ? null : '2026-11-02T00:00:00.000Z',
    };
  };
  const result = await loadConsumptionSlices(client, key, filter, fetchPage, new AbortController().signal);
  assert.equal(result.entries[0].metrics.totalCost, 4);
  assert.equal(downloads, 4);
  await loadConsumptionSlices(client, key, filter, fetchPage, new AbortController().signal);
  assert.equal(downloads, 4, '仅验证已有版本，不重传日期载荷');
  client.clear();
});

test('取消待生成读取不启动后续轮询', async () => {
  const client = new QueryClient();
  const controller = new AbortController();
  let calls = 0;
  await assert.rejects(
    loadConsumptionSlices(
      client,
      ['consumptionDays', 'cancel'],
      { period: 'TODAY' },
      async () => {
        calls++;
        controller.abort();
        return { pending: true };
      },
      controller.signal
    )
  );
  assert.equal(calls, 1);
  client.clear();
});

test('历史缓存刷新只发送目标范围版本，核对后保留本地复用', async () => {
  const client = new QueryClient();
  const key = ['consumptionDays', 'range'];
  const days = {};
  for (let i = 0; i < 65; i++) {
    const date = new Date(Date.parse('2026-09-01T00:00:00Z') + i * 86400000).toISOString().slice(0, 10);
    days[date] = { ...day(date, metric({ totalCost: 1 })), generatedAt: '2026-09-01T00:00:00Z' };
  }
  client.setQueryData(key, { timezone: 'UTC', currencyCode: 'USD', days });
  const filter = { period: 'CUSTOM', startDate: '2026-11-01', endDate: '2026-11-02', dimension: 'API_KEY', metric: 'COST' };
  const fetchPage = async (after, known, asOf, verify) => {
    if (verify) return { pending: false };
    assert.deepEqual(
      known.map((d) => d.start.slice(0, 10)),
      ['2026-11-01', '2026-11-02']
    );
    return {
      rangeStart: days['2026-11-01'].rangeStart,
      rangeEnd: days['2026-11-02'].rangeEnd,
      timezone: 'UTC',
      currencyCode: 'USD',
      resolvedAt: new Date().toISOString(),
      pending: false,
      days: known,
      slices: [],
      next: null,
    };
  };
  const loaded = await loadConsumptionSlices(client, key, filter, fetchPage, new AbortController().signal);
  assert.equal(loaded.entries[0].metrics.totalCost, 2);
  const cached = getCachedConsumptionRange(client, key, { ...filter, endDate: '2026-11-01' });
  const reused = combineConsumptionSlices(cached.days, cached.metadata, filter);
  assert.equal(reused.entries[0].metrics.totalCost, 1);
  client.clear();
});

test('全范围核对失败不把未验证日期写入共享缓存', async () => {
  const client = new QueryClient();
  const key = ['consumptionDays', 'unverified'];
  const d = day('2026-11-01', metric({ totalCost: 1 }));
  const filter = { period: 'CUSTOM', startDate: '2026-11-01', endDate: '2026-11-02', dimension: 'API_KEY', metric: 'COST' };
  await assert.rejects(
    loadConsumptionSlices(
      client,
      key,
      filter,
      async (after, known, asOf, verify) =>
        verify
          ? { pending: true }
          : {
              ...d,
              resolvedAt: new Date().toISOString(),
              days: after ? [] : [{ start: d.rangeStart, revision: d.revision }],
              slices: after ? [] : [d],
              next: after ? null : '2026-11-02T00:00:00.000Z',
              pending: false,
            },
      new AbortController().signal
    ),
    /统计数据/
  );
  assert.equal(client.getQueryData(key), undefined);
  client.clear();
});

test('多日刷新只轮询未完成日期，最后核对所有日期', async () => {
  const client = new QueryClient();
  const a = day('2026-11-01', metric({ totalCost: 1 }));
  const b = day('2026-11-02', metric({ totalCost: 2 }));
  const state = (d) => ({ start: d.rangeStart, revision: d.revision });
  const meta = { rangeStart: a.rangeStart, rangeEnd: b.rangeEnd, timezone: 'UTC', currencyCode: 'USD', next: null, resolvedAt: b.rangeEnd };
  const result = await loadConsumptionSlices(client, ['consumptionDays', 'pending-only'],
    { period: 'CUSTOM', startDate: '2026-11-01', endDate: '2026-11-02', dimension: 'API_KEY', metric: 'COST' },
    async (_after, known, _asOf, verify, pendingDates) => {
      if (verify) {
        assert.deepEqual(known, [state(a), state(b)]);
        return { ...meta, pending: false };
      }
      if (!pendingDates) return { ...meta, pending: true, days: [state(a), { start: b.rangeStart, revision: '' }], slices: [a] };
      assert.deepEqual(pendingDates, [b.rangeStart]);
      assert.deepEqual(known, [], '已就绪日期的版本不用随进度请求重传');
      return { ...meta, pending: false, days: [state(b)], slices: [b] };
    }, new AbortController().signal);
  assert.equal(result.entries[0].metrics.totalCost, 3);
  client.clear();
});

test('一次完整读取同时交付两行明细，跨范围复用只核对日期版本', async () => {
  const client = new QueryClient();
  const d = day('2026-11-02', metric({ totalCost: 1 }));
  d.entries.push({ ...d.entries[0], id: '2' });
  const state = { start: d.rangeStart, revision: d.revision };
  const filter = { period: 'CUSTOM', startDate: '2026-11-02', endDate: '2026-11-02', dimension: 'API_KEY', metric: 'COST' };
  const calls = [];
  for (let index = 0; index < 2; index++) {
    const result = await loadConsumptionSlices(client, ['days'], filter, async (_after, known, _asOf, verify) => {
      assert.equal(verify, false);
      calls.push(known);
      return { ...d, next: null, resolvedAt: d.rangeEnd, pending: false, days: [state], slices: known.length ? [] : [d] };
    }, new AbortController().signal);
    assert.deepEqual(result.entries.map(entry => entry.models[0].metrics.totalCost), [1, 1]);
  }
  assert.deepEqual(calls, [[], [state]]);
  client.clear();
});
