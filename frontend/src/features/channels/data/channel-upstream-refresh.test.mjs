import { QueryClient, QueryObserver } from '@tanstack/react-query';
import assert from 'node:assert/strict';
import test from 'node:test';
import { readFileSync } from 'node:fs';
import ts from 'typescript';
import { z } from 'zod';
import * as upstreamRefresh from './channel-upstream-refresh.ts';
import { channelsWithoutPendingRefresh, hasUsableUpstreamRate, invalidateChannelUpstreamStates, publishUpstreamStates, readCachedUpstreamStates, refreshUpstreamChannels } from './channel-upstream-refresh.ts';

test('balance-only sources continue refreshing when their rate is unsupported', async () => {
  const calls = [];
  const states = ['DEEPSEEK', 'MOONSHOT', 'OPENAI_BILLING'].map((provider) => ({
    channelId: provider, settings: { enabled: true }, keys: [{ keyRef: provider, disabled: false,
      snapshot: { balanceState: 'SUCCESS', rateState: 'UNSUPPORTED' } }],
  }));
  const result = await refreshUpstreamChannels(states, { channelIds: states.map(s => s.channelId) }, async (id, ref) => {
    calls.push([id, ref]);
    return { channels: [states.find(s => s.channelId === id)], refreshed: 1, skipped: 0, failed: 0 };
  });
  assert.equal(result.refreshed, 3);
  assert.equal(result.failed, 0);
  assert.equal(calls.length, 3);
});

const now = Date.now();
const key = (id, extra = {}) => ({
  keyRef: id,
  disabled: false,
  snapshot: {
    balanceState: 'SUCCESS',
    rateState: 'SUCCESS',
    rate: { syncedAt: new Date(now).toISOString(), observedAt: new Date(now).toISOString(), validUntil: null },
  },
  ...extra,
});
const channel = (id, keys = [key('a'), key('b')]) => ({ channelId: id, settings: { enabled: true }, keys });

function managementState(id, url, revision, amount) {
  const state = channel(id);
  const balances = amount == null ? [] : [{ kind: 'KEY', amount, unlimited: false, currency: 'USD', unit: 'USD', accountRef: '' }];
  return {
    ...state,
    settings: { ...state.settings, newAPIManagementURL: url, managementURLRevision: revision },
    keys: state.keys.map((key) => ({ ...key, snapshot: { ...key.snapshot, balances } })),
  };
}

test('渠道余额只刷新已启用且已关联账号的 Key', async () => {
  const linked = key('active', { accountRef: 'wallet' });
  const excluded = [
    key('disabled-unassigned', { disabled: true }),
    key('unassigned'),
    key('disabled-linked', { disabled: true, accountRef: 'wallet' }),
  ];
  for (const keys of [[linked], [linked, ...excluded], excluded]) {
    const state = { ...channel('c', keys), accounts: [{ ref: 'wallet' }] };
    const calls = [];
    const result = await refreshUpstreamChannels([state], { channelIds: ['c'], assignedOnly: true, includeDisabled: true, force: true }, async (_, ref) => {
      calls.push(ref);
      return { channels: [state], refreshed: 1, skipped: 0, failed: 0 };
    });
    assert.deepEqual(calls, keys.includes(linked) ? ['active'] : []);
    assert.equal(result.skipped, keys.includes(linked) ? 0 : 1);
  }
});

test('上一把 Key 的回读已显示下一把停用、解绑或移除时，不再提交这把 Key', async () => {
  const first = key('first', { accountRef: 'wallet' });
  const second = key('second', { accountRef: 'wallet' });
  const initial = { ...channel('c', [first, second]), accounts: [{ ref: 'wallet' }] };
  for (const keys of [[first, { ...second, disabled: true }], [first, { ...second, accountRef: '' }], [first]]) {
    const calls = [];
    const latest = { ...initial, keys };
    const result = await refreshUpstreamChannels([initial], { channelIds: ['c'], assignedOnly: true, force: true }, async (_, ref) => {
      calls.push(ref);
      return { channels: [latest], refreshed: 1, skipped: 0, failed: 0 };
    });
    assert.deepEqual(calls, ['first']);
    assert.deepEqual(result.channels, [latest]);
  }
});

test('refresh is restricted to requested page/filter IDs, including an empty page', async () => {
  const states = [channel('page-a'), channel('page-b'), channel('filtered-out')];
  const calls = [];
  const refresh = async (id, ref) => {
    calls.push(`${id}/${ref}`);
    return { channels: [states.find(s => s.channelId === id)], refreshed: 1, skipped: 0, failed: 0 };
  };
  await refreshUpstreamChannels(states, { channelIds: ['page-b'], force: true }, refresh);
  assert.deepEqual(calls, ['page-b/a', 'page-b/b']);
  calls.length = 0;
  await refreshUpstreamChannels(states, { channelIds: [] }, refresh);
  assert.deepEqual(calls, []);
});

test('unsupported key endpoints do not prevent querying a configured New API account', async () => {
  const state = channel('account', [key('a', { accountRef: 'selected', snapshot: { balanceState: 'UNSUPPORTED', rateState: 'UNSUPPORTED' } })]);
  state.accounts = [{ ref: 'selected', provider: 'NEW_API', hasToken: true }];
  let calls = 0;
  await refreshUpstreamChannels([state], { channelIds: ['account'] }, async () => {
    calls++;
    return { channels: [state], refreshed: 1, skipped: 0, failed: 0 };
  });
  assert.equal(calls, 1);
});

