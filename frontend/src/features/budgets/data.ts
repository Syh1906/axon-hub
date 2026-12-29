import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { graphqlRequest } from '@/gql/graphql';
import { LocalValidationError } from '@/lib/error-parser';
import i18n from '@/lib/i18n';
import { useSelectedProjectId } from '@/stores/projectStore';
import { usePermissions } from '@/hooks/usePermissions';
import { budgetGrantRefresh } from './grant-refresh';

export type BudgetPeriod = 'five_hour' | 'daily' | 'weekly' | 'monthly' | 'total';
export type BudgetRule = { period: BudgetPeriod; mode: 'fixed' | 'rolling'; limit: string; minute: number; restoreCalendar?: boolean };
export type BudgetWindow = BudgetRule & {
  temporaryAmount: string;
  temporaryUntil: string | null;
  settled: string;
  reserved: string;
  available: string;
  windowStart: string | null;
  windowEnd: string | null;
  nextReleaseAt: string | null;
  resetAt: string | null;
  canResetCycle: boolean;
  recurring: boolean;
  followingEnd: string | null;
  effectiveSchedule: string;
  timezone: string;
  pendingRule: BudgetRule | null;
  pendingAt: string | null;
};
export type BudgetView = {
  unlimited: boolean;
  fixedAvailable: string | null;
  fixedReserved: string | null;
  spendable: string | null;
  ownerKind: string;
  ownerID: number;
  revision: number;
  timezone: string;
  expiresAt: string | null;
  accountingStartedAt: string | null;
  serverTime: string;
  hasLimits: boolean;
  expired: boolean;
  windows: BudgetWindow[];
};
export type BudgetTarget =
  | { kind: 'key'; ownerID: number; name: string; groupID?: number; canManage: boolean }
  | { kind: 'group'; ownerID: number; name: string };
export const budgetFields = `ownerKind ownerID revision timezone expiresAt accountingStartedAt serverTime hasLimits expired unlimited fixedAvailable fixedReserved spendable windows { period mode minute limit temporaryAmount temporaryUntil settled reserved available windowStart windowEnd nextReleaseAt resetAt canResetCycle recurring followingEnd effectiveSchedule timezone pendingRule { period mode minute limit } pendingAt }`;
export function useBudgetSummaries(ownerIDs: number[], includeGroups = false) {
  const project = useSelectedProjectId();
  const { user } = usePermissions();
  return useQuery<BudgetView[]>({
    queryKey: ['keyBudgets', user?.id, project, 'summaries', ownerIDs, includeGroups],
    enabled: !!project && !!user && ownerIDs.length > 0,
    staleTime: 30_000,
    refetchInterval: ({ state }) =>
      state.data && state.status === 'success' ? budgetGrantRefresh(state.data, state.dataUpdatedAt) : false,
    queryFn: async ({ signal }) =>
      (
        await graphqlRequest<{ apiKeyBudgetSummaries: BudgetView[] }>(
          `query BudgetSummaries($ownerIDs: [Int!]!, $includeGroups: Boolean!) { apiKeyBudgetSummaries(ownerIDs: $ownerIDs, includeGroups: $includeGroups) { ${budgetFields} } }`,
          { ownerIDs, includeGroups },
          { 'X-Project-ID': project! },
          { signal }
        )
      ).apiKeyBudgetSummaries,
  });
}

