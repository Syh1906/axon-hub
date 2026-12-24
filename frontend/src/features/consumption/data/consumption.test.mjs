import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import { InfiniteQueryObserver, QueryClient, QueryObserver } from '@tanstack/react-query';
import ts from 'typescript';
import i18next from 'i18next';

await i18next.init({ lng: 'zh-CN', fallbackLng: 'en', resources: Object.fromEntries(['zh-CN', 'en'].map((lang) => [lang, { translation: JSON.parse(readFileSync(join(import.meta.dirname, '../../../locales', lang, 'channels.json'), 'utf8')) }])) });

const compile = (source) => ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
}).outputText;
const moduleURL = (source) => `data:text/javascript;base64,${Buffer.from(source).toString('base64')}`;
const utils = compile(readFileSync(join(import.meta.dirname, '../../../lib/utils.ts'), 'utf8'))
  .replaceAll("'clsx'", JSON.stringify(import.meta.resolve('clsx')))
  .replaceAll("'tailwind-merge'", JSON.stringify(import.meta.resolve('tailwind-merge')));
const slices = compile(readFileSync(join(import.meta.dirname, 'consumption-slices.ts'), 'utf8'));
const source = compile(readFileSync(join(import.meta.dirname, 'consumption.ts'), 'utf8'))
  .replaceAll("import { useCallback } from 'react';", 'const useCallback = (fn) => fn;')
  .replaceAll("import { useTranslation } from 'react-i18next';", `import i18next from ${JSON.stringify(import.meta.resolve('i18next'))}; const useTranslation = () => ({ t: i18next.getFixedT(i18next.language) });`)
  .replaceAll("import { useQuery, useQueryClient } from '@tanstack/react-query';", `import { QueryClient } from ${JSON.stringify(import.meta.resolve('@tanstack/react-query'))}; export const dayClient = new QueryClient(); const useQuery = (o) => o; const useQueryClient = () => dayClient;`)
  .replaceAll("import { graphqlRequest } from '@/gql/graphql';", 'let graphqlRequest = () => { throw new Error("unexpected network"); }; export const setRequest = (fn) => { graphqlRequest = fn; };')
  .replaceAll("import { useAuthStore } from '@/stores/authStore';", 'let userID = "viewer"; export const setTestUserID = (id) => { userID = id; }; const useAuthStore = (select) => select({ auth: { user: { id: userID } } });')
  .replaceAll("'./consumption-slices'", JSON.stringify(moduleURL(slices)))
  .replaceAll("'@/lib/utils'", JSON.stringify(moduleURL(utils)))
  .replaceAll("'zod'", JSON.stringify(import.meta.resolve('zod')));
const { useConsumption, useConsumptionGroupOptions, setTestUserID, dayClient, setRequest } = await import(moduleURL(source));
const reports = compile(readFileSync(join(import.meta.dirname, '../../plugins/data/group-report.ts'), 'utf8'))
  .replaceAll("'zod'", JSON.stringify(import.meta.resolve('zod')));
const rankedSource = compile(readFileSync(join(import.meta.dirname, 'ranked-pages.ts'), 'utf8'))
  .replaceAll("'@/features/plugins/data/group-report'", JSON.stringify(moduleURL(reports)))
  .replaceAll("'./consumption'", JSON.stringify(moduleURL(source)))
  .replaceAll("'./consumption-slices'", JSON.stringify(moduleURL(slices)))
  .replaceAll("'zod'", JSON.stringify(import.meta.resolve('zod')))
  .replaceAll("import { useMemo } from 'react';", 'const useMemo = (fn) => fn();')
  .replaceAll("import { useTranslation } from 'react-i18next';", `import i18next from ${JSON.stringify(import.meta.resolve('i18next'))}; const useTranslation = () => ({ i18n: i18next });`)
  .replaceAll("import { useAuthStore } from '@/stores/authStore';", 'const useAuthStore = (select) => select({ auth: { user: { id: "viewer" } } });')
  .replaceAll("import { graphqlRequest } from '@/gql/graphql';", 'let graphqlRequest; export const setRankRequest = (fn) => { graphqlRequest = fn; };')
  .replaceAll("import { hashKey, useInfiniteQuery, useQueryClient } from '@tanstack/react-query';",
    `import { hashKey } from ${JSON.stringify(import.meta.resolve('@tanstack/react-query'))}; import { dayClient } from ${JSON.stringify(moduleURL(source))}; const useQueryClient = () => dayClient; const useInfiniteQuery = (opts) => opts;`);
