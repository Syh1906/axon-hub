import i18n from '@/lib/i18n';
import { withReadDeadline } from '@/lib/read-deadline';
import { COST_PRICING_EVIDENCE_FIELDS, type CostPricingEvidence } from '@/components/cost-pricing-evidence';
import { budgetFields, type BudgetView } from '@/features/budgets/data';
import type { ChannelType } from '@/features/channels/data/schema';
import type { Request as RequestLog } from '@/features/requests/data/schema';

export type SelfUsageMeta = {
  hasPluginSummary?: boolean;
  apiKeyName: string;
  groupName: string | null;
  apiKeyType: string;
  currencyCode: string;
  currencyDisplayDecimals: number | null;
  timezone: string;
  maxRangeDays: number;
};
export type SelfUsageDisplayMeta = SelfUsageMeta;
export type Usage = {
  successRequests: number;
  failedRequests: number;
  inputTokens: number;
  outputTokens: number;
  cacheReadTokens: number;
  cacheWriteTokens: number;
  reasoningTokens: number;
  totalTokens: number;
  cost: number | null;
  usageRecords: number;
  unpricedRecords: number;
};
export type SelfUsageIdentity = { scopeID: string; apiKeyName: string; groupName: string | null };
export type SelfUsageStats = SelfUsageIdentity & {
  start: string;
  end: string;
  totals: Usage;
  models: { model: string; usage: Usage }[];
  daily: { date: string; usage: Usage }[];
};
export type RequestStatus = 'SUCCESS' | 'FAILED' | 'PROCESSING';
export type SelfUsageCostItem = {
  pricingEvidence?: CostPricingEvidence | null;
  image?: {
    requestedWidth?: number;
    requestedHeight?: number;
    inspectionError?: string;
    width: number;
    height: number;
    tier: string;
    tierSource?: string;
    source: string;
  } | null;
  imageRule?: string;
  unpricedReason?: string;
  unpriced?: boolean;
  itemCode: string;
  promptWriteCacheVariantCode: string | null;
  quantity: number;
  subtotal: number;
  tierBreakdown: { upTo: number | null; units: number; subtotal: number }[];
};
export type UsageRequest = Omit<Usage, 'successRequests' | 'failedRequests'> & {
  apiKeyName: string;
  id: number;
  createdAt: string;
  model: string;
  status: RequestStatus;
  requestStatus: 'pending' | 'processing' | 'completed' | 'failed' | 'canceled';
  callerKeyName: string;
  callerGroupName: string | null;
  channel: {
    name: string;
    provider: string;
    channelType: ChannelType | '';
    tags: string[];
    sessionState: string;
    multiplier: number | null;
    multiplierMixed: boolean;
  } | null;
  modelExecutions: {
    modelID: string;
    upstreamModelID: string | null;
    status: UsageRequest['requestStatus'];
    format: string;
    reasoningEffort: string | null;
    passThroughApplied: boolean;
  }[];
  reasoningEffort: string | null;
  format: string;
  clientSessionID: string | null;
  reasoningEvidence: { requested: string; reported: string } | null;
  resultUnconfirmed: boolean;
  outboundServiceTier: string | null;
  outboundFormat: string | null;
  passThroughApplied: boolean;
  clientStatusCode: number | null;
  retryCount: number;
  cacheWriteTokens5m: number;
  cacheWriteTokens1h: number;
  outputTokensPerSecond: number | null;
  outputRate?: RequestLog['outputRate'];
  outputBatches?: RequestLog['outputBatches'];
  costItems: SelfUsageCostItem[];
  costMultiplier: number | null;
  costMultiplierMixed: boolean;
  stream: boolean;
  latencyMs: number | null;
  firstTokenLatencyMs: number | null;
  streamTiming?: RequestLog['streamTiming'];
};
export type RequestCursor = Pick<UsageRequest, 'createdAt' | 'id'>;
export type RequestPage = SelfUsageIdentity & {
  hasMore: boolean;
  channelVisible: boolean;
  items: UsageRequest[];
  page: number;
  pageSize: number;
  total: number;
};

export class SelfUsageError extends Error {
  constructor(
    message: string,
    public status?: number,
    public code?: string
  ) {
    super(message);
    this.name = 'SelfUsageError';
  }
}

