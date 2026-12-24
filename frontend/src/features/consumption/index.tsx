import { useQueryClient } from '@tanstack/react-query';
import { useEffect, useMemo, useRef, useState } from 'react';
import { BarChart3, Loader2, Search } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { useSelectedProjectId } from '@/stores/projectStore';
import { extractNumberID } from '@/lib/utils';
import { useDebounce } from '@/hooks/use-debounce';
import { Alert, AlertDescription } from '@/components/ui/alert';
import { QueryLoadAlert } from '@/components/query-load-alert';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { Input } from '@/components/ui/input';
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Skeleton } from '@/components/ui/skeleton';
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { Header } from '@/components/layout/header';
import { Main } from '@/components/layout/main';
import { ExportRankingDialog } from './components/export-ranking-dialog';
import { columnsFor, ConsumptionTable, orderedEntries } from './components/consumption-table';
import { ConsumptionDateFilter } from './components/date-filter';
import {
  consumptionQueryInput,
  useConsumption,
  useConsumptionGroupOptions,
  useConsumptionProjects,
  type ConsumptionDateRange,
  type ConsumptionDimension,
  type ConsumptionMetric,
} from './data/consumption';

import { useRankedPages, type RankSort } from './data/ranked-pages';
import { usePluginUIEntries } from '@/features/plugins/data/plugin-ui';
import { isMonth } from '@/features/plugins/data/group-report';