const { useRankedPages, setRankRequest } = await import(moduleURL(rankedSource));
const input = { period: 'YESTERDAY', dimension: 'API_KEY_GROUP', metric: 'COST' };

test('分组月榜仅接受完整自然月，跨页配置变更后不合并扩展值', async () => {
  const { isMonth, combineGroupReports } = await import(moduleURL(reports));
  assert.equal(isMonth({ period: 'MONTH' }), true);
  assert.equal(isMonth({ period: 'CUSTOM', startDate: '2024-02-01', endDate: '2024-02-29' }), true);
  assert.equal(isMonth({ period: 'CUSTOM', startDate: '2024-02-01', endDate: '2024-02-28' }), false);
  const page = (revision, value) => ({ groupReport: { revision, blocks: [{ pluginID: 'example', rows: [[value]] }] } });
  assert.deepEqual(combineGroupReports([page('a', 0), page('a', null)]).blocks[0].rows, [[0], [null]]);
  assert.equal(combineGroupReports([page('a', 0), page('b', 1)]).unavailable, true);
});

test('全部榜单刷新时先核对首页，只有版本变化才重新下载已看过的后续页', async () => {
  let revision = 'a', resolvedAt = new Date().toISOString();
  const reads = [];
  setRankRequest(async (_document, { offset }) => {
    reads.push(offset);
    return { consumptionRankedPage: {
      pending: false, readyDays: 41, totalDays: 41, refreshing: false, resolvedAt, totalCount: 65, nextOffset: offset === 0 ? 64 : null,
      result: { revision, resolvedAt, generatedAt: resolvedAt, rangeStart: null, rangeEnd: resolvedAt, timezone: 'UTC', currencyCode: 'USD',
        entries: [{ id: String(offset), name: revision, models: [], metrics: {
          requestCount: 1, totalTokens: 2, totalCost: 3, pricedRequestCount: 1, unpricedRequestCount: 0,
          cacheRequests: 0, cacheReadTokens: 0, cacheInputTokens: 0,
        } }],
      },
    } };
  });
  const options = useRankedPages({ ...input, period: 'ALL' }, 'leaderboard', null, null, true);
  const observer = new InfiniteQueryObserver(dayClient, options);
  try {
    await observer.refetch({ throwOnError: true });
    await observer.fetchNextPage({ throwOnError: true });
    resolvedAt = new Date(Date.parse(resolvedAt) + 5000).toISOString();
    const same = await observer.refetch({ throwOnError: true });
    assert.deepEqual(reads, [0, 64, 0]);
    assert.equal(same.data.pages[1].result.rangeEnd, resolvedAt);
    revision = 'b';
    const changed = await observer.refetch({ throwOnError: true });
    assert.deepEqual(reads, [0, 64, 0, 0, 64]);
    assert.equal(changed.data.pages[1].result.entries[0].name, 'b');
  } finally {
    observer.destroy();
    dayClient.clear();
  }
});