export const summaryFields = `successRequests failedRequests inputTokens outputTokens cacheReadTokens cacheWriteTokens reasoningTokens totalTokens cost usageRecords unpricedRecords`;
const metaQuery = `query SelfUsageMeta { selfUsageMeta { apiKeyName groupName apiKeyType currencyCode currencyDisplayDecimals timezone maxRangeDays } }`;
export const statsQuery = `query SelfUsageStats($start: String!, $end: String!, $sessionID: String, $group: Boolean!) {
  selfUsageStats(start: $start, end: $end, sessionID: $sessionID, group: $group) {
    scopeID apiKeyName groupName start end totals { ${summaryFields} }
    models { model usage { ${summaryFields} } }
    daily { date usage { ${summaryFields} } }
  }
}`;
export const requestsQuery = `query SelfUsageRequests($start: String!, $end: String!, $model: String, $status: SelfUsageRequestStatus, $page: Int, $pageSize: Int, $after: SelfUsageRequestCursor, $sessionID: String, $group: Boolean!) {
  selfUsageRequests(start: $start, end: $end, model: $model, status: $status, page: $page, pageSize: $pageSize, after: $after, sessionID: $sessionID, group: $group) {
    items { clientSessionID resultUnconfirmed outboundServiceTier reasoningEvidence { requested reported } channel { name provider channelType tags sessionState multiplier multiplierMixed } modelExecutions { modelID upstreamModelID status format reasoningEffort passThroughApplied } callerKeyName callerGroupName reasoningEffort format outboundFormat passThroughApplied clientStatusCode retryCount cacheWriteTokens5m cacheWriteTokens1h outputTokensPerSecond outputRate { outputTokens reasoningTokens durationMs } outputBatches { count spanMs } apiKeyName id createdAt model status requestStatus stream latencyMs firstTokenLatencyMs streamTiming { firstEvent firstEventMs durationMs contentEvent contentWriteMs afterContentMs answerWriteMs singleAnswerBatch answerTokensPerSecond attempts } inputTokens outputTokens cacheReadTokens cacheWriteTokens reasoningTokens totalTokens cost usageRecords unpricedRecords costMultiplier costMultiplierMixed costItems { ${COST_PRICING_EVIDENCE_FIELDS} image { width height tier source tierSource requestedWidth requestedHeight inspectionError } imageRule unpriced unpricedReason itemCode promptWriteCacheVariantCode quantity subtotal tierBreakdown { upTo units subtotal } } }
    channelVisible scopeID apiKeyName groupName page pageSize total hasMore
  }
}`;

async function execute<T>(key: string, query: string, variables?: Record<string, unknown>, signal?: AbortSignal): Promise<T> {
  try {
    return await withReadDeadline((boundedSignal) => executeRead<T>(key, query, variables, boundedSignal), signal);
  } catch (error) {
    if (error instanceof DOMException && error.name === 'TimeoutError') throw new SelfUsageError(i18n.t('common.errors.readTimeout'), 408);
    throw error;
  }
}

async function executeRead<T>(key: string, query: string, variables?: Record<string, unknown>, signal?: AbortSignal): Promise<T> {
  const response = await fetch('/self-service/v1/graphql', {
    method: 'POST',
    headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
    body: JSON.stringify({ query, variables }),
    cache: 'no-store',
    signal,
  });
  if (!response.ok) throw new SelfUsageError('HTTP error', response.status);
  const payload = (await response.json()) as { data?: T; errors?: { message: string; extensions?: { code?: string } }[] };
  if (payload.errors?.length) throw new SelfUsageError(payload.errors[0].message, undefined, payload.errors[0].extensions?.code);
  if (!payload.data) throw new SelfUsageError('Empty response');
  return payload.data;
}

export async function fetchMeta(key: string, signal?: AbortSignal): Promise<SelfUsageMeta> {
  return (await execute<{ selfUsageMeta: SelfUsageMeta }>(key, metaQuery, undefined, signal)).selfUsageMeta;
}
export async function fetchStats(key: string, start: string, end: string, signal?: AbortSignal, group = false, sessionID?: string): Promise<SelfUsageStats> {
  return (await execute<{ selfUsageStats: SelfUsageStats }>(key, statsQuery, { start, end, group, sessionID }, signal)).selfUsageStats;
}
export async function fetchRequests(
  key: string,
  start: string,
  end: string,
  model: string | null,
  status: RequestStatus | null,
  page: number,
  signal?: AbortSignal,
  group = false,
  sessionID?: string,
  after?: RequestCursor | null
): Promise<RequestPage> {
  return (
    await execute<{ selfUsageRequests: RequestPage }>(
      key,
      requestsQuery,
      {
        start,
        end,
        model,
        status,
        page,
        pageSize: 20,
        after,
        group,
        sessionID,
      },
      signal
    )
  ).selfUsageRequests;
}

export async function fetchBudgets(key: string, signal?: AbortSignal) {
  return (
    await execute<{ selfUsageBudgets: BudgetView[] }>(
      key,
      `query SelfUsageBudgets { selfUsageBudgets { ${budgetFields} } }`,
      undefined,
      signal
    )
  ).selfUsageBudgets;
}