test('preview rejects old observed data even when just synchronized, and expires at the upstream boundary', () => {
  const value = key('a');
  assert.equal(hasUsableUpstreamRate(value, now), true);
  value.snapshot.rate.observedAt = new Date(now - 31 * 60_000).toISOString();
  assert.equal(hasUsableUpstreamRate(value, now), false);
  value.snapshot.rate.observedAt = new Date(now).toISOString();
  value.snapshot.rate.validUntil = new Date(now).toISOString();
  assert.equal(hasUsableUpstreamRate(value, now), false);
  value.snapshot.rate.validUntil = null;
  value.snapshot.rateState = 'ERROR';
  assert.equal(hasUsableUpstreamRate(value, now), true);
  value.snapshot.rateState = 'AUTH_REQUIRED';
  assert.equal(hasUsableUpstreamRate(value, now), false);
});

test('an older in-flight read cannot replace the completed refresh', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const queryKey = ['channel-upstream', ['c']];
  client.setQueryData(queryKey, [{ ...channel('c'), version: 'cached' }]);
  let finish;
  const reading = client
    .fetchQuery({
      queryKey,
      queryFn: () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    })
    .catch(() => {});
  await publishUpstreamStates(client, [{ ...channel('c'), version: 'fresh' }]);
  finish([{ ...channel('c'), version: 'old' }]);
  await reading;
  assert.equal(client.getQueryData(queryKey)[0].version, 'fresh');
  client.clear();
});

test('管理地址改回原值后，迟到的刷新不能回填旧余额，同批的其他渠道仍可更新', async () => {
  const client = new QueryClient();
  const single = ['channel-upstream', ['a']];
  const page = ['channel-upstream', ['a', 'b']];
  const old = managementState('a', 'https://a.test', 1, 10);
  const current = managementState('a', 'https://a.test', 3, 20);
  const other = managementState('b', '', 0, 30);
  try {
    client.setQueryData(single, [old]);
    client.setQueryData(page, [old, channel('b')]);
    await publishUpstreamStates(client, [current]);
    await publishUpstreamStates(client, [old, other]);
    assert.deepEqual(client.getQueryData(single), [current]);
    assert.deepEqual(client.getQueryData(page), [current, other]);
  } finally {
    client.clear();
  }
});

test('保存回包晚到时保留同版本余额，并把仍在旧地址的列表同步到新版本', async () => {
  for (const options of [{ savedAddress: true }, { superseded: new Set(['a']) }]) {
    const client = new QueryClient();
    const single = ['channel-upstream', ['a']];
    const page = ['channel-upstream', ['a', 'b']];
    const old = managementState('a', '', 0, 10);
    const saved = managementState('a', 'https://new.test', 1, null);
    const fresh = managementState('a', 'https://new.test', 1, 20);
    try {
      client.setQueryData(single, [fresh]);
      client.setQueryData(page, [old, channel('b')]);
      await publishUpstreamStates(client, [saved], options);
      assert.deepEqual(client.getQueryData(single), [fresh]);
      assert.deepEqual(client.getQueryData(page), [fresh, channel('b')]);
    } finally {
      client.clear();
    }
  }
});

test('refresh serializes keys within a channel, limits channels to three, and continues after a failed key', async () => {
  const states = ['1', '2', '3', '4'].map((id) => channel(id, [key('a'), key('b'), key('c')]));
  const active = new Set();
  const visited = [];
  let max = 0;
  const result = await refreshUpstreamChannels(states, { channelIds: states.map((c) => c.channelId) }, async (id, ref) => {
    assert.equal(active.has(id), false);
    active.add(id);
    max = Math.max(max, active.size);
    visited.push(`${id}/${ref}`);
    await new Promise(setImmediate);
    active.delete(id);
    if (id === '1' && ref === 'b') throw new Error('timeout');
    return { channels: [channel(id)], refreshed: 1, skipped: 0, failed: 0 };
  });
  assert.equal(max, 3);
  assert.equal(visited.length, 12);
  assert.deepEqual(
    visited.filter((v) => v.startsWith('1/')),
    ['1/a', '1/b', '1/c']
  );
  assert.equal(result.refreshed, 4);
  assert.equal(result.failed, 1);
});

test('automatic batches skip disabled sync and unsupported keys; explicit refresh can query them', async () => {
  const state = channel('c', [key('a', { snapshot: { balanceState: 'UNSUPPORTED', rateState: 'UNSUPPORTED' } })]);
  let calls = 0;
  const refresh = async () => {
    calls++;
    return { channels: [state], refreshed: 1, skipped: 0, failed: 0 };
  };
  await refreshUpstreamChannels([state], { channelIds: ['c'] }, refresh);
  assert.equal(calls, 0);
  state.settings.enabled = false;
  await refreshUpstreamChannels([state], { channelIds: ['c'], includeDisabled: true, keyRef: 'a' }, refresh);
  assert.equal(calls, 1);
  await assert.rejects(refreshUpstreamChannels([state], { channelIds: ['c'], keyRef: 'missing' }, refresh));
});