test('首次建账只返回进度，补账期间显示旧版并继续核对', async () => {
  const resolvedAt = '2026-10-12T10:00:00Z';
  const result = { revision: 'previous', generatedAt: resolvedAt, resolvedAt, rangeStart: null, rangeEnd: resolvedAt, timezone: 'UTC', currencyCode: 'USD', entries: [] };
  let page = { pending: true, readyDays: 11, totalDays: 41, refreshing: true, resolvedAt, nextOffset: null, totalCount: 0, result: null };
  let calls = 0;
  setRankRequest(async () => { calls++; return { consumptionRankedPage: page }; });
  const options = useRankedPages({ ...input, period: 'ALL' }, 'usage', 'project-1', null, true);
  const observer = new InfiniteQueryObserver(dayClient, options);
  try {
    let response = await observer.refetch({ throwOnError: true });
    const interval = () => options.refetchInterval({ state: { data: response.data, error: null } });
    assert.equal(response.data.pages[0].result, null);
    assert.equal(response.data.pages[0].readyDays, 11);
    assert.equal(interval(), 2000);
    page = { ...page, pending: false, result };
    response = await observer.refetch({ throwOnError: true });
    assert.equal(response.data.pages[0].result.resolvedAt, resolvedAt);
    assert.equal(interval(), 2000);
    page = { ...page, readyDays: 41, refreshing: false };
    response = await observer.refetch({ throwOnError: true });
    assert.equal(interval(), false);
    assert.equal(calls, 3);
  } finally {
    observer.destroy();
    dayClient.clear();
  }
});

test('全部待准备榜单在同一查询保留截止边界，切换查询与完成后刷新不继承旧边界', async () => {
  const reads = [];
  let published = false;
  let now = Date.parse('2026-12-09T10:00:00Z');
  setRankRequest(async (_document, variables) => {
    reads.push(variables.asOf);
    const resolvedAt = variables.asOf ?? new Date(now).toISOString();
    now += 2000;
    return { consumptionRankedPage: {
      pending: !published, readyDays: published ? 41 : 11, totalDays: 41, refreshing: !published,
      resolvedAt, nextOffset: null, totalCount: 0,
      result: published ? { revision: 'daily:published', generatedAt: resolvedAt, resolvedAt, rangeStart: null, rangeEnd: resolvedAt, timezone: 'UTC', currencyCode: 'USD', entries: [] } : null,
    } };
  });
  const options = useRankedPages({ ...input, period: 'ALL' }, 'usage', 'pending-project', null, true);
  const observer = new InfiniteQueryObserver(dayClient, options);
  const changedOptions = useRankedPages({ ...input, period: 'ALL', search: 'another scope' }, 'usage', 'pending-project', null, true);
  const changed = new InfiniteQueryObserver(dayClient, changedOptions);
  try {
    const first = await observer.refetch({ throwOnError: true });
    const cutoff = first.data.pages[0].resolvedAt;
    await observer.refetch({ throwOnError: true });
    await changed.refetch({ throwOnError: true });
    published = true;
    await observer.refetch({ throwOnError: true });
    await observer.refetch({ throwOnError: true });
    assert.deepEqual(reads, [undefined, cutoff, undefined, cutoff, undefined]);
    published = false;
    for (const marker of ['1970-01-01T00:00:00Z', '1970-01-01T00:00:01Z']) {
      dayClient.setQueryData(options.queryKey, { pages: [{ ...first.data.pages[0], resolvedAt: marker }], pageParams: [options.initialPageParam] });
      await observer.refetch({ throwOnError: true });
      assert.equal(reads.at(-1), undefined, `旧节点未发布标记 ${marker} 不是可续用的截止边界`);
    }
  } finally {
    observer.destroy();
    changed.destroy();
    dayClient.clear();
  }
});

