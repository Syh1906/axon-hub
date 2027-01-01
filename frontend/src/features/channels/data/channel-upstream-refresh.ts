import type { QueryClient } from '@tanstack/react-query';
import type { ChannelUpstreamState, UpstreamKey } from './channel-upstream';

export function hasUsableUpstreamRate(key: UpstreamKey, now = Date.now()) {
  const { rate, rateState } = key.snapshot;
  return Boolean(
    rate &&
    (rateState === 'SUCCESS' || rateState === 'ERROR') &&
    now - Date.parse(rate.syncedAt) <= 30 * 60_000 &&
    now - Date.parse(rate.observedAt) <= 30 * 60_000 &&
    (!rate.validUntil || now < Date.parse(rate.validUntil))
  );
}

export async function publishUpstreamStates(
  client: QueryClient,
  channels: ChannelUpstreamState[],
  options: { savedAddress?: boolean; superseded?: ReadonlySet<string>; backgroundRefetch?: boolean } = {}
) {
  const states = new Map(channels.map((state) => [state.channelId, state]));
  const filters = {
    queryKey: ['channel-upstream'],
    predicate: (query: { queryKey: readonly unknown[] }) => (query.queryKey[1] as string[]).some((id) => states.has(id)),
  };
  // 保存或跳过刷新只确认地址，同版本下页面可能已读到更新的余额。
  const keepKnownRevision = (id: string) => options.savedAddress || options.superseded?.has(id);
  const matchingQueries = client.getQueryCache().findAll(filters);
  const reconcileCachedRevisions = (queries: typeof matchingQueries) => {
    const observedAt = new Map<string, number>();
    for (const query of queries) {
      for (const cached of (query.state.data as ChannelUpstreamState[] | undefined) ?? []) {
        const incoming = states.get(cached.channelId);
        if (!incoming) continue;
        const cachedRevision = cached.settings.managementURLRevision ?? 0;
        const incomingRevision = incoming.settings.managementURLRevision ?? 0;
        if (cachedRevision > incomingRevision) {
          states.delete(cached.channelId);
        } else if (
          query.queryKey[2] !== 'summary' && cachedRevision === incomingRevision && keepKnownRevision(cached.channelId) &&
          query.state.dataUpdatedAt >= (observedAt.get(cached.channelId) ?? 0)
        ) {
          states.set(cached.channelId, cached);
          observedAt.set(cached.channelId, query.state.dataUpdatedAt);
        }
      }
    }
  };
  reconcileCachedRevisions(matchingQueries);
  if (!states.size) return false;
  const rowToPublish = (incoming: ChannelUpstreamState, previous?: ChannelUpstreamState) =>
    previous && keepKnownRevision(incoming.channelId) && previous.settings.managementURLRevision === incoming.settings.managementURLRevision
      ? previous : incoming;
  const queries = matchingQueries.filter((query) => {
    const ids = query.queryKey[1] as string[];
    if (!options.savedAddress && !options.superseded?.size) return ids.some((id) => states.has(id));
    const rows = new Map(((query.state.data as ChannelUpstreamState[] | undefined) ?? []).map((row) => [row.channelId, row]));
    return ids.some((id) => {
      const incoming = states.get(id);
      return incoming && rowToPublish(incoming, rows.get(id)) !== rows.get(id);
    });
  });
  const incomplete = new Set(queries.filter((query) =>
    query.state.isInvalidated || query.state.status !== 'success' || query.state.fetchStatus !== 'idle'
  ).map((query) => query.queryHash));
  const updating = new Set(queries.map((query) => query.queryHash));
  await client.cancelQueries({ queryKey: filters.queryKey, predicate: (query) => updating.has(query.queryHash) });
  reconcileCachedRevisions(client.getQueryCache().findAll(filters));
  if (!states.size) return false;
  if (options.savedAddress) {
    for (const state of states.values()) {
      const key = ['channel-upstream', [state.channelId]];
      if (!client.getQueryData(key)) client.setQueryData(key, [state]);
    }
  }
  for (const query of queries) {
    const ids = query.queryKey[1] as string[];
    if (!ids.some((id) => states.has(id))) continue;
    if (ids.every((id) => states.has(id))) {
      client.setQueryData<ChannelUpstreamState[]>(query.queryKey, (old) => {
        const rows = new Map(old?.map((row) => [row.channelId, row]));
        return ids.map((id) => rowToPublish(states.get(id)!, rows.get(id)));
      });
      incomplete.delete(query.queryHash);
      continue;
    }
    client.setQueryData<ChannelUpstreamState[]>(query.queryKey, (old) => {
      if (!old || old.length !== ids.length) incomplete.add(query.queryHash);
      return old?.map((row) => {
        const incoming = states.get(row.channelId);
        return incoming ? rowToPublish(incoming, row) : row;
      });
    }, { updatedAt: query.state.dataUpdatedAt });
  }
  if (incomplete.size) {
    const refetch = client.invalidateQueries({ queryKey: filters.queryKey, predicate: (query) => incomplete.has(query.queryHash) });
    // 已发布的行可以立即解锁，其他行的补读和失败重试由列表查询负责。
    if (!options.backgroundRefetch) await refetch;
  }
  return true;
}

