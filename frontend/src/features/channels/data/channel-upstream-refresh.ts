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
  options: { savedAddress?: boolean; superseded?: ReadonlySet<string> } = {}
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
          cachedRevision === incomingRevision && keepKnownRevision(cached.channelId) &&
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
    await client.invalidateQueries({ queryKey: filters.queryKey, predicate: (query) => incomplete.has(query.queryHash) });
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
    .filter(({ state }) => !state.isInvalidated && !state.error && Date.now() - state.dataUpdatedAt < 30_000)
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

export async function refreshUpstreamChannels(
  states: ChannelUpstreamState[],
  options: UpstreamRefreshOptions,
  refreshKey: (channelId: string, keyRef: string) => Promise<RefreshResult>
) {
  const issues = new Set<'balance' | 'account' | 'rate' | 'request'>();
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
          const key = options.assignedOnly && latest !== state ? latest.keys.find((item) => item.keyRef === target.keyRef) : target;
          if (!key) continue;
          const account = latest.accounts?.find((account) => account.ref === key.accountRef);
          if (options.assignedOnly && (key.disabled || !account)) continue;
          const hasAccountBalance = account?.provider === 'NEW_API' && account.hasToken;
          if (
            !options.includeDisabled &&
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
              const row = latest.keys.find((item) => item.keyRef === key.keyRef);
              const snapshot = row?.snapshot;
              if (!snapshot) {
                issues.add('request');
                continue;
              }
              if (snapshot.rateErrorCode === 'ACCOUNT_QUERY_FAILED' ||
                  latest.accounts?.some((account) => account.ref === key.accountRef && !!account.balanceErrorCode)) {
                issues.add('account');
              }
              if (snapshot.balanceState === 'ERROR' || snapshot.balanceState === 'AUTH_REQUIRED') issues.add('balance');
              if (snapshot.rateErrorCode !== 'ACCOUNT_QUERY_FAILED' && snapshot.rateErrorCode !== 'ACCOUNT_NOT_CONNECTED' &&
                  ['ERROR', 'AUTH_REQUIRED', 'UNMATCHED'].includes(snapshot.rateState)) issues.add('rate');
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
    .flatMap((mutation) => (mutation.state.variables as UpstreamRefreshOptions).channelIds));
  return ids.filter((id) => !pending.has(id));
}