test('incremental channel pages refresh only new channels, while filter changes recheck the page', async () => {
  const { channelsNeedingPageRefresh } = await import('./channel-upstream-refresh.ts');
  assert.deepEqual(channelsNeedingPageRefresh([], ['a', 'b']), ['a', 'b']);
  assert.deepEqual(channelsNeedingPageRefresh(['a', 'b'], ['a', 'b', 'c', 'd']), ['c', 'd']);
  assert.deepEqual(channelsNeedingPageRefresh(['a', 'b', 'c'], ['a', 'b']), []);
  assert.deepEqual(channelsNeedingPageRefresh(['a', 'b'], ['a', 'b']), []);
  assert.deepEqual(channelsNeedingPageRefresh(['a', 'b'], ['c', 'b']), ['c', 'b']);
});

test('reentering a page skips channels already refreshing and can retry after that work ends', async () => {
  const client = new QueryClient();
  let finish;
  const mutation = client.getMutationCache().build(client, {
    mutationKey: ['channel-upstream-refresh'],
    mutationFn: () => new Promise(resolve => { finish = resolve; }),
  });
  const pending = mutation.execute({ channelIds: ['a', 'b'], silent: true });
  try {
    await Promise.resolve();
    assert.deepEqual(channelsWithoutPendingRefresh(client, ['a', 'b', 'c']), ['c']);
    while (!finish) await Promise.resolve();
    finish({ channels: [], refreshed: 0, skipped: 0, failed: 0 });
    await pending;
    assert.deepEqual(channelsWithoutPendingRefresh(client, ['a', 'b', 'c']), ['a', 'b', 'c']);
  } finally { client.clear(); }
});

test('automatic refresh reuses fresh batch members and reads only missing or invalidated channels', async () => {
  const client = new QueryClient();
  client.setQueryData(['channel-upstream', ['a', 'b']], [channel('a'), channel('b')]);
  client.setQueryData(['channel-upstream', ['expired']], [channel('expired')], { updatedAt: Date.now() - 31_000 });
  const calls = [];
  const read = async ids => { calls.push(ids); return ids.map(id => channel(id)); };
  try {
    const subset = await readCachedUpstreamStates(client, ['b'], read, true);
    assert.deepEqual(subset.map(state => state.channelId), ['b']);
    assert.deepEqual(calls, []);
    await readCachedUpstreamStates(client, ['a', 'missing', 'expired'], read, true);
    assert.deepEqual(calls, [['missing', 'expired']]);
    await client.invalidateQueries({ queryKey: ['channel-upstream'], refetchType: 'none' });
    await readCachedUpstreamStates(client, ['a', 'b'], read, true);
    assert.deepEqual(calls.at(-1), ['a', 'b']);
  } finally { client.clear(); }
});

test('manual refresh reads the current key set even while an older snapshot is fresh', async () => {
  const client = new QueryClient();
  const old = channel('a', [key('removed')]);
  const current = channel('a', [key('added')]);
  client.setQueryData(['channel-upstream', ['a']], [old]);
  const refreshed = [];
  try {
    const states = await readCachedUpstreamStates(client, ['a'], async () => [current], false);
    await refreshUpstreamChannels(states, { channelIds: ['a'], keyRef: 'added', force: true }, async (_id, keyRef) => {
      refreshed.push(keyRef);
      return { channels: [current], refreshed: 1, skipped: 0, failed: 0 };
    });
    assert.deepEqual(refreshed, ['added']);
  } finally { client.clear(); }
});

test('a key edit invalidates every containing batch and preserves unrelated snapshots', async () => {
  const client = new QueryClient();
  client.setQueryData(['channel-upstream', ['a', 'b']], [channel('a'), channel('b')]);
  client.setQueryData(['channel-upstream', ['a']], [channel('a')]);
  client.setQueryData(['channel-upstream', ['c']], [channel('c')]);
  const reads = [];
  try {
    await invalidateChannelUpstreamStates(client, ['a']);
    assert.equal(client.getQueryState(['channel-upstream', ['a', 'b']]).isInvalidated, true);
    assert.equal(client.getQueryState(['channel-upstream', ['a']]).isInvalidated, true);
    assert.equal(client.getQueryState(['channel-upstream', ['c']]).isInvalidated, false);
    const states = await readCachedUpstreamStates(client, ['a', 'c'], async ids => {
      reads.push(ids);
      return [channel('a', [key('new-key')])];
    }, true);
    assert.deepEqual(reads, [['a']]);
    assert.deepEqual(states[0].keys.map(k => k.keyRef), ['new-key']);
  } finally { client.clear(); }
});