export type UpstreamRefreshOptions = {
  channelIds: string[];
  force?: boolean;
  includeDisabled?: boolean;
  keyRef?: string;
  silent?: boolean;
  reuseSnapshot?: boolean;
  refreshUsage?: boolean;
  assignedOnly?: boolean;
};

export async function invalidateChannelUpstreamStates(client: QueryClient, ids: string[]) {
  const filters = {
    queryKey: ['channel-upstream'],
    predicate: (query: { queryKey: readonly unknown[] }) => (query.queryKey[1] as string[]).some((id) => ids.includes(id)),
  };
  await client.cancelQueries(filters);
  await client.invalidateQueries(filters);
}

// 翻页后的新增 ID 可以复用整批快照，不因数组长度不同而重新读取同一渠道。
export async function readCachedUpstreamStates(
  client: QueryClient,
  ids: string[],
  fetchMissing: (ids: string[]) => Promise<ChannelUpstreamState[]>,
  reuseSnapshot: boolean
) {
  const states = new Map<string, ChannelUpstreamState>();
  const queries = (reuseSnapshot ? client.getQueryCache().findAll({ queryKey: ['channel-upstream'] }) : [])
    .filter(({ state, queryKey }) => queryKey[2] !== 'summary' && !state.isInvalidated && !state.error && Date.now() - state.dataUpdatedAt < 30_000)
    .sort((a, b) => a.state.dataUpdatedAt - b.state.dataUpdatedAt);
  for (const query of queries) {
    for (const state of (query.state.data as ChannelUpstreamState[] | undefined) ?? []) states.set(state.channelId, state);
  }
  const missing = ids.filter((id) => !states.has(id));
  for (let offset = 0; offset < missing.length; offset += 100) {
    for (const state of await fetchMissing(missing.slice(offset, offset + 100))) states.set(state.channelId, state);
  }
  return ids.flatMap((id) => states.has(id) ? [states.get(id)!] : []);
}
type RefreshResult = { channels: ChannelUpstreamState[]; refreshed: number; skipped: number; failed: number };
type RefreshIssue = 'balance' | 'account' | 'rate' | 'request';
export type AssignedRefreshResult = RefreshResult & { remainingKeyRefs: string[]; failedKeyRefs: string[]; superseded: boolean };

function collectIssues(issues: Set<RefreshIssue>, state: ChannelUpstreamState, ref: string) {
  const row = state.keys.find((item) => item.keyRef === ref);
  if (!row) {
    issues.add('request');
    return;
  }
  const snapshot = row.snapshot;
  if (snapshot.rateErrorCode === 'ACCOUNT_QUERY_FAILED' ||
      state.accounts?.some((account) => account.ref === row.accountRef && !!account.balanceErrorCode)) issues.add('account');
  if (snapshot.balanceState === 'ERROR' || snapshot.balanceState === 'AUTH_REQUIRED') issues.add('balance');
  if (snapshot.rateErrorCode !== 'ACCOUNT_QUERY_FAILED' && snapshot.rateErrorCode !== 'ACCOUNT_NOT_CONNECTED' &&
      ['ERROR', 'AUTH_REQUIRED', 'UNMATCHED'].includes(snapshot.rateState)) issues.add('rate');
}