test('同名渠道按标签搜索后保留辨认信息并复用完整统计缓存', async () => {
  const channels = {
    ...data,
    entries: [
      { ...data.entries[0], name: 'same', channelProvider: 'codex', channelTags: ['小为'], duplicateName: true },
      { ...data.entries[1], name: 'same', channelProvider: 'codex', channelTags: ['裂魂'], duplicateName: true },
      { ...data.entries[1], id: 'unique', name: 'unique', channelProvider: 'openai', channelTags: ['备用'], duplicateName: false },
    ],
  };
  const filter = { ...input, dimension: 'CHANNEL' };
  const base = useConsumption(filter, 'leaderboard', null);
  const selected = useConsumption({ ...filter, search: '小为' }, 'leaderboard', null);
  assert.deepEqual(selected.queryKey, base.queryKey);
  assert.deepEqual(selected.select(channels).entries, [channels.entries[0]]);
  assert.equal(selected.select(channels).entries[0].duplicateName, true);
  assert.equal(useConsumption({ ...filter, search: 'CODEX' }, 'leaderboard', null).select(channels).entries.length, 2);
  assert.equal(useConsumption({ ...filter, search: '备用' }, 'leaderboard', null).select(channels).entries[0].duplicateName, false);
  assert.equal(channels.entries.length, 3);
});

test('分组选项使用轻量查询且隔离用户、视图和项目', () => {
  const options = useConsumptionGroupOptions(input, 'usage', 'project-1');
  const filtered = useConsumptionGroupOptions({ ...input, dimension: 'API_KEY', groupRef: 2, search: 'test' }, 'usage', 'project-1');
  assert.deepEqual(options.queryKey, filtered.queryKey);
  assert.notDeepEqual(options.queryKey, useConsumptionGroupOptions(input, 'usage', 'project-2').queryKey);
  assert.notDeepEqual(options.queryKey, useConsumptionGroupOptions(input, 'leaderboard', 'project-1').queryKey);
  assert.equal(useConsumptionGroupOptions(input, 'usage', null).enabled, false);
  assert.equal(useConsumptionGroupOptions(input, 'usage', 'project-1', false).enabled, false);
  assert.match(options.queryFn.toString(), /ConsumptionGroupOptions/);
  assert.doesNotMatch(options.queryFn.toString(), /consumptionLeaderboard|usageStatistics/);
});
const data = {
  entries: [
    { id: 'gid://axonhub/APIKeyGroup/1', name: '开发组', models: [{ model: 'model-a' }], metrics: { totalCost: 7.3 } },
    { id: 'gid://axonhub/APIKeyGroup/2', name: 'Team B', models: [], metrics: { totalCost: 3.07 } },
  ],
  rangeStart: '2026-11-07T00:00:00Z', rangeEnd: '2026-11-08T00:00:00Z', timezone: 'UTC', currencyCode: 'CNY',
  generatedAt: new Date().toISOString(),
};

test('group search and selection reuse the complete cached summary without a new request', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  let calls = 0;
  const queryFn = async () => { calls++; return data; };
  const options = useConsumption(input, 'usage', 'project-1');
  await client.fetchQuery({ ...options, queryFn });
  for (const filter of [{ search: ' TEAM ' }, { groupRef: 2 }, { groupRef: 2, search: 'team' }]) {
    const selected = useConsumption({ ...input, ...filter }, 'usage', 'project-1');
    assert.deepEqual(selected.queryKey, options.queryKey);
    // 同页筛选只更新 select，不重新挂载查询或主动调用 fetchQuery。
    const observer = new QueryObserver(client, { ...selected, queryFn });
    assert.deepEqual(observer.getCurrentResult().data.entries, [data.entries[1]]);
    observer.destroy();
  }
  assert.equal(calls, 1);
  assert.equal(client.getQueryData(options.queryKey), data);
  client.clear();
});

test('local filtering preserves metrics, model details and empty results', () => {
  const options = useConsumption({ ...input, search: '开发' }, 'usage', 'project-1');
  assert.equal(options.select(data).entries[0], data.entries[0]);
  assert.deepEqual(useConsumption({ ...input, groupRef: 99 }, 'usage', 'project-1').select(data).entries, []);
  assert.equal(useConsumption(input, 'usage', 'project-1').select(data), data);
});