function loadRefreshMutation(client, { graphqlRequest, refreshChannelTodayUsage, toast, onPageRefresh, summary }) {
  const source = ts.transpileModule(readFileSync(new URL('./channel-upstream.ts', import.meta.url), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const dependencies = {
    react: { useEffect: effect => effect(), useRef: current => ({ current }) }, zod: { z },
    '@/lib/load-error': { loadErrorRequestId: () => undefined },
    '@tanstack/react-query': { useQueryClient: () => client, useMutation: options => ({ ...options, mutate: onPageRefresh }) },
    'react-i18next': { useTranslation: () => ({ t: value => value }) },
    sonner: { toast },
    '@/lib/error-parser': {
      formatSafeGraphQLError: () => ({ kind: 'unknown', message: 'failed' }),
      notifyGraphQLError: () => ({ kind: 'unknown', message: 'failed' }),
    },
    './schema': { channelUpstreamStateSchema: z.unknown(), channelUpstreamSummarySchema: z.unknown() },
    './channel-upstream-refresh': upstreamRefresh,
    './channel-usage': { refreshChannelTodayUsage },
    '@/gql/graphql': { graphqlRequest },
  };
  const exports = {};
  new Function('require', 'exports', source)((name) => {
    assert.ok(name in dependencies, `unexpected dependency: ${name}`);
    return dependencies[name];
  }, exports);
  if (summary) return exports.channelUpstreamSummaryOptions;
  return onPageRefresh ? exports.useRefreshUpstreamOnPage : exports.useRefreshChannelUpstreams();
}

test('重新进入渠道页时缓存的未到期状态不能盖过当前到期判断', async () => {
  const client = new QueryClient();
  const requests = [];
  const enter = loadRefreshMutation(client, { onPageRefresh: variables => requests.push(variables.channelIds) });
  const getOptions = loadRefreshMutation(client, {
    summary: true,
    graphqlRequest: async () => ({ channelUpstreamStates: [{ ...channel('a'), refreshDue: true }] }),
  });
  const options = getOptions(['a']);
  client.setQueryData(options.queryKey, [{ ...channel('a'), refreshDue: false }], { updatedAt: Date.now() - 10_000 });
  const observer = new QueryObserver(client, options);
  const unsubscribe = observer.subscribe(() => {});
  try {
    await new Promise(setImmediate);
    const result = observer.getCurrentResult();
    assert.equal(result.fetchStatus, 'idle');
    enter(['a'], new Map(result.data.map(row => [row.channelId, row.refreshDue])), true);
    assert.deepEqual(requests, [['a']]);
  } finally { unsubscribe(); client.clear(); }
});

test('进入列表只提交已到期且已有快照的渠道，未到期时不发出刷新请求', () => {
  const client = new QueryClient();
  const requests = [];
  const enter = loadRefreshMutation(client, { onPageRefresh: variables => requests.push(variables.channelIds) });
  try {
    const ids = ['due', 'fresh', 'loading'];
    const ready = new Map([['due', true], ['fresh', false]]);
    enter(ids, ready, false);
    enter(['fresh'], ready, true);
    assert.deepEqual(requests, []);
    enter(ids, ready, true);
    assert.deepEqual(requests, [['due']]);
  } finally { client.clear(); }
});

test('旧刷新被跳过后只补上尚未收到的新地址，并保留已经刷出的新余额', async () => {
  const old = managementState('a', '', 0, 10);
  const changed = managementState('a', 'https://new.test', 1, null);
  const fresh = managementState('a', 'https://new.test', 1, 20);
  const queryKey = ['channel-upstream', ['a']];
  for (const newerBalanceArrived of [false, true]) {
    const client = new QueryClient();
    let requests = 0;
    const mutation = loadRefreshMutation(client, {
      graphqlRequest: async () => {
        requests++;
        return { refreshChannelUpstreams: { channels: [changed], refreshed: 0, skipped: 1, failed: 0 } };
      },
    });
    try {
      client.setQueryData(queryKey, [old]);
      const options = { channelIds: ['a'], reuseSnapshot: true, silent: true };
      const result = await mutation.mutationFn(options);
      if (newerBalanceArrived) await publishUpstreamStates(client, [fresh]);
      await mutation.onSuccess(result, options);
      assert.equal(requests, 1);
      assert.deepEqual(client.getQueryData(queryKey), [newerBalanceArrived ? fresh : changed]);
    } finally {
      client.clear();
    }
  }
});

test('列表刷新按渠道提交，先显示已返回的行并允许再次点击，不被迟到的汇总覆盖', async () => {
  const client = new QueryClient();
  const ids = ['slow', 'fast'];
  const page = ['channel-upstream', ids];
  const rows = ids.map(id => ({ ...channel(id, [key('one', { accountRef: 'wallet' })]), accounts: [{ ref: 'wallet' }] }));
  client.setQueryData(page, rows);
  const wait = Promise.withResolvers();
  const calls = [];
  const mutation = loadRefreshMutation(client, {
    graphqlRequest: async (query, variables) => {
      calls.push(variables.channelId);
      if (!variables.channelId) return { channelUpstreamStates: rows };
      if (variables.channelId === 'slow') await wait.promise;
      const current = rows.find(row => row.channelId === variables.channelId);
      return { refreshAssignedChannelUpstreams: {
        channels: [{ ...current, version: 1 }], refreshed: 1, failed: 0, skipped: 0, remainingKeyRefs: [], failedKeyRefs: [],
      } };
    },
  });
  const pending = client.getMutationCache().build(client, mutation).execute({ channelIds: ids, assignedOnly: true, silent: true, force: true });
  try {
    await new Promise(setImmediate);
    assert.deepEqual(calls, ids);
    assert.equal(client.getQueryData(page)[1].version, 1);
    assert.deepEqual(channelsWithoutPendingRefresh(client, ids), ['fast']);
    await publishUpstreamStates(client, [{ ...rows[1], version: 2 }]);
    wait.resolve();
    assert.equal((await pending).refreshed, 2);
    assert.deepEqual(client.getQueryData(page).map(row => row.version), [1, 2]);
  } finally {
    wait.resolve();
    await pending;
    client.clear();
  }
});

test('摘要不能替代详情，已刷新的完整状态可以同时更新两处', async () => {
  const client = new QueryClient();
  const summary = ['channel-upstream', ['a'], 'summary'];
  const full = ['channel-upstream', ['a']];
  const row = channel('a');
  try {
    client.setQueryData(summary, [{ channelId: 'a', settings: {}, provider: 'SUB2_API' }]);
    const reads = [];
    const states = await readCachedUpstreamStates(client, ['a'], async ids => {
      reads.push(ids);
      return [row];
    }, true);
    assert.deepEqual(reads, [['a']]);
    assert.deepEqual(states, [row]);
    client.setQueryData(full, states);
    const updated = { ...row, version: 2 };
    await publishUpstreamStates(client, [updated]);
    assert.deepEqual(client.getQueryData(summary), [updated]);
    assert.deepEqual(client.getQueryData(full), [updated]);
  } finally { client.clear(); }
});

test('余额超时仍继续剩余 Key，仅报告本轮失败项，已结束的渠道独立解锁', async () => {
  const client = new QueryClient();
  const state = {
    ...channel('a', [
      key('slow', { accountRef: 'wallet', snapshot: { balanceState: 'ERROR', rateState: 'SUCCESS' } }),
      key('done', { accountRef: 'wallet' }),
      key('next', { accountRef: 'wallet' }),
      key('disabled', { accountRef: 'wallet', disabled: true }),
    ]),
    accounts: [{ ref: 'wallet' }],
  };
  const calls = [];
  const changes = [];
  const queue = upstreamRefresh.assignedRefreshQueue(client);
  const unsubscribe = queue.subscribe('a', () => changes.push(queue.pending.has('a')));
  const page = ['channel-upstream', ['a', 'b'], 'summary'];
  client.setQueryData(page, [state, channel('b')]);
  try {
    const result = await upstreamRefresh.refreshAssignedChannels(client, ['a', 'b'], { channelIds: ['a', 'b'], assignedOnly: true, force: true },
      async id => {
        if (id === 'b') throw new Error('unavailable');
        return {
          channels: [state], refreshed: 1, failed: 1, skipped: 0, failedKeyRefs: ['slow'], remainingKeyRefs: ['next', 'disabled'],
        };
      },
      async (id, ref) => {
        calls.push([id, ref]);
        return { channels: [{ ...state, version: 2 }], refreshed: 1, failed: 0, skipped: 0 };
      });
    assert.deepEqual(calls, [['a', 'next']]);
    assert.deepEqual(result.issues, ['balance', 'request']);
    assert.deepEqual(changes, [true, false]);
    assert.equal(result.refreshed, 1);
    assert.equal(result.failed, 2);
    assert.equal(client.getQueryData(page)[0].version, 2);
    assert.equal(queue.pending.size, 0);
  } finally {
    unsubscribe();
    client.clear();
  }
});

test('慢余额查询首次补读已取得倍率后，停止补读并等待完整余额', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const client = new QueryClient();
  const page = ['channel-upstream', ['a'], 'summary'];
  const row = { ...channel('a'), provider: 'SUB2_API' };
  const wait = Promise.withResolvers();
  let reads = 0;
  const observer = new QueryObserver(client, {
    queryKey: page, staleTime: Infinity, initialData: [row],
    queryFn: async () => {
      reads++;
      return [{ ...row, version: 'rate', keys: [key('a', { snapshot: { rateCheckedAt: '2026-12-31T01:00:00Z' } })] }];
    },
  });
  const unsubscribe = observer.subscribe(() => {});
  const detail = ['channel-upstream', ['a']];
  let detailReads = 0;
  const dialog = new QueryObserver(client, {
    queryKey: detail, staleTime: 30_000, initialData: [row],
    queryFn: async () => {
      detailReads++;
      return [{ ...row, version: 'rate', detail: true }];
    },
  });
  dialog.subscribe(() => {})();
  let closeDialog;
  const work = upstreamRefresh.refreshAssignedChannels(client, ['a'], { channelIds: ['a'], assignedOnly: true },
    async () => {
      await wait.promise;
      return { channels: [{ ...row, version: 'both' }], refreshed: 1, failed: 0, skipped: 0, failedKeyRefs: [], remainingKeyRefs: [] };
    }, () => assert.fail('no extra key calls'));
  try {
    t.mock.timers.tick(2000);
    await new Promise(setImmediate);
    assert.equal(client.getQueryData(page)[0].version, 'rate');
    assert.equal(detailReads, 0);
    closeDialog = dialog.subscribe(() => {});
    await new Promise(setImmediate);
    assert.equal(detailReads, 1);
    assert.equal(client.getQueryData(detail)[0].version, 'rate');
    assert.equal(client.getQueryData(detail)[0].detail, true);
    t.mock.timers.tick(8000);
    assert.equal(reads, 1);
    wait.resolve();
    await work;
    assert.equal(client.getQueryData(page)[0].version, 'both');
    assert.equal(client.getQueryData(detail)[0].version, 'both');
  } finally {
    wait.resolve();
    await work;
    closeDialog?.();
    unsubscribe();
    client.clear();
  }
});

test('补读期间关闭详情并取消请求后，重开不会继续使用旧倍率', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const client = new QueryClient();
  const row = { ...channel('a'), provider: 'SUB2_API' };
  const updated = { ...row, keys: [key('a', { snapshot: { rateCheckedAt: '2026-12-31T01:00:00Z' } })] };
  const wait = Promise.withResolvers();
  const page = new QueryObserver(client, {
    queryKey: ['channel-upstream', ['a'], 'summary'], initialData: [row], staleTime: Infinity,
    queryFn: async () => [updated],
  });
  const unsubscribe = page.subscribe(() => {});
  let reads = 0;
  const dialog = new QueryObserver(client, {
    queryKey: ['channel-upstream', ['a']], initialData: [row], staleTime: 30_000,
    queryFn: async ({ signal }) => {
      if (++reads === 1) await new Promise((resolve) => signal.addEventListener('abort', resolve, { once: true }));
      return [updated];
    },
  });
  let close = dialog.subscribe(() => {});
  const work = upstreamRefresh.refreshAssignedChannels(client, ['a'], { channelIds: ['a'] },
    async () => {
      await wait.promise;
      return { channels: [updated], refreshed: 1, failed: 0, skipped: 0, failedKeyRefs: [], remainingKeyRefs: [] };
    }, () => assert.fail('no extra key calls'));
  try {
    t.mock.timers.tick(1600);
    assert.equal(reads, 1);
    close();
    await new Promise(setImmediate);
    close = dialog.subscribe(() => {});
    await new Promise(setImmediate);
    assert.equal(reads, 2);
    assert.deepEqual(dialog.getCurrentResult().data, [updated]);
  } finally {
    wait.resolve();
    await work;
    close();
    unsubscribe();
    client.clear();
  }
});

