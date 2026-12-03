import type { QueryClient } from '@tanstack/react-query';
import type { ConsumptionFilter, ConsumptionResult, ConsumptionMetrics, ConsumptionEntry } from './consumption';

export type SlicePage = {
  days: { start: string; revision: string }[];
  pending: boolean;
  useRankedPage?: boolean;
  resolvedAt: string;
  slices: ConsumptionResult[];
  next: string | null;
  rangeStart: string | null;
  rangeEnd: string;
  timezone: string;
  currencyCode: string;
};

type DayCache = {
  timezone: string;
  currencyCode: string;
  days: Record<string, ConsumptionResult>;
  verified?: { startsByDate: Map<string, string | null>; checkedAt: number; resolvedAt: string };
};

const SUM_FIELDS = [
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
] as const;

const performanceKeys = ['successCount', 'outcomeCount', 'firstTokenSum', 'firstTokenCount', 'speedSum', 'speedSampleCount'] as const;

function addMetrics(a: ConsumptionMetrics, b: ConsumptionMetrics) {
  for (const key of SUM_FIELDS) a[key] += b[key];
  if (b.channelCost != null) a.channelCost = (a.channelCost ?? 0) + b.channelCost;
  if (b.billedCost != null) a.billedCost = (a.billedCost ?? 0) + b.billedCost;
}

function finishMetrics(m: ConsumptionMetrics) {
  const ratio = (a: number, b: number) => (b > 0 ? a / b : null);
  m.avgCostPerRequest = ratio(m.pricedCost, m.pricedRequestCount);
  m.avgCostPerMillionTokens = ratio(m.tokenPricedCost * 1_000_000, m.pricedTokens);
  m.successRate = ratio(m.successCount, m.outcomeCount);
  m.avgFirstTokenMs = ratio(m.firstTokenSum, m.firstTokenCount);
  m.avgTokensPerSecond = ratio(m.speedSum, m.speedSampleCount);
  const hit = ratio(m.cacheReadTokens, m.cacheInputTokens);
  m.cacheHitRate = hit === null ? (m.cacheRequests > 0 ? 0 : null) : Math.max(0, Math.min(1, hit));
  m.cacheCoefficient = null;
  if (m.coefficientSamples > 0) {
    // 与服务端整数计算一致，乘法使用 BigInt，避免中间值越过安全整数范围。
    const scaled = (a: number, b: number) => (b <= 0 ? 0n : (BigInt(Math.max(0, Math.trunc(a))) * 10000n) / BigInt(Math.trunc(b)));
    const clamp = (n: bigint) => (n > 10000n ? 10000n : n);
    const factor = m.coefficientEligible >= 100 ? 10000n : m.coefficientEligible >= 30 ? 6000n : m.coefficientEligible >= 5 ? 3000n : 1000n;
    const confidence = (clamp(scaled(m.coefficientEligible, m.coefficientSamples)) * factor) / 10000n;
    m.cacheCoefficient = Number((clamp(scaled(m.coefficientObserved, m.coefficientTheoretical)) * confidence) / 10000n);
  }
}

// 模型指标相同时，页面与服务端按相同的字符顺序确定前 N 名。
function compareModelNames(a: string, b: string) {
  let index = 0;
  while (index < a.length && index < b.length) {
    const left = a.codePointAt(index)!;
    const right = b.codePointAt(index)!;
    if (left !== right) return left - right;
    index += left > 0xffff ? 2 : 1;
  }
  return a.length - b.length;
}