test('key and user searches retain server matching for undisplayed names and email', () => {
  for (const dimension of ['API_KEY', 'USER']) {
    const filter = { ...input, dimension, search: 'person@example.test', groupRef: 2 };
    const options = useConsumption(filter, 'usage', 'project-1');
    assert.equal(options.queryKey.at(-1).search, filter.search);
    assert.equal(options.queryKey.at(-1).groupRef, 2);
    assert.equal(options.gcTime, 300_000, 'each server-filtered result keeps the shorter cache lifetime');
    assert.equal(options.select(data), data);
  }
});

test('query caches isolate projects and views and keep historical refresh finite', () => {
  const options = useConsumption(input, 'usage', 'project-1');
  assert.notDeepEqual(options.queryKey, useConsumption(input, 'usage', 'project-2').queryKey);
  assert.notDeepEqual(options.queryKey, useConsumption(input, 'leaderboard', 'project-1').queryKey);
  assert.equal(useConsumption(input, 'usage', null).enabled, false);
  assert.equal(options.refetchInterval, false);
  assert.equal(options.gcTime, 1_800_000);
});

test('different users cannot reuse the same statistics cache', () => {
  const first = useConsumption(input, 'usage', 'project-1');
  try {
    setTestUserID('another-viewer');
    assert.notDeepEqual(first.queryKey, useConsumption(input, 'usage', 'project-1').queryKey);
    setTestUserID(undefined);
    assert.equal(useConsumption(input, 'usage', 'project-1').enabled, false);
  } finally {
    setTestUserID('viewer');
  }
});

test('a failed refresh retains the cached summary and exposes the error for retry', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const options = useConsumption({ ...input, search: '开发' }, 'usage', 'project-1');
  await client.fetchQuery({ ...options, queryFn: async () => data });
  const observer = new QueryObserver(client, { ...options, queryFn: async () => { throw new Error('read timed out'); } });
  const result = await observer.refetch();
  assert.equal(result.error.message, 'read timed out');
  assert.deepEqual(result.data.entries, [data.entries[0]]);
  observer.destroy();
  client.clear();
});

test('returning after reporting midnight reloads yesterday even within five minutes', async (t) => {
  const beforeMidnight = Date.parse('2026-11-08T15:59:30Z');
  let now = beforeMidnight;
  t.mock.method(Date, 'now', () => now);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const options = useConsumption(input, 'usage', 'project-1');
  let calls = 0;
  const queryFn = async () => {
    calls++;
    return { ...data, timezone: 'Asia/Shanghai', generatedAt: new Date(now).toISOString(), resolvedAt: new Date(now).toISOString(),
      rangeStart: calls === 1 ? '2026-11-06T16:00:00Z' : '2026-11-07T16:00:00Z' };
  };
  await client.fetchQuery({ ...options, queryFn });
  now = Date.parse('2026-11-08T15:59:45Z');
  await client.fetchQuery({ ...options, queryFn });
  assert.equal(calls, 1);
  now = Date.parse('2026-11-08T16:00:05Z');
  const updated = await client.fetchQuery({ ...options, queryFn });
  assert.equal(calls, 2);
  assert.equal(updated.rangeStart, '2026-11-07T16:00:00Z');
  client.clear();
});

