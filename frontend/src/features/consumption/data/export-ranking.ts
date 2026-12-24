import { ensureFreshAccessToken } from '@/lib/auth-session';
import type { ConsumptionEntry, ConsumptionFilter, ConsumptionResult } from './consumption';
import type { RankSort } from './ranked-pages';

export const maxLeaderboardExportRows = 50_000;

export class ExportProblem extends Error {
  constructor(code: string, readonly max?: number) { super(code); }
}

export type ExportSelection = {
  groupRevision?: string;
  filter: ConsumptionFilter;
  count: number;
  visibleEntries: ConsumptionEntry[];
  scope: string;
  dates: string;
  entity: string;
  locale: string;
  sort: RankSort;
  providers: string[];
  columns: { key: string; title: string }[];
  decimals?: number | null;
  snapshot: Pick<ConsumptionResult, 'resolvedAt' | 'revision' | 'dayRevisions' | 'currencyCode' | 'timezone'>;
};

async function requestRanking(
  selection: ExportSelection, limit: number | undefined, details: boolean, signal: AbortSignal,
  scope: string, countOnly: boolean,
): Promise<Response> {
  const token = await ensureFreshAccessToken();
  if (!token) throw new Error('forbidden');
  const { filter, sort, snapshot, providers, columns, entity, locale, decimals } = selection;
  const days = snapshot.revision ? undefined : Object.entries(snapshot.dayRevisions ?? {}).sort(([a], [b]) => a.localeCompare(b))
    .map(([start, revision]) => ({ start, revision }));
  const response = await fetch('/admin/leaderboard/export', {
    method: 'POST', signal,
    headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
    body: JSON.stringify({
      ...filter, groupRevision: selection.groupRevision, sort: sort?.key, descending: sort?.direction === 'desc', providers, details, limit, countOnly,
      snapshot: { revision: snapshot.revision, days,
        currency: snapshot.currencyCode, timezone: snapshot.timezone, asOf: snapshot.resolvedAt },
      workbook: { locale, entity, scope, columns, decimals },
    }),
  });
  if (!response.ok) {
    const problem = await response.json().catch(() => ({}));
    throw new ExportProblem(problem.code ?? (response.status === 401 ? 'forbidden' : 'failed'), problem.max);
  }
  return response;
}

export function loadedModelCount(entries: ConsumptionEntry[], count: number) {
  if (count > entries.length) return undefined;
  let models = 0;
  for (let i = 0; i < count; i++) models += entries[i].models.length;
  return models;
}

export async function fetchModelCount(selection: ExportSelection, count: number, signal: AbortSignal): Promise<number> {
  const response = await requestRanking(selection, count, true, signal, selection.scope, true);
  return (await response.json()).modelCount;
}

export async function downloadRanking(
  selection: ExportSelection, limit: number | undefined, details: boolean, signal: AbortSignal, scope: string,
) {
  const response = await requestRanking(selection, limit, details, signal, scope, false);
  const { filter, entity, snapshot } = selection;
  const blob = await response.blob();
  signal.throwIfAborted();
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = `${entity}-${filter.metric.toLowerCase()}-${snapshot.resolvedAt?.slice(0, 10)}.xlsx`;
  link.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}
