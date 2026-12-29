import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';
import { QueryClient, QueryObserver } from '@tanstack/react-query';
import * as grantRefresh from '../budgets/grant-refresh.ts';

function managementAPI(client, onApply) {
  const source = ts.transpileModule(readFileSync(new URL('./data.ts', import.meta.url), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const dependencies = {
    '@tanstack/react-query': { useQueryClient: () => client },
    '@/gql/graphql': { graphqlRequest: async (_query, variables, headers) => {
      assert.deepEqual(headers, { 'X-Project-ID': 'project-a' });
      onApply(variables);
      return { applyKeyManagement: [{ rowID: 'edit', success: true, keyIDs: [17] }] };
    } },
    '@/lib/error-parser': { LocalValidationError: class LocalValidationError extends Error { isLocalValidation = true; } },
    '@/lib/i18n': { default: { t: (key) => key } },
    '@/stores/projectStore': { useSelectedProjectId: () => 'project-a' },
    '@/lib/utils': {},
    '@/hooks/usePermissions': {},
    '@/features/budgets/data': { budgetFields: '' },
    '@/features/budgets/grant-refresh': grantRefresh,
  };
  const exports = {};
  new Function('require', 'exports', source)((name) => {
    assert.ok(name in dependencies, `未隔离的依赖：${name}`);
    return dependencies[name];
  }, exports);
  return exports.useManagementAPI();
}

function fixture(t) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: Infinity } } });
  const subscriptions = [];
  t.after(() => {
    subscriptions.forEach((unsubscribe) => unsubscribe());
    client.clear();
  });
  const observe = (queryKey, queryFn) => {
    const observer = new QueryObserver(client, { queryKey, queryFn, initialData: 'before', staleTime: Infinity });
    subscriptions.push(observer.subscribe(() => {}));
  };
  return { client, observe };
}