export function combineConsumptionSlices(
  days: ConsumptionResult[],
  metadata: Pick<SlicePage, 'rangeStart' | 'rangeEnd' | 'timezone' | 'currencyCode'>,
  filter: ConsumptionFilter
): ConsumptionResult {
  const entries = new Map<string, ConsumptionEntry>();
  const models = new Map<string, Map<string, ConsumptionEntry['models'][number]>>();
  const cacheSamples = new Map<string, ConsumptionResult['cacheSamples'][number]>();
  const performanceSamples = new Map<string, ConsumptionResult['performanceSamples'][number]>();
  for (const day of days) {
    for (const sample of day.cacheSamples ?? []) {
      const key = JSON.stringify([sample.channelID, sample.model]);
      const previous = cacheSamples.get(key);
      if (previous) {
        previous.samples += sample.samples;
        previous.eligible += sample.eligible;
        previous.theoretical += sample.theoretical;
        previous.observed += sample.observed;
      } else cacheSamples.set(key, { ...sample });
    }
    for (const sample of day.performanceSamples ?? []) {
      const key = JSON.stringify([sample.channelID, sample.model]);
      const previous = performanceSamples.get(key);
      if (previous) {
        for (const key of performanceKeys) previous.metrics[key] += sample.metrics[key];
      }
      else performanceSamples.set(key, { ...sample, metrics: { ...sample.metrics } });
    }
    for (const entry of day.entries) {
      const existing = entries.get(entry.id);
      if (existing) addMetrics(existing.metrics, entry.metrics);
      else entries.set(entry.id, { ...entry, metrics: { ...entry.metrics }, models: [] });
      if (!models.has(entry.id)) models.set(entry.id, new Map());
      const byModel = models.get(entry.id)!;
      for (const model of entry.models) {
        const existing = byModel.get(model.model);
        if (existing) addMetrics(existing.metrics, model.metrics);
        else byModel.set(model.model, { ...model, metrics: { ...model.metrics } });
      }
    }
  }
  const compareNullable = (a: number | null, b: number | null) => (a === b ? 0 : a === null ? 1 : b === null ? -1 : b - a);
  const compareCost = (a: ConsumptionMetrics, b: ConsumptionMetrics) =>
    filter.dimension === 'CHANNEL' ? compareNullable(a.billedCost, b.billedCost) : b.totalCost - a.totalCost;
  const compare = (a: ConsumptionMetrics, b: ConsumptionMetrics) =>
    filter.metric === 'COST'
      ? compareCost(a, b)
      : (filter.dimension === 'CHANNEL' ? compareNullable(a.cacheCoefficient, b.cacheCoefficient) : 0) ||
        compareNullable(a.cacheHitRate, b.cacheHitRate) ||
        b.requestCount - a.requestCount;
  for (const entry of entries.values()) {
    entry.models = [...models.get(entry.id)!.values()];
  }
  if (filter.dimension === 'CHANNEL') {
    const reset = (m: ConsumptionMetrics) => {
      for (const key of performanceKeys) m[key] = 0;
      m.coefficientSamples = m.coefficientEligible = m.coefficientTheoretical = m.coefficientObserved = 0;
    };
    for (const entry of entries.values()) {
      reset(entry.metrics);
      for (const model of entry.models) reset(model.metrics);
    }
    for (const sample of performanceSamples.values()) {
      const model = models.get(sample.channelID)?.get(sample.model);
      if (!model) continue;
      for (const key of performanceKeys) model.metrics[key] += sample.metrics[key];
    }
    for (const sample of cacheSamples.values()) {
      const entry = entries.get(sample.channelID);
      if (!entry) continue;
      const apply = (m: ConsumptionMetrics) => {
        m.coefficientSamples += sample.samples;
        m.coefficientEligible += sample.eligible;
        m.coefficientTheoretical += sample.theoretical;
        m.coefficientObserved += sample.observed;
      };
      apply(entry.metrics);
      const model = models.get(entry.id)!.get(sample.model);
      if (model) apply(model.metrics);
    }
  }
  for (const entry of entries.values()) {
    for (const model of entry.models) finishMetrics(model.metrics);
    entry.models.sort(
      (a, b) =>
        (filter.metric === 'CACHE'
          ? compareNullable(a.metrics.cacheHitRate, b.metrics.cacheHitRate) || b.metrics.requestCount - a.metrics.requestCount
          : compareCost(a.metrics, b.metrics)) || compareModelNames(a.model, b.model)
    );
    if (filter.dimension === 'CHANNEL' && performanceSamples.size > 0) {
      for (const model of entry.models) {
        for (const key of performanceKeys) entry.metrics[key] += model.metrics[key];
      }
    }
    finishMetrics(entry.metrics);
  }
  return {
    revision: '',
    dayRevisions: Object.fromEntries(days.map((day) => [day.rangeStart!, day.revision])),
    cacheSamples: [...cacheSamples.values()],
    performanceSamples: [...performanceSamples.values()],
    rangeStart: metadata.rangeStart,
    rangeEnd: metadata.rangeEnd,
    timezone: metadata.timezone,
    currencyCode: metadata.currencyCode,
    entries: [...entries.values()].sort((a, b) => compare(a.metrics, b.metrics) || (filter.dimension === 'MODEL' ? compareModelNames(a.id, b.id) : a.id.localeCompare(b.id, 'en', { numeric: true }))),
    generatedAt: days.length
      ? days.reduce((oldest, day) => (Date.parse(day.generatedAt) < Date.parse(oldest) ? day.generatedAt : oldest), days[0].generatedAt)
      : new Date().toISOString(),
    resolvedAt: days.length ? (days[0].resolvedAt ?? days[0].generatedAt) : new Date().toISOString(),
  };
}

