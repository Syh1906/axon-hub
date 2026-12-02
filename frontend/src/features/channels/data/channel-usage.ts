import { z } from 'zod';
import { useQuery, type QueryClient } from '@tanstack/react-query';
import { graphqlRequest } from '@/gql/graphql';
import { channelTodayUsageSchema } from './schema';

export function channelTodayUsageQueryOptions(channelIds: string[]) {
  return {
    queryKey: ['channel-today-usage', channelIds],
    enabled: channelIds.length > 0,
    refetchInterval: false as const,
    refetchOnMount: 'always' as const,
    refetchIntervalInBackground: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    staleTime: Infinity,
    gcTime: 5 * 60_000,
    queryFn: async ({ signal }: { signal: AbortSignal }) => {
      const data = await graphqlRequest<{ channelTodayUsage: unknown }>(
        `query ChannelTodayUsage($channelIds: [ID!]!) {
          channelTodayUsage(channelIds: $channelIds) { channelId requestCount unpricedCount pricedCount totalCost timezone currencyCode
            models { model requestCount unpricedCount pricedCount totalTokens totalCost cacheHitRate successRate avgFirstTokenMs avgTokensPerSecond standardCost standardUnpricedCount avgCostPerMillionTokens tokenPricedRequestCount }
          }
        }`,
        { channelIds },
        undefined,
        { signal }
      );
      return z.array(channelTodayUsageSchema).parse(data.channelTodayUsage);
    },
  };
}

export function useChannelTodayUsage(channelIds: string[]) {
  return useQuery(channelTodayUsageQueryOptions(channelIds));
}

// 同一批手动刷新可由多个渠道按钮共用，直到结果写回列表。
const pendingRefreshes = new WeakMap<QueryClient, Map<string, Promise<void>>>();

async function waitForUsage(reads: Iterable<Promise<void>>) {
  const results = await Promise.allSettled(reads);
  const failure = results.find((result) => result.status === 'rejected');
  if (failure?.status === 'rejected') throw failure.reason;
}

export async function refreshChannelTodayUsage(client: QueryClient, channelIds: string[]) {
  const pending = pendingRefreshes.get(client) ?? new Map<string, Promise<void>>();
  pendingRefreshes.set(client, pending);
  const shared = new Set(channelIds.flatMap((id) => pending.get(id) ?? []));
  const requested = new Set(channelIds.filter((id) => !pending.has(id)));
  if (!requested.size) {
    await waitForUsage(shared);
    return;
  }
  const overlapping = client
    .getQueryCache()
    .findAll({ queryKey: ['channel-today-usage'] })
    .filter((query) => (query.queryKey[1] as string[]).some((id) => requested.has(id)));
  // Keep first loads on their observed query keys, including their error/retry
  // lifecycle. Batches which already have data only need the requested IDs.
  const batches = overlapping
    .filter((query) => query.state.data === undefined && (query.getObserversCount() > 0 || query.state.fetchStatus !== 'idle'))
    .map((query) => query.queryKey[1] as string[]);
  const covered = new Set(batches.flat());
  const remaining = [...requested].filter((id) => !covered.has(id));
  if (remaining.length > 0) batches.push(remaining);
  const ids = new Set(batches.flat());
  const blockers = [...ids].flatMap((id) => pending.get(id) ?? []);
  if (blockers.length) {
    // 首次读取需要整批渠道。等重叠批次写回后再计算仍需查询的渠道。
    const next = Promise.allSettled(blockers).then(() => refreshChannelTodayUsage(client, [...requested]));
    await waitForUsage([...shared, next]);
    return;
  }
  const canceled = client.cancelQueries({ predicate: (query) => overlapping.includes(query) });
  const byId = new Map<string, Promise<void>[]>();
  for (const batch of batches) {
    const work = canceled.then(() => fetchBatch(batch));
    for (const id of batch) {
      const reads = byId.get(id) ?? [];
      reads.push(work);
      byId.set(id, reads);
    }
  }
  for (const [id, reads] of byId) {
    const done = waitForUsage(reads).finally(() => pending.delete(id));
    pending.set(id, done);
    shared.add(done);
  }
  await waitForUsage(shared);

  async function fetchBatch(batch: string[]) {
    const rows = await client.fetchQuery({ ...channelTodayUsageQueryOptions(batch), staleTime: 0 });
    const updated = new Map(rows.map((row) => [row.channelId, row]));
    for (const query of client.getQueryCache().findAll({ queryKey: ['channel-today-usage'] })) {
      const ids = query.queryKey[1] as string[];
      if (!ids.some((id) => updated.has(id))) continue;
      client.setQueryData<typeof rows>(query.queryKey, (previous) =>
        previous
          ? previous.map((row) => updated.get(row.channelId) ?? row)
          : ids.every((id) => updated.has(id))
            ? ids.map((id) => updated.get(id)!)
            : undefined
      );
    }
  }
}