export async function refreshUpstreamChannels(
  states: ChannelUpstreamState[],
  options: UpstreamRefreshOptions,
  refreshKey: (channelId: string, keyRef: string) => Promise<RefreshResult>,
  remaining?: ReadonlySet<string>
) {
  const issues = new Set<RefreshIssue>();
  const result: RefreshResult = { channels: [], refreshed: 0, skipped: 0, failed: 0 };
  const superseded = new Set<string>();
  const requested = new Set(options.channelIds);
  const targets = states.filter((state) => requested.has(state.channelId));
  let next = 0;
  const worker = async () => {
    while (next < targets.length) {
      const state = targets[next++];
      let latest = state,
        refreshed = false,
        failed = false;
      const keys = state.keys.filter((key) => (options.keyRef ? key.keyRef === options.keyRef : !key.disabled));
      if (options.keyRef && !keys.length) throw new Error('Upstream key no longer exists');
      if (state.settings.enabled || options.includeDisabled) {
        for (const target of keys) {
          if (remaining && !remaining.has(target.keyRef)) continue;
          const key = options.assignedOnly && latest !== state ? latest.keys.find((item) => item.keyRef === target.keyRef) : target;
          if (!key) continue;
          const account = latest.accounts?.find((account) => account.ref === key.accountRef);
          if (options.assignedOnly && (key.disabled || !account)) continue;
          const hasAccountBalance = account?.provider === 'NEW_API' && account.hasToken;
          if (
            !options.includeDisabled &&
            !(options.force && options.assignedOnly) &&
            !hasAccountBalance &&
            key.snapshot.balanceState === 'UNSUPPORTED' &&
            key.snapshot.rateState === 'UNSUPPORTED'
          )
            continue;
          try {
            const response = await refreshKey(state.channelId, key.keyRef);
            latest = response.channels[0];
            if (latest.settings.managementURLRevision !== state.settings.managementURLRevision && response.skipped > 0) {
              superseded.add(state.channelId);
              refreshed = false;
              failed = false;
              break;
            }
            refreshed ||= response.refreshed > 0;
            if (response.failed > 0) {
              failed = true;
              collectIssues(issues, latest, key.keyRef);
            }
          } catch {
            // 单 Key 失败不撤销其他 Key 的成功结果，也不阻止后续 Key。
            failed = true;
            issues.add('request');
          }
        }
      }
      result.channels.push(latest);
      if (refreshed) result.refreshed++;
      if (failed) result.failed++;
      if (!refreshed && !failed) result.skipped++;
    }
  };
  await Promise.all(Array.from({ length: Math.min(3, targets.length) }, worker));
  if (result.failed && !issues.size) issues.add('request');
  return { ...result, superseded, issues: [...issues].sort() };
}

export function isBalanceOnlyProvider(provider: string) {
  return ['DEEPSEEK', 'MOONSHOT', 'OPENAI_BILLING'].includes(provider);
}
export function channelsNeedingPageRefresh(previous: string[], current: string[]) {
  if (previous.every((id, index) => current[index] === id)) return current.slice(previous.length);
  if (current.every((id, index) => previous[index] === id)) return [];
  return current;
}

export function channelsWithoutPendingRefresh(client: QueryClient, ids: string[]) {
  const pending = new Set(client.getMutationCache()
    .findAll({ mutationKey: ['channel-upstream-refresh'], status: 'pending' })
    .flatMap((mutation) => pendingChannelIds(mutation.state.variables as UpstreamRefreshOptions)));
  const queue = assignedRefreshQueue(client);
  return ids.filter((id) => !pending.has(id) && !queue.pending.has(id));
}

// 整页操作只汇总提示。排队、提交和写回期间的忙碌状态由每个渠道独立持有。
export function pendingChannelIds(options: UpstreamRefreshOptions) {
  return options.assignedOnly && !options.keyRef ? [] : options.channelIds;
}

function createRefreshQueue() {
  let active = 0;
  const waiting: Array<() => void> = [];
  const pending = new Map<string, number>();
  const listeners = new Map<string, Set<() => void>>();
  return {
    pending,
    subscribe(id: string, listener: () => void) {
      const subscribers = listeners.get(id) ?? new Set<() => void>();
      listeners.set(id, subscribers);
      subscribers.add(listener);
      return () => {
        subscribers.delete(listener);
        if (!subscribers.size) listeners.delete(id);
      };
    },
    async run(id: string, task: () => Promise<void>) {
      pending.set(id, (pending.get(id) ?? 0) + 1);
      listeners.get(id)?.forEach((notify) => notify());
      if (active >= 3) await new Promise<void>((resolve) => waiting.push(resolve));
      else active++;
      try {
        await task();
      } finally {
        const next = waiting.shift();
        if (next) next();
        else active--;
        const remaining = pending.get(id)! - 1;
        if (remaining) pending.set(id, remaining);
        else pending.delete(id);
        listeners.get(id)?.forEach((notify) => notify());
      }
    },
  };
}

const queues = new WeakMap<QueryClient, ReturnType<typeof createRefreshQueue>>();

export function assignedRefreshQueue(client: QueryClient) {
  let queue = queues.get(client);
  if (!queue) {
    queue = createRefreshQueue();
    queues.set(client, queue);
  }
  return queue;
}