test('首次查询还没有来源快照，已关联的 Sub2API 倍率稍晚落库也能在超时前展示', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const client = new QueryClient();
  const page = ['channel-upstream', ['a'], 'summary'];
  const row = { ...channel('a'), provider: 'UNKNOWN', accounts: [{ ref: 'wallet', provider: 'SUB2_API' }] };
  const wait = Promise.withResolvers();
  let reads = 0;
  const observer = new QueryObserver(client, {
    queryKey: page, staleTime: Infinity, initialData: [row],
    queryFn: async () => ++reads === 1 ? [row] : [{
      ...row, provider: 'SUB2_API', keys: [key('a', { snapshot: { rateCheckedAt: '2026-12-31T01:00:00Z' } })],
    }],
  });
  const unsubscribe = observer.subscribe(() => {});
  const work = upstreamRefresh.refreshAssignedChannels(client, ['a'], { channelIds: ['a'], assignedOnly: true, force: true },
    async () => {
      await wait.promise;
      return { channels: [row], refreshed: 1, failed: 0, skipped: 0, failedKeyRefs: [], remainingKeyRefs: [] };
    }, () => assert.fail('不应重新请求上游'));
  try {
    for (const elapsed of [1600, 3000, 12000]) {
      t.mock.timers.tick(elapsed);
      await new Promise(setImmediate);
    }
    assert.equal(client.getQueryData(page)[0].provider, 'SUB2_API');
    assert.equal(reads, 2);
  } finally {
    wait.resolve();
    await work;
    unsubscribe();
    client.clear();
  }
});