const dateFormats = new Map<string, Intl.DateTimeFormat>();

export function reportingDate(at: string | number | Date, timezone: string) {
  let format = dateFormats.get(timezone);
  if (!format) {
    format = new Intl.DateTimeFormat('en-CA', { timeZone: timezone, year: 'numeric', month: '2-digit', day: '2-digit' });
    dateFormats.set(timezone, format);
  }
  return format.format(new Date(at));
}

// 点回刚看过的范围时复用同一次读取；报表时区跨日后按新的自然日重新查询。
export function consumptionFreshTime(resolvedAt: string | undefined, timezone: string | undefined) {
  if (!resolvedAt || !timezone || reportingDate(resolvedAt, timezone) !== reportingDate(Date.now(), timezone)) return 0;
  return 60_000;
}

const addDays = (day: string, count: number) => new Date(Date.parse(`${day}T00:00:00Z`) + count * 86400000).toISOString().slice(0, 10);

const localClockFormats = new Map<string, Intl.DateTimeFormat>();

export function reportingMidnight(day: string, timezone: string) {
  const target = Date.parse(`${day}T00:00:00Z`);
  let clock = localClockFormats.get(timezone);
  if (!clock) {
    clock = new Intl.DateTimeFormat('en-CA', {
      timeZone: timezone, year: 'numeric', month: '2-digit', day: '2-digit',
      hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
    });
    localClockFormats.set(timezone, clock);
  }
  const localTime = (instant: number) => {
    const p = Object.fromEntries(clock.formatToParts(instant).map(part => [part.type, part.value]));
    return Date.parse(`${p.year}-${p.month}-${p.day}T${p.hour}:${p.minute}:${p.second}Z`);
  };
  // 优先用调钟前的偏移求零点，午夜重复时保留第一次出现的时刻。
  let before = target - 86400000;
  let midnight = target - (localTime(before) - before);
  const shown = localTime(midnight);
  if (shown !== target) {
    midnight += target - shown;
    if (localTime(midnight) !== target) {
      // 午夜被跳过，定位前一日与所选日期之间的实际切换时刻。
      let after = target + 86400000;
      while (after - before > 1000) {
        const mid = before + Math.floor((after - before) / 2000) * 1000;
        if (localTime(mid) >= target) after = mid;
        else before = mid;
      }
      midnight = after;
    }
  }
  return new Date(midnight).toISOString();
}

function requestedDates(input: ConsumptionFilter, timezone: string, now: number) {
  const today = reportingDate(now, timezone);
  let start = today,
    end = addDays(today, 1);
  switch (input.period) {
    case 'ALL':
      return null; // 未取得完整最早日期时不猜测全历史覆盖。
    case 'YESTERDAY':
      start = addDays(today, -1);
      end = today;
      break;
    case 'WEEK': {
      const weekday = new Date(`${today}T00:00:00Z`).getUTCDay();
      start = addDays(today, -(weekday + 6) % 7);
      end = addDays(start, 7);
      break;
    }
    case 'MONTH':
      start = `${today.slice(0, 7)}-01`;
      end = new Date(Date.UTC(Number(today.slice(0, 4)), Number(today.slice(5, 7)), 1)).toISOString().slice(0, 10);
      break;
    case 'CUSTOM':
      if (!input.startDate || !input.endDate || input.startDate > input.endDate) return null;
      start = input.startDate;
      end = addDays(input.endDate, 1);
      break;
  }
  return { start, end, today };
}