// 只补读仍在查看的 Sub2API 渠道。首次查询前来源可能仅记录在关联账号上。
function previewSub2APIProgress(client: QueryClient, id: string) {
  let stopped = false;
  let timer: ReturnType<typeof setTimeout>;
  const delays = [1500, 2000, 5500];
  const read = async (attempt: number) => {
    const queries = client.getQueryCache().findAll({ queryKey: ['channel-upstream'], type: 'active' });
    const row = (query: typeof queries[number]) =>
      (query.state.data as ChannelUpstreamState[] | undefined)?.find((state) => state.channelId === id);
    const targets = queries.filter((query) => {
      const state = row(query);
      return state?.provider === 'SUB2_API' || state?.accounts.some((account) => account.provider === 'SUB2_API');
    });
    if (!targets.length) return;
    const previous = new Map(targets.map((query) => [query, { row: row(query), updates: query.state.dataUpdateCount }]));
    await client.refetchQueries({ predicate: (query) => targets.includes(query) }, { cancelRefetch: false });
    if (stopped) return;
    const changed = targets.some((query) => {
      const old = previous.get(query)?.row;
      return row(query)?.keys.some((key, i) => {
        const before = old?.keys[i]?.snapshot;
        return key.snapshot.balanceCheckedAt !== before?.balanceCheckedAt || key.snapshot.rateCheckedAt !== before?.rateCheckedAt;
      });
    });
    if (changed) {
      // 关闭详情会取消补读并恢复旧缓存。只跳过已经写入新结果的详情。
      await client.invalidateQueries({
        queryKey: ['channel-upstream'],
        predicate: (query) => {
          if (query.queryKey[2] === 'summary' || !(query.queryKey[1] as string[]).includes(id)) return false;
          const before = previous.get(query);
          return !before || before.updates === query.state.dataUpdateCount;
        },
      }, { cancelRefetch: false });
    } else if (attempt + 1 < delays.length) {
      schedule(attempt + 1);
    }
  };
  function schedule(attempt: number) {
    timer = setTimeout(() => void read(attempt), delays[attempt]);
  }
  schedule(0);
  return () => {
    stopped = true;
    clearTimeout(timer);
  };
}

export async function refreshAssignedChannels(
  client: QueryClient,
  ids: string[],
  options: UpstreamRefreshOptions,
  refreshChannel: (id: string) => Promise<AssignedRefreshResult>,
  refreshKey: (id: string, keyRef: string) => Promise<RefreshResult>
) {
  const issues = new Set<RefreshIssue>();
  const superseded = new Set<string>();
  const result: RefreshResult = { channels: [], refreshed: 0, skipped: 0, failed: 0 };
  const queue = assignedRefreshQueue(client);
  const refreshOne = async (id: string) => {
    const stopPreview = previewSub2APIProgress(client, id);
    let batch: AssignedRefreshResult;
    try {
      batch = await refreshChannel(id);
    } catch {
      issues.add('request');
      result.failed++;
      return;
    } finally {
      stopPreview();
    }
    let state = batch.channels[0];
    let refreshed = batch.refreshed > 0;
    let failed = batch.failed > 0;
    if (batch.superseded) superseded.add(id);
    for (const ref of batch.failedKeyRefs) collectIssues(issues, state, ref);
    if (batch.remainingKeyRefs.length) {
      // 慢 Key 后续的查询各自获得完整的时间预算，不重发本批已执行的请求。
      if (refreshed) await publishUpstreamStates(client, [state], { backgroundRefetch: true });
      const rest = await refreshUpstreamChannels(
        [state],
        { ...options, channelIds: [id] },
        refreshKey,
        new Set(batch.remainingKeyRefs)
      );
      state = rest.channels[0];
      refreshed ||= rest.refreshed > 0;
      failed ||= rest.failed > 0;
      if (rest.superseded.size) superseded.add(id);
      for (const issue of rest.issues) issues.add(issue);
    }
    if (!options.reuseSnapshot || refreshed || failed || superseded.has(id)) {
      if (!(await publishUpstreamStates(client, [state], { superseded, backgroundRefetch: true }))) superseded.add(id);
    }
    result.channels.push(state);
    if (refreshed) result.refreshed++;
    if (failed) result.failed++;
    if (!refreshed && !failed) result.skipped++;
  };
  await Promise.all(ids.map((id) => queue.run(id, () => refreshOne(id))));
  if (result.failed && !issues.size) issues.add('request');
  return { ...result, superseded, issues: [...issues].sort() };
}