test('插件变更后立即清除旧的分组列和操作入口，重新读取当前页及再次打开的页面', async (t) => {
  const { client } = fixture(t);
  const source = ts.transpileModule(readFileSync(new URL('../plugins/data/plugins.ts', import.meta.url), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const hooks = {};
  new Function('require', 'exports', source)((name) => ({
    '@tanstack/react-query': { useQueryClient: () => client, useMutation: (options) => options },
    'sonner': { toast: { success() {} } },
    '@/lib/i18n': { default: { t: (key) => key } },
  }[name] ?? {}), hooks);
  const current = ['managedKeyGroups', 7, 'a', '', 'all', 0, 20, true];
  const inactive = ['managedKeyGroups', 7, 'b', '', 'all', 20, 20, true];
  const observer = new QueryObserver(client, { queryKey: current, staleTime: 10_000, queryFn: async () => 'updated' });
  const page = { queryKey: inactive, staleTime: 10_000, queryFn: async () => 'new columns' };
  client.setQueryData(['managedGroupKeys', 7, 'a'], 'members');
  for (const hook of ['useInstallPlugin', 'useInstallPluginFromMarket', 'useEnablePlugin', 'useDisablePlugin',
    'useUpdatePluginSettings', 'useDeletePlugin']) {
    client.setQueryData(current, 'previous amount');
    client.setQueryData(inactive, { pluginColumns: null });
    client.setQueryData(['pluginUIEntries'], 'previous actions');
    const unsubscribe = observer.subscribe(() => {});
    try {
      hooks[hook]().onSuccess();
      assert.notEqual(observer.getCurrentResult().data, 'previous amount', hook);
      assert.equal(client.getQueryState(inactive), undefined, hook);
      assert.equal(client.getQueryState(['pluginUIEntries']), undefined, hook);
      await new Promise(setImmediate);
      assert.equal(observer.getCurrentResult().data, 'updated', hook);
      assert.equal(await client.fetchQuery(page), 'new columns', hook);
      assert.equal(client.getQueryData(['managedGroupKeys', 7, 'a']), 'members');
    } finally {
      unsubscribe();
    }
  }
});

test('耗尽筛选为空时仍识别被排除分组的加额截止；没有加额时不轮询', async (t) => {
  const source = ts.transpileModule(readFileSync(new URL('./data.ts', import.meta.url), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const client = new QueryClient({defaultOptions: {queries: {retry: false}}});
  const reads = [];
  let observer;
  const schedule = new Date();
  const exports = {};
  new Function('require', 'exports', source)((name) => ({
    '@tanstack/react-query': {useQuery: (options) => {
      observer = new QueryObserver(client, options);
      return options;
    }},
    '@/stores/projectStore': {useSelectedProjectId: () => 'sample'},
    '@/hooks/usePermissions': {usePermissions: () => ({user: {id: 1}})},
    '@/features/budgets/grant-refresh': grantRefresh,
    '@/gql/graphql': {graphqlRequest: async () => {
      const until = reads.length === 0 ? new Date(+schedule + 1000).toISOString() : null;
      reads.push(until);
      return {managedKeyGroups: {items: [], total: 0, ungroupedCount: 0, serverTime: schedule.toISOString(), nextGrantExpiry: until}};
    }},
  }[name] ?? {}), exports);
  const options = exports.useManagedGroups('', 'exhausted', 0, 20, true);
  t.after(() => {observer.destroy(); client.clear()});
  await observer.refetch();
  const query = client.getQueryCache().find({queryKey: options.queryKey});
  // QueryObserver does not start browser timers in Node; exercise its real cached state.
  const delay = options.refetchInterval(query);
  assert.ok(delay > 0 && delay <= 1001);
  await observer.refetch();
  assert.equal(options.refetchInterval(query), false);
  const nextMonth = new Date(+schedule + 5000).toISOString();
  const earlyGrant = new Date(+schedule + 1000).toISOString();
  const page = { ...query.state.data, pluginColumns: { validUntil: nextMonth } };
  client.setQueryData(options.queryKey, page);
  const monthly = options.refetchInterval(query);
  assert.ok(monthly > 1001 && monthly <= 5001);
  client.setQueryData(options.queryKey, { ...page, nextGrantExpiry: earlyGrant });
  assert.ok(options.refetchInterval(query) <= 1001);
});

test('详情和自助多窗口取最早的有效截止点，不受本机时钟偏差影响', () => {
  const serverTime = '2026-11-18T08:00:00Z';
  const view = (...ends) => ({serverTime, windows: ends.map(temporaryUntil => ({temporaryUntil}))});
  const now = Date.now();
  const delay = grantRefresh.budgetGrantRefresh([
    view(null, '2026-11-18T08:02:00Z'), view('2026-11-18T08:00:40Z'),
  ], now - 10_000);
  assert.ok(delay > 29_000 && delay <= 30_001);
  assert.equal(grantRefresh.budgetGrantRefresh([view(null)], now), false);
});

test('成员保存后批量额度回读失败会向快捷编辑报错，重读不重复提交', async (t) => {
  const { client, observe } = fixture(t);
  const summaryKey = ['keyBudgets', 'viewer', 'project-a', 'summaries', [17, 18], false];
  let readFails = true;
  let applies = 0;
  observe(['managedGroupKeys', 'viewer', 'project-a', 3, 0], async () => 'members updated');
  observe(summaryKey, async () => {
    if (readFails) throw new Error('summary read failed');
    return 'budget updated';
  });
  const api = managementAPI(client, () => { applies++; });
  const result = await api.apply('same-operation', [{ rowID: 'edit', action: 'updateKey', targetID: 17 }]);
  assert.equal(result[0].success, true);
  await assert.rejects(api.refresh(false, { ownerID: 17, groupRef: 3 }), /summary read failed/);
  assert.equal(client.getQueryData(summaryKey), 'before');
  readFails = false;
  await api.refresh(false, { ownerID: 17, groupRef: 3 });
  assert.equal(client.getQueryData(summaryKey), 'budget updated');
  assert.equal(applies, 1);
});

test('其他密钥或项目的批量额度失败不阻塞当前成员回读', async (t) => {
  const { client, observe } = fixture(t);
  observe(['managedGroupKeys', 'viewer', 'project-a', 3, 0], async () => 'members updated');
  observe(['keyBudgets', 'viewer', 'project-a', 'summaries', [17, 18], true], async () => 'budget updated');
  observe(['keyBudgets', 'viewer', 'project-a', 'summaries', [19], false], async () => { throw new Error('unrelated key'); });
  observe(['keyBudgets', 'viewer', 'project-b', 'summaries', [17], false], async () => { throw new Error('unrelated project'); });
  const api = managementAPI(client, () => {});
  await api.refresh(false, { ownerID: 17, groupRef: 3 });
});

test('单条额度回读仍保留原来的失败检查', async (t) => {
  const { client, observe } = fixture(t);
  observe(['keyBudgets', 'viewer', 'project-a', 'key', 17], async () => { throw new Error('single read failed'); });
  const api = managementAPI(client, () => {});
  await assert.rejects(api.refresh(false, { ownerID: 17, groupRef: 3 }), /single read failed/);
});