function cachedRange(input: ConsumptionFilter, cache: DayCache, now: number) {
  if (!cache.verified || now - cache.verified.checkedAt >= 60_000) return null;
  const range = requestedDates(input, cache.timezone, now);
  if (!range) return null;
  const { start, end, today } = range;
  const lastCheckedDay = reportingDate(cache.verified.resolvedAt, cache.timezone);
  if (lastCheckedDay < today && end > lastCheckedDay) return null;
  const coveredEnd = end < addDays(today, 1) ? end : addDays(today, 1);
  if ((Date.parse(coveredEnd) - Date.parse(start)) / 86400000 > Object.keys(cache.days).length) return null;
  const days: ConsumptionResult[] = [];
  // 周、月必须来自一次整段核对；不同读取之间可能发生移组或历史补账。
  for (let date = start; date < coveredEnd; date = addDays(date, 1)) {
    const start = cache.verified.startsByDate.get(date);
    const day = start && cache.days[start];
    if (!day) return null;
    days.push(day);
  }
  if (!days.length) return null;
  return {
    days,
    checkedAt: cache.verified.checkedAt,
    resolvedAt: cache.verified.resolvedAt,
    metadata: {
      timezone: cache.timezone,
      currencyCode: cache.currencyCode,
      rangeStart: reportingMidnight(start, cache.timezone),
      rangeEnd: reportingMidnight(end, cache.timezone),
    },
  };
}

export function getCachedConsumptionRange(client: QueryClient, key: readonly unknown[], input: ConsumptionFilter) {
  if (client.getQueryState(key)?.isInvalidated) return null;
  const cache = client.getQueryData<DayCache>(key);
  return cache && cachedRange(input, cache, Date.now());
}

// 已查看的周期也可能被随后一次跨周期读取纠正，例如本月返回了本周的一笔补账。
export function consumptionDaysChanged(client: QueryClient, key: readonly unknown[], result: ConsumptionResult) {
  const cache = client.getQueryData<DayCache>(key);
  if (!result.dayRevisions || !cache?.verified || cache.verified.resolvedAt === result.resolvedAt) return false;
  if (result.resolvedAt && Date.parse(cache.verified.resolvedAt) < Date.parse(result.resolvedAt)) return false;
  return cache.timezone !== result.timezone || cache.currencyCode !== result.currencyCode ||
    Object.entries(result.dayRevisions).some(([date, revision]) => {
      const day = cache.days[date];
      return day && day.revision !== revision;
    });
}

export type KnownSlice = { start: string; revision: string };
type FetchSlices = (after?: string, known?: KnownSlice[], asOf?: string, verify?: boolean, pendingDates?: string[]) => Promise<SlicePage>;

export function waitForSummary(signal: AbortSignal, delay: number) {
  return new Promise<void>((resolve, reject) => {
    signal.throwIfAborted();
    const cancel = () => {
      clearTimeout(timer);
      reject(signal.reason);
    };
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', cancel);
      resolve();
    }, delay);
    signal.addEventListener('abort', cancel, { once: true });
  });
}

function trimDays(cache: DayCache) {
  let rows = 0;
  for (const [index, date] of Object.keys(cache.days)
    .sort(
      (a, b) =>
        Date.parse(cache.days[b].resolvedAt ?? cache.days[b].generatedAt) -
        Date.parse(cache.days[a].resolvedAt ?? cache.days[a].generatedAt)
    )
    .entries()) {
    rows +=
      cache.days[date].entries.reduce((n, entry) => n + 1 + entry.models.length, 0) +
      cache.days[date].cacheSamples.length +
      cache.days[date].performanceSamples.length;
    if (index >= 90 || rows > 10000) {
      delete cache.days[date];
    }
  }
}

