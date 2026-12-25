import { z } from 'zod';

const title = z.union([z.string(), z.record(z.string(), z.string())]);
export const groupReportSchema = z.object({
  revision: z.string(),
  unavailable: z.boolean().optional(),
  month: z.string().optional(),
  currency: z.string().optional(),
  asOf: z.string().optional(),
  validUntil: z.string().optional(),
  unpriced: z.number().optional(),
  blocks: z.array(z.object({
    pluginID: z.string(),
    title,
    unavailable: z.boolean().optional(),
    fields: z.array(z.object({
      key: z.string(),
      title,
      type: z.enum(['money', 'number', 'text']),
      summaryDetailOf: z.string().optional(),
      highlightPositive: z.boolean().optional(),
    })),
    rows: z.array(z.array(z.union([z.number(), z.string(), z.null()]))).nullable(),
  })),
});

export type GroupReport = z.infer<typeof groupReportSchema>;

export function isMonth(range: { period: string; startDate?: string; endDate?: string }) {
  if (range.period === 'MONTH') return true;
  if (range.period !== 'CUSTOM' || !range.startDate?.endsWith('-01') || !range.endDate) return false;
  const next = new Date(range.startDate);
  next.setUTCMonth(next.getUTCMonth() + 1, 0);
  return Number.isFinite(next.getTime()) && next.toISOString().slice(0, 10) === range.endDate;
}

export function combineGroupReports(pages: { groupReport?: GroupReport | null }[]): GroupReport | undefined {
  const first = pages[0]?.groupReport;
  if (!first || pages.some(page => page.groupReport?.revision !== first.revision)) {
    return { revision: '', blocks: [], unavailable: true };
  }
  return {
    ...first,
    unavailable: pages.some(page => page.groupReport?.unavailable),
    blocks: first.blocks.map((block, index) => {
      const parts = pages.map(page => page.groupReport?.blocks[index]);
      if (parts.some(part => part?.pluginID !== block.pluginID || part.unavailable)) {
        return { ...block, unavailable: true, rows: null };
      }
      return { ...block, rows: parts.flatMap(part => part?.rows ?? []) };
    }),
  };
}