export function useBudget(target: BudgetTarget, enabled = true, projectId?: string, staleTime = 30_000) {
  const selectedProject = useSelectedProjectId();
  const project = projectId ?? selectedProject;
  const { user } = usePermissions();
  return useQuery<BudgetView>({
    queryKey: ['keyBudgets', user?.id, project, target.kind, target.ownerID],
    enabled: enabled && !!project && !!user && target.ownerID > 0,
    staleTime,
    refetchInterval: ({ state }) =>
      state.data && state.status === 'success' ? budgetGrantRefresh([state.data], state.dataUpdatedAt) : false,
    queryFn: async ({ signal }) =>
      (
        await graphqlRequest<{ apiKeyBudget: BudgetView }>(
          `query Budget($kind: String!, $ownerID: Int!) { apiKeyBudget(kind: $kind, ownerID: $ownerID) { ${budgetFields} } }`,
          { kind: target.kind, ownerID: target.ownerID },
          { 'X-Project-ID': project! },
          { signal }
        )
      ).apiKeyBudget,
  });
}
export type BudgetSettings = { rules: BudgetRule[]; timezone: string; expiresAt: string | null; revision: number; operationID: string };
export type ResetChoice = { action: 'clear' | 'restart' | 'skip'; keepTemporary: boolean };
export type BudgetReset = {
  periods: BudgetPeriod[];
  resetCycle: false;
  revision: number;
  operationID: string;
  options: (ResetChoice & Pick<BudgetWindow, 'period' | 'mode' | 'temporaryUntil'> & { expectedEnd: string | null })[];
};
type ResetPreview = BudgetView & {
  beforeReset: Pick<BudgetWindow, 'period' | 'settled' | 'reserved' | 'available'>[];
};
export function useBudgetMutation(target: BudgetTarget, reset = false) {
  const project = useSelectedProjectId();
  const client = useQueryClient();
  return useMutation({
    mutationFn: async (input: BudgetSettings | BudgetReset) => {
      if (!project) throw new LocalValidationError(i18n.t('apikeys.delete.projectRequired'));
      const field = reset ? 'resetAPIKeyBudget' : 'saveAPIKeyBudget';
      const type = reset ? 'BudgetResetInput' : 'BudgetSettingsInput';
      return graphqlRequest<Record<string, BudgetView>>(
        `mutation ChangeBudget($kind: String!, $ownerID: Int!, $input: ${type}!) { ${field}(kind: $kind, ownerID: $ownerID, input: $input) { ${budgetFields} } }`,
        { kind: target.kind, ownerID: target.ownerID, input },
        { 'X-Project-ID': project }
      );
    },
    // BudgetDialog and BudgetResetDialog handle classified inline errors directly.
    onError: () => {},
    onSuccess: async () => {
      if (reset) return;
      await client.invalidateQueries({ queryKey: ['keyBudgets'] });
      await client.invalidateQueries({ queryKey: ['managedKeyGroups'] });
    },
  });
}
export function hasBudgetLimits(view: BudgetView) {
  return view.unlimited || view.fixedAvailable != null || view.windows.some((rule) => Number(rule.limit) > 0);
}

export function useBudgetResetPreview(target: BudgetTarget, input: BudgetReset, ready: boolean) {
  const project = useSelectedProjectId();
  const { user } = usePermissions();
  return useQuery<ResetPreview>({
    queryKey: ['budgetResetPreview', user?.id, project, target.kind, target.ownerID, input],
    enabled: ready && !!project && input.periods.length > 0,
    retry: false,
    gcTime: 0,
    refetchInterval: ({ state }) =>
      ready && state.data && state.status === 'success' && input.options.some((option) => option.action === 'restart')
        ? 60_000 - (Date.parse(state.data.serverTime) % 60_000)
        : false,
    staleTime: 0,
    queryFn: async ({ signal }) =>
      (
        await graphqlRequest<{ previewAPIKeyBudgetReset: ResetPreview }>(
          `query PreviewBudgetReset($kind:String!,$ownerID:Int!,$input:BudgetResetInput!){
            previewAPIKeyBudgetReset(kind:$kind,ownerID:$ownerID,input:$input){
              ${budgetFields}
              beforeReset { period settled reserved available }
            }
          }`,
          { kind: target.kind, ownerID: target.ownerID, input },
          { 'X-Project-ID': project! },
          { signal }
        )
      ).previewAPIKeyBudgetReset,
  });
}