export async function loadConsumptionSlices(
  client: QueryClient,
  key: readonly unknown[],
  input: ConsumptionFilter,
  fetchPage: FetchSlices,
  signal: AbortSignal
): Promise<ConsumptionResult> {
  signal.throwIfAborted();
  // 固定前缀只占一个默认项，任意搜索词和权限范围不会积累全局 defaults。
  client.setQueryDefaults(['consumption', 'days'], { gcTime: 30 * 60000 });
  let cache = client.getQueryData<DayCache>(key);
  const started = Date.now();
  for (let attempt = 0; attempt < 3; attempt++) {
    const rangeDays: ConsumptionResult[] = [];
    let after: string | undefined;
    let first: SlicePage | undefined;
    const used: KnownSlice[] = [];
    let reads = 0;
    do {
      const pageDays = new Map<string, ConsumptionResult>();
      if (cache) for (const value of Object.values(cache.days)) pageDays.set(value.rangeStart!, value);
      let page: SlicePage;
      let pendingDates: string[] | undefined;
      const states = new Map<string, KnownSlice>();
      let delay = 300;
      do {
        signal.throwIfAborted();
        const dates = !pendingDates && cache && requestedDates(input, cache.timezone, first ? Date.parse(first.resolvedAt) : Date.now());
        const from = after ?? first?.rangeStart ?? (dates && cache ? reportingMidnight(dates.start, cache.timezone) : undefined);
        const candidates = pendingDates
          ? pendingDates.flatMap((date) => pageDays.get(date) ?? [])
          : [...pageDays.values()];
        const known = candidates
          .filter(
            (day) =>
              !!day.revision &&
              (!from || day.rangeStart! >= from) &&
              (!dates || reportingDate(day.rangeStart!, cache!.timezone) < dates.end)
          )
          .sort((a, b) => a.rangeStart!.localeCompare(b.rangeStart!))
          .slice(0, 31)
          .map((day) => ({ start: day.rangeStart!, revision: day.revision }));
        reads++;
        page = await fetchPage(after, known, first?.resolvedAt, false, pendingDates);
        signal.throwIfAborted();
        if (page.useRankedPage) {
          return {
            rangeStart: page.rangeStart, rangeEnd: page.rangeEnd, resolvedAt: page.resolvedAt,
            timezone: page.timezone, currencyCode: page.currencyCode, generatedAt: page.resolvedAt,
            revision: '', entries: [], cacheSamples: [], performanceSamples: [], useRankedPage: true,
          };
        }
        first ??= page;
        if (
          page.timezone !== first.timezone ||
          page.currencyCode !== first.currencyCode ||
          page.rangeStart !== first.rangeStart ||
          page.rangeEnd !== first.rangeEnd
        ) {
          throw Object.assign(new Error('统计范围已变化，请重试'), { extensions: { code: 'STATISTICS_RANGE_CHANGED' } });
        }
        for (const day of page.slices) pageDays.set(day.rangeStart!, day);
        for (const state of page.days) states.set(state.start, state);
        if (page.pending) {
          pendingDates = page.days.filter((day) => !day.revision).map((day) => day.start);
          if (Date.now() - started > 180000)
            throw Object.assign(new Error('统计汇总仍在处理，请稍后重试'), { extensions: { code: 'STATISTICS_PENDING' } });
          await waitForSummary(signal, delay);
          delay = Math.min(delay * 2, 1200);
        }
      } while (page.pending);
      const current: ConsumptionResult[] = [];
      for (const state of states.values()) {
        const day = pageDays.get(state.start);
        if (!day || day.revision !== state.revision)
          throw Object.assign(new Error('统计日期数据不完整，请重试'), { extensions: { code: 'INTERNAL_SERVER_ERROR' } });
        current.push(day);
        used.push(state);
      }
      rangeDays.push(...current);
      if (!cache || cache.timezone !== page.timezone || cache.currencyCode !== page.currencyCode)
        cache = { timezone: page.timezone, currencyCode: page.currencyCode, days: {} };
      cache = { ...cache, days: { ...cache.days } };
      for (const day of current) cache.days[day.rangeStart!] = day;
      trimDays(cache);
      if (page.next && after && page.next <= after)
        throw Object.assign(new Error('统计日期未前进，请重试'), { extensions: { code: 'INTERNAL_SERVER_ERROR' } });
      after = page.next ?? undefined;
    } while (after);
    // 在同一数据库读取快照内复核所有已使用日期，避免分页时移组/补价混合前后归属。
    const verified = reads === 1 || !(await fetchPage(undefined, used, first!.resolvedAt, true)).pending;
    signal.throwIfAborted();
    if (verified) {
      const startsByDate = new Map<string, string | null>();
      const clock = new Intl.DateTimeFormat('en-GB', { timeZone: first!.timezone, timeStyle: 'medium', hourCycle: 'h23' });
      for (const day of rangeDays) {
        const start = new Date(day.rangeStart!);
        const date = reportingDate(start, first!.timezone);
        // 午夜调钟可能产生重复日期或非零点起点，这些日期由服务端重新确定范围。
        const uniqueMidnight = !startsByDate.has(date) && clock.format(start) === '00:00:00';
        startsByDate.set(date, uniqueMidnight ? day.rangeStart! : null);
      }
      cache!.verified = { startsByDate, checkedAt: Date.now(), resolvedAt: first!.resolvedAt };
      client.setQueryData(key, cache);
      return { ...combineConsumptionSlices(rangeDays, first!, input), resolvedAt: first!.resolvedAt };
    }
  }
  throw Object.assign(new Error('统计数据正在更新，请重试'), { extensions: { code: 'STATISTICS_RANGE_CHANGED' } });
}
