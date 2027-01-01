import { createContext, useCallback, useContext, useEffect, useLayoutEffect, useMemo, useState, useSyncExternalStore, type ReactNode } from 'react';
import { useQueries, useQueryClient, type UseQueryResult } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { usePageVisible } from '@/hooks/use-page-visible';
import { QueryLoadAlert } from '@/components/query-load-alert';
import { createChannelControlStore, type ChannelControlData } from '../data/channel-control-store';
import { channelControlBatches, channelLiveQueryOptions } from '../data/channel-control-query';
import { channelProbeQueryOptions } from '../data/channel-probe';
import { channelUpstreamSummaryOptions, useRefreshUpstreamOnPage } from '../data/channel-upstream';
import { channelTodayUsageQueryOptions } from '../data/channel-usage';
import type { Channel } from '../data/schema';

const ControlStoreContext = createContext<ReturnType<typeof createChannelControlStore> | null>(null);

const CHANNEL_VIEWPORT_BATCH_SIZE = 40;
const ViewportContext = createContext<((ids: string[]) => void) | null>(null);

export function useChannelControlViewport(rows: { id: string }[], first: number, last: number) {
  const report = useContext(ViewportContext);
  useLayoutEffect(() => {
    report?.(rows.slice(first, last + 1).map((row) => row.id));
  }, [report, rows, first, last]);
}

function controlResult<T>({ data, error, refetch, isFetching }: UseQueryResult<T>) {
  return { data, error, refetch, retrying: !!error && isFetching };
}

function upstreamResults<T>(results: UseQueryResult<T>[]) {
  return results.map((result) => ({
    ...controlResult(result),
    ready: result.isSuccess && result.fetchStatus === 'idle',
  }));
}

function controlResults<T>(results: UseQueryResult<T>[]) {
  return results.map(controlResult);
}

function ChannelControlQueries({ ids, batches, active, load, health, upstream, usage, canWrite }: {
  ids: string[]; batches: string[][]; active: ReadonlySet<number>;
  load: boolean; health: boolean; upstream: boolean; usage: boolean; canWrite: boolean;
}) {
  const { t } = useTranslation();
  const visible = usePageVisible();
  const client = useQueryClient();
  const store = useContext(ControlStoreContext)!;
  const usageBatches = useMemo(() => channelControlBatches(ids), [ids]);
  const live = useQueries({ queries: batches.map((batch, i) => ({
    ...channelLiveQueryOptions(batch, load), enabled: visible && active.has(i),
  })), combine: controlResults });
  const probes = useQueries({ queries: batches.map((batch, i) => ({
    ...channelProbeQueryOptions(batch), enabled: visible && health && active.has(i),
  })), combine: controlResults });
  const upstreams = useQueries({ queries: batches.map((batch, i) => {
    const options = channelUpstreamSummaryOptions(batch);
    const polling = visible && active.has(i);
    return {
      ...options,
      enabled: upstream,
      refetchInterval: polling && options.refetchInterval,
      refetchOnWindowFocus: false,
      refetchOnReconnect: polling,
    };
  }), combine: upstreamResults });
  useEffect(() => {
    if (!upstream || !visible) return;
    // 保留入页快照。滚动或返回前台时，仅为当前批次补过期数据，失败由同一查询显示。
    for (const i of active) {
      const batch = batches[i];
      if (batch) void client.fetchQuery(channelUpstreamSummaryOptions(batch)).catch(() => {});
    }
  }, [active, batches, client, upstream, visible]);
  const usages = useQueries({ queries: usageBatches.map((batch) => ({ ...channelTodayUsageQueryOptions(batch), enabled: usage })), combine: controlResults });
  const readyIds = useMemo(() => new Map(upstreams.flatMap((result) =>
    result.ready ? result.data!.map((state) => [state.channelId, state.refreshDue] as const) : []
  )), [upstreams]);
  useRefreshUpstreamOnPage(ids, readyIds, visible && canWrite && upstream);
  useEffect(() => store.retain(ids), [store, ids]);
  useEffect(() => {
    live.forEach((result) => result.data?.forEach((row) => store.publish(row.id, row)));
  }, [store, live]);
  useEffect(() => {
    probes.forEach((result) => result.data?.forEach((row) => store.publish(row.channelID, { probePoints: row.points })));
  }, [store, probes]);
  useEffect(() => {
    upstreams.forEach((result, index) => {
      result.data?.forEach((state) => store.publish(state.channelId, { upstreamState: state }));
      batches[index].forEach((id) => store.publish(id, { upstreamLoadError: !!result.error }));
    });
  }, [store, batches, upstreams]);
  useEffect(() => {
    usages.forEach((result, index) => {
      result.data?.forEach((todayUsage) => store.publish(todayUsage.channelId, { todayUsage }));
      usageBatches[index].forEach((id) => store.publish(id, { todayUsageError: !!result.error }));
    });
  }, [store, usageBatches, usages]);
  const groups = [
    { label: 'channels.readFailure.live', results: live },
    { label: 'channels.readFailure.health', results: health ? probes : [] },
    { label: 'channels.readFailure.upstream', results: upstream ? upstreams : [] },
    { label: 'channels.readFailure.usage', results: usage ? usages : [] },
  ];
  const failed = groups.filter((group) => group.results.some((result) => result.error));
  const failedQueries = failed.flatMap((group) => group.results.filter((result) => result.error));
  return <QueryLoadAlert error={failedQueries[0]?.error} hasData={failedQueries.every((result) => result.data !== undefined)}
    retrying={failedQueries.some((result) => result.retrying)}
    label={failed.length ? t('channels.readFailure.sections', { sections: failed.map((group) => t(group.label)).join(' / ') }) : undefined}
    onRetry={() => { failedQueries.forEach((result) => { void result.refetch(); }); }} />;
}