test('列表补读未完成时，先返回的行无需等待整批重读就能解锁', async () => {
  const client = new QueryClient();
  const page = ['channel-upstream', ['a','b'], 'summary'];
  const rows = [channel('a'), channel('b')];
  const wait = Promise.withResolvers();
  const observer = new QueryObserver(client, {
    queryKey: page, initialData: rows, refetchOnMount: 'always',
    queryFn: async () => { await wait.promise; return rows; },
  });
  const unsubscribe = observer.subscribe(() => {});
  const work = upstreamRefresh.refreshAssignedChannels(client, ['a'], { channelIds: ['a'], assignedOnly: true, force: true },
    async () => ({ channels: [{ ...rows[0], version: 2 }], refreshed: 1, failed: 0, skipped: 0, failedKeyRefs: [], remainingKeyRefs: [] }),
    () => assert.fail('no key calls'));
  try {
    await new Promise(setImmediate);
    assert.equal(client.getQueryData(page)[0].version, 2);
    assert.deepEqual(channelsWithoutPendingRefresh(client, ['a']), ['a']);
  } finally {
    wait.resolve();
    await work;
    unsubscribe();
    client.clear();
  }
});

test('曾经不支持的已关联 Key 允许手动续查，自动续查继续跳过', async () => {
  const state = { ...channel('a', [key('one', { accountRef: 'wallet', snapshot: { balanceState: 'UNSUPPORTED', rateState: 'UNSUPPORTED' } })]), accounts: [{ ref: 'wallet' }] };
  const calls = [];
  for (const force of [false, true]) {
    await refreshUpstreamChannels([state], { channelIds: ['a'], assignedOnly: true, force }, async (_id, ref) => {
      calls.push([force, ref]);
      return { channels: [state], refreshed: 1, failed: 0, skipped: 0 };
    }, new Set(['one']));
  }
  assert.deepEqual(calls, [[true, 'one']]);
});

