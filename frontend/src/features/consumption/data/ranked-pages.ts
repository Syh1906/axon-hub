import { useMemo } from 'react';
import { z } from 'zod';
import { hashKey, useInfiniteQuery, useQueryClient, type InfiniteData } from '@tanstack/react-query';
import { graphqlRequest } from '@/gql/graphql';
import { useTranslation } from 'react-i18next';
import { useAuthStore } from '@/stores/authStore';
import { modelResultSchema, resultSchema, type ConsumptionFilter, type ConsumptionMetrics, type ConsumptionResult } from './consumption';
import { consumptionFreshTime, waitForSummary } from './consumption-slices';
import { combineGroupReports, groupReportSchema, type GroupReport } from '@/features/plugins/data/group-report';

export type RankSort = { key: keyof ConsumptionMetrics; direction: 'asc' | 'desc' } | null;
type RankPage = {
  groupReport?: GroupReport | null;
  totalCount: number;
  result: ConsumptionResult | null;
  nextOffset: number | null;
  checkedAt: number;
  resolvedAt: string;
  readyDays: number;
  totalDays: number;
  refreshing: boolean;
};
type Cursor = { offset: number; revision?: string; asOf?: string };

export function useRankedPages(
  input: ConsumptionFilter,
  view: 'usage' | 'leaderboard',
  currentProject: string | null,
  sort: RankSort,
  enabled: boolean,
  groupCatalog = ''
) {
  const { i18n } = useTranslation();
  const client = useQueryClient();
  const project = view === 'usage' ? currentProject : undefined;
  const user = useAuthStore((state) => state.auth.user);
  const search = input.search?.trim().toLowerCase();
  const matchProvider = input.dimension === 'CHANNEL' && !!search;
  const language = i18n.resolvedLanguage ?? i18n.language;
  const providerLabels = useMemo(() => {
    if (!matchProvider) return [];
    const prefix = 'channels.providers.';
    const labels = i18n.getFixedT(language);
    return Object.keys(i18n.getResourceBundle('en', 'translation'))
      .filter(key => key.startsWith(prefix))
      .map(key => ({ provider: key.slice(prefix.length), label: labels(key).toLowerCase() }));
  }, [matchProvider, i18n, language]);
  const providers = useMemo(() => search ? providerLabels.filter(p => p.label.includes(search)).map(p => p.provider) : [], [providerLabels, search]);
  const scope = ['consumption', 'ranked', view, project, user?.id, user?.isOwner, user?.scopes, user?.projects, input, providers];
  if (groupCatalog) scope.push(groupCatalog);
  const queryKey = [...scope, sort];
  const query = useInfiniteQuery<RankPage, Error, InfiniteData<RankPage>, readonly unknown[], Cursor>({
    queryKey,
    meta: { channelLeaderboard: view === 'leaderboard' && input.dimension === 'CHANNEL', groupReport: !!groupCatalog },
    // 同一份榜单换排序时保留表格和展开状态。项目、权限或筛选变化须等待对应结果。
    placeholderData: (previous, query) => query && hashKey(query.queryKey.slice(0, -1)) === hashKey(scope) ? previous : undefined,
    enabled: enabled && !!user && (view === 'leaderboard' || !!project),
    initialPageParam: { offset: 0 } as Cursor,
    queryFn: async ({ pageParam, signal }) => {
      if (!groupCatalog && pageParam.offset > 0 && pageParam.revision && pageParam.asOf) {
        // 首页已核对整榜版本。相同排序下，同一版本的后续页仍是原来的行和模型。
        const loaded = client.getQueryData<InfiniteData<RankPage, Cursor>>(queryKey);
        const index = loaded?.pageParams.findIndex((cursor) => cursor.offset === pageParam.offset && cursor.revision === pageParam.revision);
        const cached = index !== undefined && index >= 0 ? loaded?.pages[index] : undefined;
        if (cached?.result) {
          return {
            ...cached,
            result: {
              ...cached.result,
              resolvedAt: pageParam.asOf,
              rangeEnd: input.period === 'ALL' ? pageParam.asOf : cached.result.rangeEnd,
            },
          };
        }
      }
      const perf = input.dimension === 'MODEL' || (input.dimension === 'CHANNEL' && input.metric === 'COST');
      const metrics = `requestCount totalTokens totalCost pricedRequestCount unpricedRequestCount cacheRequests cacheReadTokens cacheInputTokens cacheHitRate
        ${(input.dimension === 'CHANNEL' || view === 'usage') && input.metric === 'COST' ? 'billedCost channelCost' : ''}
        ${input.metric === 'COST' ? 'avgCostPerMillionTokens avgCostPerRequest' : ''}
        ${input.dimension === 'CHANNEL' ? 'cacheCoefficient' : ''}
        ${perf ? 'successRate avgFirstTokenMs avgTokensPerSecond speedSampleCount' : ''}`;
      const entries =
        input.dimension === 'MODEL'
          ? `entries:modelEntries { id:model name:model metrics { ${metrics} } }`
          : `entries { id name ${input.dimension === 'CHANNEL' ? 'channelRemark channelProvider channelTags duplicateName' : ''} metrics { ${metrics} } models { model metrics { ${metrics} } } }`;
      const document = `query RankedConsumption($input:ConsumptionFilter!, $usage:Boolean!, $offset:Int!, $revision:String, $sort:String, $desc:Boolean!, $providers:[String!], $asOf:Time) {
        consumptionRankedPage(input:$input,projectUsage:$usage,offset:$offset,revision:$revision,sort:$sort,descending:$desc,providerMatches:$providers,asOf:$asOf) {
          ${groupCatalog ? 'groupReport' : ''}
          pending readyDays totalDays refreshing resolvedAt nextOffset totalCount result { revision resolvedAt generatedAt rangeStart rangeEnd timezone currencyCode ${entries} }
        }
      }`;
      const schema = z.object({
        groupReport: groupReportSchema.nullish(),
        pending: z.boolean(),
        readyDays: z.number().int().nonnegative(),
        totalDays: z.number().int().nonnegative(),
        refreshing: z.boolean(),
        totalCount: z.number().int().nonnegative(),
        resolvedAt: z.string(),
        nextOffset: z.number().nullable(),
        result: (input.dimension === 'MODEL' ? modelResultSchema : resultSchema).nullable(),
      });
      let asOf = pageParam.asOf;
      // 兼容旧节点未发布 scope 的 Unix 0／1 秒标记；有修订的游标仍交服务端严格核验。
      if (input.period === 'ALL' && !pageParam.revision && asOf && Date.parse(asOf) <= 1000) asOf = undefined;
      if (!asOf && input.period === 'ALL' && pageParam.offset === 0 && !pageParam.revision) {
        // 每次进度轮询都从首页游标开始；准备期间沿用首次有效边界，避免持续入账让旧读一直追赶。
        const preparing = client.getQueryData<InfiniteData<RankPage, Cursor>>(queryKey)?.pages[0];
        if (preparing && !preparing.result && Date.parse(preparing.resolvedAt) > 1000) asOf = preparing.resolvedAt;
      }
      let delay = 300;
      const started = Date.now();
      for (;;) {
        const sentAt = performance.now();
        const value = await graphqlRequest<{ consumptionRankedPage: unknown }>(
          document,
          {
            input,
            usage: view === 'usage',
            offset: pageParam.offset,
            revision: pageParam.revision,
            sort: sort?.key,
            desc: sort?.direction === 'desc',
            providers,
            asOf,
          },
          project ? { 'X-Project-ID': project } : undefined,
          { signal }
        );
        const page = schema.parse(value.consumptionRankedPage);
        const measure = `axon.${view}.ranking-response`;
        performance.clearMeasures(measure);
        performance.measure(measure, { start: sentAt });
        if (page.result || (page.pending && input.period === 'ALL')) {
          return { ...page, checkedAt: Date.now() };
        }
        if (!page.pending || Date.now() - started > 180000)
          throw Object.assign(new Error('统计汇总尚未完成，请重试'), { extensions: { code: 'STATISTICS_PENDING' } });
        asOf ??= page.resolvedAt;
        await waitForSummary(signal, delay);
        delay = Math.min(1200, delay * 2);
      }
    },
    getNextPageParam: ({ result, nextOffset }): Cursor | undefined =>
      !result || nextOffset === null
        ? undefined
        : {
            offset: nextOffset,
            revision: result.revision,
            asOf: result.resolvedAt,
          },
    staleTime: ({ state }) => {
      const first = state.data?.pages[0];
      if (!first?.result) return 0;
      const fresh = consumptionFreshTime(first.result.resolvedAt, first.result.timezone);
      return Math.max(0, first.checkedAt + fresh - state.dataUpdatedAt);
    },
    refetchInterval: ({ state }) => {
      const first = state.data?.pages[0];
      if (input.period !== 'ALL' || !first || state.error) return false;
      // 首次准备和补账期间只在页面可见时核对进度。
      return !first.result || first.refreshing ? 2000 : false;
    },
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    gcTime: 5 * 60_000,
  });
  const data = useMemo(() => {
    const pages = query.data?.pages;
    if (!pages?.[0]?.result) return undefined;
    return { ...pages[0].result, resolvedAt: pages[0].resolvedAt, entries: pages.flatMap(page => page.result?.entries ?? []) };
  }, [query.data]);
  const first = query.data?.pages[0];
  const groupReport = useMemo(() => groupCatalog && query.data?.pages[0]?.result
    ? combineGroupReports(query.data.pages) : undefined, [groupCatalog, query.data]);
  const preparing = !!first && !first.result;
  return {
    ...query, data, groupReport, totalCount: first?.totalCount, providers,
    isLoading: query.isLoading || (preparing && !query.isError),
    preparation: preparing ? first : undefined,
    refreshing: first?.refreshing ?? false,
  };
}