export function ChannelControlsProvider({ ids, visibility, canWrite, children }: {
  ids: string[]; visibility: Record<string, boolean>; canWrite: boolean; children: ReactNode;
}) {
  const [store] = useState(createChannelControlStore);
  const batches = useMemo(() => channelControlBatches(ids, CHANNEL_VIEWPORT_BATCH_SIZE), [ids]);
  const batchIndex = useMemo(() => {
    const index = new Map<string, number>();
    batches.forEach((batch, i) => batch.forEach((id) => index.set(id, i)));
    return index;
  }, [batches]);
  const [active, setActive] = useState<ReadonlySet<number>>(() => new Set());
  const report = useCallback((visible: string[]) => {
    const next = new Set<number>();
    for (const id of visible) {
      const i = batchIndex.get(id);
      if (i !== undefined) next.add(i);
    }
    setActive((previous) => previous.size === next.size && [...next].every((i) => previous.has(i)) ? previous : next);
  }, [batchIndex]);
  return (
    <ControlStoreContext.Provider value={store}>
      <ChannelControlQueries ids={ids} batches={batches} active={active} load={visibility.load !== false} health={visibility.health !== false}
        upstream={visibility.upstreamBalance !== false || visibility.costMultiplier !== false}
        usage={visibility.todayUsage !== false} canWrite={canWrite} />
      <ViewportContext.Provider value={report}>{children}</ViewportContext.Provider>
    </ControlStoreContext.Provider>
  );
}

const noSubscription = () => () => {};
export function useChannelControlData(channel: Channel, fields: readonly (keyof ChannelControlData)[]) {
  const store = useContext(ControlStoreContext);
  const subscribe = useCallback((notify: () => void) => store?.subscribe(channel.id, notify) ?? noSubscription(), [store, channel.id]);
  const fieldKey = fields.join('|');
  const getSnapshot = useMemo(() => {
    const selectedFields = fieldKey.split('|') as (keyof ChannelControlData)[];
    let previous: ChannelControlData | undefined;
    let selected: ChannelControlData | undefined;
    return () => {
      const next = store?.get(channel.id);
      if (!selected || selectedFields.some((field) => previous?.[field] !== next?.[field])) {
        selected = Object.fromEntries(selectedFields.filter((field) => next && field in next).map((field) => [field, next![field]]));
      }
      previous = next;
      return selected;
    };
  }, [store, channel.id, fieldKey]);
  const state = useSyncExternalStore(subscribe, getSnapshot);
  return useMemo(() => ({ ...channel, ...state }), [channel, state]);
}