test('整页和翻页共用三个刷新位置，慢请求完成前其他渠道可以继续', async () => {
  const client = new QueryClient();
  const queue = upstreamRefresh.assignedRefreshQueue(client);
  const gate = Promise.withResolvers();
  const started = [];
  let running = 0;
  let peak = 0;
  const run = id => queue.run(id, async () => {
    started.push(id);
    peak = Math.max(peak, ++running);
    if (id === 'a') await gate.promise;
    else await Promise.resolve();
    running--;
  });
  const first = run('a');
  try {
    await Promise.all(['b', 'c', 'd', 'e'].map(run));
    assert.equal(peak, 3);
    assert.deepEqual(started, ['a','b','c','d','e']);
    assert.deepEqual(channelsWithoutPendingRefresh(client, started), ['b','c','d','e']);
  } finally {
    gate.resolve();
    await first;
    client.clear();
  }
});

test('the actual refresh hook reads new keys for manual work and reuses snapshots only when explicitly requested', async () => {
  const client = new QueryClient();
  const old = channel('a', [key('removed')]);
  const current = { ...channel('a', [key('added', { accountRef: 'wallet' })]), accounts: [{ ref: 'wallet' }] };
  const calls = [];
  const mutation = loadRefreshMutation(client, {
    toast: {},
    refreshChannelTodayUsage: async () => { calls.push('usage'); },
    graphqlRequest: async (query, variables) => {
      if (query.includes('query ChannelUpstreamStates')) {
        calls.push('read');
        return { channelUpstreamStates: [current] };
      }
      if (variables.channelId) {
        calls.push(['channel', variables.channelId]);
        return { refreshAssignedChannelUpstreams: { channels: [current], refreshed: 1, skipped: 0, failed: 0, remainingKeyRefs: [], failedKeyRefs: [] } };
      }
      calls.push([variables.keyRef, variables.assignedOnly]);
      return { refreshChannelUpstreams: { channels: [current], refreshed: 1, skipped: 0, failed: 0 } };
    },
  });
  try {
    client.setQueryData(['channel-upstream', ['a']], [old]);
    await mutation.mutationFn({ channelIds: ['a'], keyRef: 'added', force: true, includeDisabled: true });
    assert.deepEqual(calls, ['read', ['added', false]]);
    calls.length = 0;
    await mutation.mutationFn({ channelIds: ['a'], silent: true, reuseSnapshot: true });
    assert.deepEqual(calls, [['added', false]]);
    calls.length = 0;
    await mutation.mutationFn({ channelIds: ['a'], force: true, refreshUsage: true, assignedOnly: true });
    assert.deepEqual(calls, ['usage', ['channel', 'a']]);
    // 手动读取发现新快照，即便不用访问供应商，也必须发布到原批次。
    client.setQueryData(['channel-upstream', ['a', 'b']], [old, channel('b')]);
    await mutation.onSuccess({ channels: [current], refreshed: 0, failed: 0 }, { channelIds: ['a'] });
    assert.deepEqual(client.getQueryData(['channel-upstream', ['a', 'b']])[0].keys.map(k => k.keyRef), ['added']);
  } finally { client.clear(); }
});

test('手动整渠道刷新区分完整、保留旧金额和没有余额，自动刷新不弹提示', async () => {
  const client = new QueryClient();
  const messages = [];
  const toast = Object.fromEntries(['success', 'warning', 'info'].map(level => [level, message => messages.push([level, message])]));
  const mutation = loadRefreshMutation(client, { toast });
  const balance = { amount: '12.50', currency: 'USD' };
  const options = { channelIds: ['a'], force: true, assignedOnly: true };
  try {
    for (const [complete, balances, level, message] of [
      [true, [balance], 'success', 'channels.upstream.balanceChecked'],
      [false, [balance], 'warning', 'channels.upstream.partialAccountBalance'],
      [false, [], 'info', 'channels.upstream.noAccountBalance'],
    ]) {
      const state = { ...channel('a'), balanceSummary: { complete, balances } };
      const result = { channels: [state], refreshed: 1, skipped: 0, failed: 0, issues: [] };
      await mutation.onSuccess(result, options);
      await mutation.onSuccess(result, { ...options, silent: true });
      assert.deepEqual(messages.splice(0), [[level, message]]);
    }
  } finally { client.clear(); }
});