export default function ConsumptionPage({ view = 'leaderboard' }: { view?: 'leaderboard' | 'usage' }) {
  const queryClient = useQueryClient();
  const { t, i18n } = useTranslation();
  const isLeaderboard = view === 'leaderboard';
  const [dimension, setDimension] = useState<ConsumptionDimension>(isLeaderboard ? 'CHANNEL' : 'API_KEY_GROUP');
  const [metric, setMetric] = useState<ConsumptionMetric>('COST');
  const costPreference = isLeaderboard ? 'consumption-leaderboard-show-channel-cost' : 'usage-statistics-show-channel-cost';
  const [showChannelCost, setShowChannelCost] = useState(() => {
    try {
      return localStorage.getItem(costPreference) === 'true';
    } catch {
      return false;
    }
  });
  const channelCostRank = isLeaderboard && dimension === 'CHANNEL' && metric === 'COST';
  const [range, setRange] = useState<ConsumptionDateRange>({ period: 'TODAY' });
  const [projectID, setProjectID] = useState('all');
  const [search, setSearch] = useState('');
  // 缓存命中时表格与容器同时挂载；用状态通知表格绑定已经挂载的容器。
  const [tableScrollElement, setTableScrollElement] = useState<HTMLDivElement | null>(null);
  const debouncedSearch = useDebounce(search, 300);
  const selectedProjectID = useSelectedProjectId();
  const scope = isLeaderboard ? projectID : selectedProjectID;
  const [groupSelection, setGroupSelection] = useState<{ scope: string | null | undefined; id: number } | null>(null);
  const [groupOptionsOpen, setGroupOptionsOpen] = useState(false);
  const groupRef = groupSelection?.scope === scope ? groupSelection?.id : undefined;
  const isKeyDimension = dimension === 'API_KEY' || dimension === 'API_KEY_GROUP';
  const filter = {
    ...range,
    dimension,
    metric,
    groupRef: isKeyDimension ? groupRef : undefined,
    search: (dimension === 'API_KEY' || dimension === 'USER' ? debouncedSearch : search) || undefined,
    projectID: isLeaderboard && projectID !== 'all' ? projectID : undefined,
  };
  const tableScope = JSON.stringify([view, scope, consumptionQueryInput(filter)]);
  const [sortSelection, setSortSelection] = useState<{ scope: string; sort: RankSort } | null>(null);
  const sortScope = JSON.stringify([view, scope, dimension, metric]);
  const rankSort = sortScope === sortSelection?.scope ? sortSelection.sort : null;
  const groupMonth = isLeaderboard && dimension === 'API_KEY_GROUP' && metric === 'COST' && isMonth(range);
  const catalog = usePluginUIEntries(groupMonth);
  const awaitingCatalog = groupMonth && catalog.isPending;
  const groupCatalog = groupMonth ? catalog.data?.pluginUIEntries.groupLeaderboardRevision ?? '' : '';
  const daily = useConsumption(filter, view, selectedProjectID, !groupCatalog && !awaitingCatalog);
  const paged = !!groupCatalog || daily.preferRanked || daily.data?.useRankedPage === true;
  const ranked = useRankedPages({ ...filter, search: debouncedSearch || undefined }, view, selectedProjectID, rankSort, paged && !awaitingCatalog, groupCatalog);
  const report = groupCatalog ? ranked.groupReport : undefined;
  const reportFailed = !!groupCatalog && (catalog.isError || report?.unavailable);
  const { data, isLoading, isFetching, error, refetch } = paged ? ranked : daily;
  const entries = data?.entries;
  const rangeClickedAt = useRef<number | null>(null);
  useEffect(() => {
    if (!data || rangeClickedAt.current === null) return;
    const start = rangeClickedAt.current;
    let frame = requestAnimationFrame(() => {
      frame = requestAnimationFrame(() => {
        const name = `axon.${view}.range-to-paint`;
        performance.clearMeasures(name);
        performance.measure(name, { start });
        rangeClickedAt.current = null;
      });
    });
    return () => cancelAnimationFrame(frame);
  }, [data, view]);
  const visibleEntries = useMemo(() => entries && orderedEntries(entries, paged ? null : rankSort), [entries, paged, rankSort]);
  const projects = useConsumptionProjects(isLeaderboard);
  const groupOptions = useConsumptionGroupOptions(
    { ...filter, dimension: 'API_KEY_GROUP', groupRef: undefined, search: undefined },
    view,
    selectedProjectID,
    isKeyDimension && (groupOptionsOpen || groupRef != null)
  );
  const dimensions: ConsumptionDimension[] = isLeaderboard
    ? ['CHANNEL', 'API_KEY_GROUP', 'MODEL', 'API_KEY', 'USER']
    : ['API_KEY_GROUP', 'MODEL', 'API_KEY', 'USER'];
  const timezone = data?.timezone ?? 'UTC';
  const title = isLeaderboard ? t('consumption.title') : t('sidebar.items.usageStats');
  const formatDate = (value: string | Date) =>
    new Intl.DateTimeFormat(i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US', {
      timeZone: timezone,
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
    }).format(new Date(value));
  let dateLabel = t('consumption.periods.ALL');
  if (data?.rangeStart) {
    const end = new Date(data.rangeEnd);
    const emptyCustomDay = range.period === 'CUSTOM' && end.getTime() === Date.parse(data.rangeStart);
    dateLabel = emptyCustomDay
      ? `${range.startDate} — ${range.endDate}`
      : `${formatDate(data.rangeStart)} — ${formatDate(new Date(end.getTime() - 1))}`;
  }

  function getExportSelection() {
    const result = data;
    const count = paged ? ranked.totalCount : result?.entries.length;
    if (!result || !count || !visibleEntries) return null;
    const entity = t(`consumption.dimensions.${dimension}`);
    const project = projectID === 'all' ? t('consumption.allProjects') : (projects.data?.find(p => p.id === projectID)?.name ?? projectID);
    const group = filter.groupRef == null ? undefined : (groupOptions.data?.find(g => Number(extractNumberID(g.id)) === filter.groupRef)?.name ?? String(filter.groupRef));
    const scope = [entity, t(metric === 'COST' ? 'consumption.costRank' : 'consumption.cacheRank'), project,
      group && t('consumption.export.group', { group }), filter.search && t('consumption.export.search', { search: filter.search }),
      rankSort && t('consumption.export.sort', { column: t(`consumption.columns.${rankSort.key}`), direction: t(`consumption.export.${rankSort.direction}`) }),
    ].filter(Boolean).join(' · ');
    const { resolvedAt, revision, dayRevisions, rangeStart, currencyCode, timezone } = result;
    return {
      filter, count, scope, dates: `${rangeStart ? dateLabel : t('consumption.export.allHistory')} · ${timezone}`,
      entity, locale: i18n.language, sort: rankSort, providers: ranked.providers, visibleEntries,
      groupRevision: report?.revision,
      columns: columnsFor(dimension, metric, view, channelCostRank && showChannelCost).map(c => ({ key: c.key, title: t(`consumption.columns.${c.label ?? c.key}`) })),
      decimals: queryClient.getQueryData<number | null>(['system-currency-display-decimals']),
      snapshot: { resolvedAt, revision, dayRevisions, currencyCode, timezone },
    };
  }

  return (
    <div className='flex flex-1 flex-col overflow-hidden'>
      <Header fixed>
        <div className='flex flex-col gap-1'>
          <h2 className='text-xl font-bold tracking-tight'>{title}</h2>
          <p className='text-muted-foreground text-sm'>{t(isLeaderboard ? 'consumption.description' : 'consumption.usageDescription')}</p>
        </div>
      </Header>
      <Main fixed className='flex min-h-0 flex-col gap-5'>
        <div className='flex shrink-0 flex-wrap items-center justify-between gap-3'>
          <div className='flex flex-wrap items-center gap-3'>
            <ConsumptionDateFilter value={range} onChange={(next) => {
              rangeClickedAt.current = performance.now();
              setRange(next);
            }} timezone={timezone} />
            {data && (
              <span className='text-muted-foreground text-xs'>
                {dateLabel} · {timezone}
              </span>
            )}
          </div>
          {isLeaderboard && (
            <div className='flex flex-wrap items-center gap-2'>
              <Select value={projectID} onValueChange={setProjectID} disabled={projects.isLoading}>
                <SelectTrigger className='w-48' aria-label={t('consumption.project')}>
                  <SelectValue placeholder={t('consumption.allProjects')} />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    <SelectItem value='all'>{t('consumption.allProjects')}</SelectItem>
                    {projects.data?.map((project) => (
                      <SelectItem key={project.id} value={project.id}>
                        {project.name}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
              <ExportRankingDialog
                disabled={!data?.entries.length || search !== debouncedSearch || (paged && ranked.isPlaceholderData) || reportFailed || awaitingCatalog}
                refresh={() => { void refetch(); }}
                getSelection={getExportSelection}
              />
            </div>
          )}
        </div>
        {projects.error && (
          <Alert variant='destructive'>
            <AlertDescription>
              {t('consumption.projectLoadError')}{' '}
              <Button variant='link' onClick={() => projects.refetch()}>
                {t('common.buttons.retry')}
              </Button>
            </AlertDescription>
          </Alert>
        )}
        <div className='bg-card flex min-h-0 flex-1 flex-col gap-4 rounded-2xl p-3 sm:p-4'>
          <Tabs value={dimension} onValueChange={(value) => setDimension(value as ConsumptionDimension)}>
            <TabsList className='consumption-dimensions h-11 w-full justify-start gap-7 rounded-none border-b bg-transparent p-0'>
              {dimensions.map((value) => (
                <TabsTrigger
                  key={value}
                  value={value}
                  className='h-full flex-none rounded-none border-0 border-b-2 border-transparent px-1'
                >
                  {t(`consumption.dimensions.${value}`)}
                </TabsTrigger>
              ))}
            </TabsList>
          </Tabs>
          <div className='flex shrink-0 flex-wrap items-center justify-between gap-3'>
            {isLeaderboard ? (
              <Tabs value={metric} onValueChange={(value) => setMetric(value as ConsumptionMetric)}>
                <TabsList aria-label={t('consumption.metric')}>
                  <TabsTrigger value='COST'>{t('consumption.costRank')}</TabsTrigger>
                  <TabsTrigger value='CACHE'>{t('consumption.cacheRank')}</TabsTrigger>
                </TabsList>
              </Tabs>
            ) : (
              <span className='text-muted-foreground text-sm'>{t('consumption.currentProject')}</span>
            )}
            {isKeyDimension && (
              <Select
                value={String(groupRef ?? 'all')}
                onOpenChange={setGroupOptionsOpen}
                onValueChange={(value) => setGroupSelection(value === 'all' ? null : { scope, id: Number(value) })}
              >
                <SelectTrigger className='w-48' aria-label={t('apikeys.groups.title')}>
                  <SelectValue placeholder={t('consumption.allGroups')} />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    <SelectItem value='all'>{t('consumption.allGroups')}</SelectItem>
                    {groupOptions.isFetching && <SelectItem value='loading' disabled>{t('common.loading')}</SelectItem>}
                    {groupOptions.data?.map((entry) => (
                      <SelectItem key={entry.id} value={String(extractNumberID(entry.id))}>
                        {entry.name}
                      </SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            )}
            {(!isLeaderboard || channelCostRank) && (
              <label className='ml-auto flex cursor-pointer items-center gap-2 text-sm'>
                <Checkbox checked={showChannelCost} onCheckedChange={(checked) => {
                  const visible = checked === true;
                  setShowChannelCost(visible);
                  try {
                    localStorage.setItem(costPreference, JSON.stringify(visible));
                  } catch {
                    // 浏览器禁用存储时，本页仍允许切换显示。
                  }
                  const sortingByChannelCost = sortSelection?.sort?.key === 'channelCost';
                  if (!visible && sortingByChannelCost) setSortSelection(null);
                }} />
                {t('consumption.showChannelCost')}
              </label>
            )}
            <div className='relative w-full sm:w-60'>
              <Search className='text-muted-foreground absolute top-2.5 left-3 size-4' aria-hidden />
              <Input
                type='search'
                value={search}
                onChange={(event) => setSearch(event.target.value)}
                className='pl-9'
                placeholder={t(dimension === 'CHANNEL' ? 'consumption.searchChannel' : 'consumption.search')}
                aria-label={t(dimension === 'CHANNEL' ? 'consumption.searchChannel' : 'consumption.search')}
              />
            </div>
          </div>
          <QueryLoadAlert error={error} hasData={data !== undefined} retrying={isFetching} onRetry={() => { void refetch(); }} />
          {(!error || data) && (
            <div
              ref={setTableScrollElement}
              className='border-border/70 relative min-h-0 flex-1 overflow-auto rounded-xl border'
              aria-busy={isFetching}
            >
              {isLoading || awaitingCatalog ? (
                <div className='flex flex-col gap-4 p-5'>
                  {paged && ranked.preparation && (
                    <p className='text-muted-foreground text-sm' role='status'>
                      {ranked.preparation.totalDays > 0
                        ? t('consumption.preparingDays', { ready: ranked.preparation.readyDays, total: ranked.preparation.totalDays })
                        : t('consumption.preparingHistory')}
                    </p>
                  )}
                  <Skeleton className='h-9 w-full' />
                  {[0, 1, 2, 3].map((row) => (
                    <Skeleton key={row} className='h-14 w-full' />
                  ))}
                </div>
              ) : data && visibleEntries?.length ? (
                <ConsumptionTable
                  key={tableScope}
                  sort={rankSort}
                  showChannelCost={(!isLeaderboard || channelCostRank) && showChannelCost}
                  onSort={(sort) => setSortSelection({ scope: sortScope, sort })}
                  loadMore={paged && ranked.hasNextPage && !ranked.isFetching && !ranked.isError ? ranked.fetchNextPage : undefined}
                  scrollElement={tableScrollElement}
                  view={view}
                  entries={visibleEntries}
                  report={report}
                  dimension={dimension}
                  metric={metric}
                  currencyCode={data.currencyCode}
                  expandable={dimension !== 'MODEL'}
                />
              ) : (
                <div className='text-muted-foreground flex min-h-64 flex-col items-center justify-center gap-3 p-6'>
                  <BarChart3 className='size-8' aria-hidden />
                  <p>{t(search ? 'common.noResults' : 'consumption.empty')}</p>
                </div>
              )}
            </div>
          )}
          {(reportFailed || (groupMonth && catalog.isError)) && (
            <div role='alert' className='text-destructive text-sm'>
              {t('plugins.groups.unavailable')}
              <Button variant='link' size='sm' disabled={catalog.isFetching || isFetching} onClick={async () => {
                const latest = await catalog.refetch();
                if (groupCatalog && latest.data?.pluginUIEntries.groupLeaderboardRevision === groupCatalog) await ranked.refetch();
              }}>
                {t('common.buttons.retry')}
              </Button>
            </div>
          )}
          <div className='text-muted-foreground flex shrink-0 flex-wrap items-center justify-between gap-2 text-xs'>
            <span>
              {dimension === 'MODEL'
                ? t(metric === 'CACHE' ? 'consumption.modelCacheNote' : 'consumption.modelCostNote')
                : t(metric === 'CACHE' ? 'consumption.cacheNote' : dimension === 'CHANNEL' ? 'consumption.channelCostNote' : 'consumption.costNote')}
              {dimension === 'CHANNEL' && <span className='ml-2'>{t('consumption.cacheCoefficientNote')}</span>}
            </span>
            {data && (
              <span className='flex items-center gap-2'>
                {isFetching && <Loader2 className='size-3 animate-spin' role='status' aria-label={t('common.loading')} />}
                {range.period === 'ALL' && ranked.refreshing && t('consumption.refreshingHistory')}
                {t(range.period === 'ALL' ? 'consumption.dataThrough' : 'consumption.updatedAt', {
                  time: new Intl.DateTimeFormat(i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US', {
                    timeZone: timezone,
                    ...(range.period === 'ALL' && { month: '2-digit', day: '2-digit' }),
                    hour: '2-digit',
                    minute: '2-digit',
                    second: '2-digit',
                  }).format(new Date(range.period === 'ALL' && data.resolvedAt ? data.resolvedAt : data.generatedAt)),
                })}
              </span>
            )}
          </div>
        </div>
      </Main>
    </div>
  );
}