test('本周扩大到本月只下载缺少的日期，切回及缩小范围直接使用浏览器汇总', async (t) => {
  let now = Date.parse('2026-11-27T08:00:00Z');
  t.mock.method(Date, 'now', () => now);
  const iso = (date) => new Date(Date.UTC(2026, 10, date)).toISOString();
  const calls = [];
  let correction = 0;
  setRequest(async (_document, { input: { period }, known }, headers) => {
    const first = period === 'MONTH' ? 1 : 23;
    const dates = Array.from({ length: 28 - first }, (_, i) => first + i);
    const states = dates.map((date) => ({ start: iso(date), revision: date === 24 && correction ? 'corrected' : String(date) }));
    const missing = states.filter((day) => !known.some((k) => k.start === day.start && k.revision === day.revision));
    calls.push([period, headers['X-Project-ID'], missing.length]);
    return { usageSlices: {
      rangeStart: iso(first), rangeEnd: iso(period === 'MONTH' ? 31 : 30), timezone: 'UTC', currencyCode: 'USD',
      resolvedAt: new Date(now).toISOString(), pending: false, useRankedPage: false, days: states, next: null,
      slices: missing.map(({ start, revision }) => ({
        rangeStart: start, rangeEnd: new Date(Date.parse(start) + 86400000).toISOString(), revision, generatedAt: start, timezone: 'UTC', currencyCode: 'USD',
        entries: [{ id: '1', name: 'group', models: [], metrics: {
          requestCount: 1, totalTokens: 7, totalCost: 2 + (revision === 'corrected' ? correction : 0), pricedRequestCount: 1, unpricedRequestCount: 0,
          cacheRequests: 0, cacheReadTokens: 0, cacheInputTokens: 0,
        } }],
      })),
    } };
  });
  const read = (period, project = 'project-a') => dayClient.fetchQuery(useConsumption({ ...input, period }, 'usage', project));
  try {
    assert.equal((await read('WEEK')).entries[0].metrics.totalCost, 10);
    now += 5_000;
    correction = 5;
    assert.equal((await read('MONTH')).entries[0].metrics.totalCost, 59);
    assert.equal((await read('YESTERDAY')).entries[0].metrics.totalCost, 2);
    assert.equal((await read('WEEK')).entries[0].metrics.totalCost, 15);
    assert.deepEqual(calls, [['WEEK', 'project-a', 5], ['MONTH', 'project-a', 23]]);
    await read('WEEK', 'project-b');
    assert.deepEqual(calls.at(-1), ['WEEK', 'project-b', 5]);
    await dayClient.invalidateQueries({ queryKey: useConsumption({ ...input, period: 'WEEK' }, 'usage', 'project-a').queryKey });
    await read('WEEK');
    assert.deepEqual(calls.at(-1), ['WEEK', 'project-a', 0]);
    assert.equal(calls.length, 4);
  } finally {
    dayClient.clear();
  }
});

test('统计只在进入页面、改变条件或明确刷新时更新，不在悬停和窗口聚焦时轮询', () => {
  for (const period of ['TODAY', 'YESTERDAY', 'WEEK', 'MONTH', 'ALL', 'CUSTOM']) {
    const options = useConsumption({ ...input, period }, 'usage', 'project-1');
    assert.equal(options.refetchInterval, false);
    assert.equal(options.refetchOnWindowFocus, false);
    assert.notEqual(options.refetchOnMount, 'always');
  }
});

test('服务商搜索匹配中文名和带空格名称，切换语言仍复用查询缓存', async () => {
  const result = { ...data, entries: [
    { ...data.entries[0], name: 'provider-one', channelProvider: 'zhipu', channelTags: [], duplicateName: true },
    { ...data.entries[1], name: 'provider-two', channelProvider: 'claudecode', channelTags: [], duplicateName: true },
  ] };
  const filter = { ...input, dimension: 'CHANNEL' };
  const base = useConsumption(filter, 'leaderboard', null);
  for (const [search, index] of [['智谱', 0], ['Claude Code', 1], ['ZHIPU', 0]]) {
    const selected = useConsumption({ ...filter, search }, 'leaderboard', null);
    assert.deepEqual(selected.queryKey, base.queryKey);
    assert.deepEqual(selected.select(result).entries, [result.entries[index]]);
  }
  for (const [search, provider] of [['智谱', 'zhipu'], ['Claude Code', 'claudecode']]) {
    const paged = useRankedPages({ ...filter, search }, 'leaderboard', null, null, true);
    assert.ok(paged.providers.includes(provider));
  }
  await i18next.changeLanguage('en');
  try {
    const selected = useConsumption({ ...filter, search: i18next.t('channels.providers.zhipu') }, 'leaderboard', null);
    assert.deepEqual(selected.queryKey, base.queryKey);
    assert.deepEqual(selected.select(result).entries, [result.entries[0]]);
  } finally { await i18next.changeLanguage('zh-CN'); }
});