test('a key edit cancels an unfinished first snapshot before another refresh can reuse it', async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const queryKey = ['channel-upstream', ['a']];
  let finish;
  let canceled = false;
  const pending = client.fetchQuery({ queryKey, queryFn: ({ signal }) => new Promise(resolve => {
    finish = resolve;
    signal.addEventListener('abort', () => { canceled = true; });
  }) }).catch(() => undefined);
  try {
    await invalidateChannelUpstreamStates(client, ['a']);
    const next = channel('a', [key('new-key')]);
    const states = await readCachedUpstreamStates(client, ['a'], ids => client.fetchQuery({
      queryKey: ['channel-upstream', ids], queryFn: async () => [next], staleTime: 0,
    }), true);
    finish([channel('a', [key('removed')])]);
    await pending;
    assert.equal(canceled, true);
    assert.deepEqual(states[0].keys.map(k => k.keyRef), ['new-key']);
    assert.deepEqual(client.getQueryData(queryKey)[0].keys.map(k => k.keyRef), ['new-key']);
  } finally { client.clear(); }
});

for (const hook of ['useUpdateChannel', 'useUpdateChannelSettings', 'useDisableChannelAPIKey', 'useEnableChannelAPIKey',
  'useEnableAllChannelAPIKeys', 'useEnableSelectedChannelAPIKeys', 'useDeleteDisabledChannelAPIKeys']) {
  test(`${hook} invalidates the affected upstream snapshots after the actual save callback`, async () => {
    const source = ts.createSourceFile('channels.ts', readFileSync(new URL('./channels.ts', import.meta.url), 'utf8'), ts.ScriptTarget.Latest, true);
    const declaration = source.statements.find(node => ts.isFunctionDeclaration(node) && node.name?.text === hook);
    let callback;
    const visit = node => {
      if (ts.isPropertyAssignment(node) && node.name.getText(source) === 'onSuccess') callback = node.initializer.getText(source);
      ts.forEachChild(node, visit);
    };
    visit(declaration);
    assert.ok(callback);
    const client = new QueryClient();
    const pending = [];
    client.setQueryData(['channel-upstream', ['a', 'b']], [channel('a'), channel('b')]);
    client.setQueryData(['channel-upstream', ['other']], [channel('other')]);
    const onSuccess = new Function('queryClient', 'invalidateChannelUpstreamStates', 'invalidateChannelIdentityQueries', 'toast', 't',
      `return ${callback}`)(client, (queryClient, ids) => {
        const work = invalidateChannelUpstreamStates(queryClient, ids);
        pending.push(work);
        return work;
      }, () => {}, { success() {} }, value => value);
    try {
      onSuccess({ id: 'a' }, { channelID: 'a', input: { credentials: { apiKeys: ['synthetic-new-key'] } } });
      await Promise.all(pending);
      assert.equal(client.getQueryState(['channel-upstream', ['a', 'b']]).isInvalidated, true);
      assert.equal(client.getQueryState(['channel-upstream', ['other']]).isInvalidated, false);
    } finally { client.clear(); }
  });
}

test('余额成功而倍率超时仅报告倍率未完成', async () => {
  const state = channel('a', [key('key', { snapshot: { balanceState: 'SUCCESS', rateState: 'ERROR', rateErrorCode: 'TIMEOUT' } })]);
  const result = await refreshUpstreamChannels([state], { channelIds: ['a'], force: true }, async () => ({
    channels: [state], refreshed: 1, skipped: 0, failed: 1,
  }));
  assert.deepEqual(result.issues, ['rate']);
  assert.equal(result.refreshed, 1);
});

test('刷新结果直接更新已有快照，只补读尚未取得的其他渠道', async () => {
  const client = new QueryClient();
  const complete = ['channel-upstream', ['a', 'b']];
  const missing = ['channel-upstream', ['a', 'c']];
  try {
    client.setQueryData(complete, [channel('a'), channel('b')]);
    client.getQueryCache().build(client, { queryKey: missing });
    const updated = { ...channel('a'), version: 2 };
    await publishUpstreamStates(client, [updated]);
    assert.deepEqual(client.getQueryData(complete), [updated, channel('b')]);
    assert.equal(client.getQueryState(complete).isInvalidated, false);
    assert.equal(client.getQueryState(missing).isInvalidated, true);
  } finally { client.clear(); }
});

test('刷新 A 保留组合缓存中 B 的时间，不覆盖 B 的独立刷新结果', async () => {
  const client = new QueryClient();
  try {
    const stale = { ...channel('b'), version: 1 };
    const fresh = { ...channel('b'), version: 2 };
    client.setQueryData(['channel-upstream', ['a','b']], [channel('a'),stale], { updatedAt: Date.now() - 5000 });
    client.setQueryData(['channel-upstream', ['b']], [fresh], { updatedAt: Date.now() - 2000 });
    await publishUpstreamStates(client, [channel('a')]);
    assert.deepEqual(await readCachedUpstreamStates(client,['b'],async () => assert.fail('已有新快照'),true),[fresh]);
  } finally { client.clear(); }
});

test('余额成功时，倍率接口拒绝认证或归属不匹配只报告倍率', async () => {
  for (const [rateState,rateErrorCode] of [['AUTH_REQUIRED','FORBIDDEN'],['UNMATCHED','ACCOUNT_MISMATCH']]) {
    const state=channel('a',[key('k',{snapshot:{balanceState:'SUCCESS',rateState,rateErrorCode}})]);
    const result=await refreshUpstreamChannels([state],{channelIds:['a'],force:true},async()=>({channels:[state],refreshed:1,failed:1,skipped:0}));
    assert.deepEqual(result.issues,['rate']);
  }
});
