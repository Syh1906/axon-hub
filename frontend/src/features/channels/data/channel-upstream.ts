import { useEffect, useRef } from 'react';
import { z } from 'zod';
import { useIsMutating, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { graphqlRequest } from '@/gql/graphql';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { useErrorHandler } from '@/hooks/use-error-handler';
import {
  channelsNeedingPageRefresh,
  channelsWithoutPendingRefresh,
  readCachedUpstreamStates,
  publishUpstreamStates,
  refreshUpstreamChannels,
  type UpstreamRefreshOptions,
} from './channel-upstream-refresh';
import { channelUpstreamStateSchema, type UpstreamInput } from './schema';
import { refreshChannelTodayUsage } from './channel-usage';
import { loadErrorRequestId } from '@/lib/load-error';

export type { ChannelUpstreamState, UpstreamKey, UpstreamBalance, UpstreamInput } from './schema';

const balanceFields = 'kind amount used limit unlimited currency unit accountRef expiresAt usageStart usageEnd';
export const upstreamStateFields = `channelId provider manualMultiplier keySessionReuse
  accounts { ref name provider accountId hasToken verifiedAt keyCount complete updatedAt balanceErrorCode autoCreated balances { ${balanceFields} } balance { ${balanceFields} } }
  balanceSummary { accountCount knownAccountCount unassignedKeyCount complete balances { ${balanceFields} } }
  settings { enabled costMode refreshIntervalMinutes newAPIManagementURL managementURLRevision }
  keys { keyRef label remark accountRef priority disabled upstreamMultiplier applied { value source provider observedAt }
    snapshot { provider balanceState rateState balanceErrorCode rateErrorCode balanceUpdatedAt balanceCheckedAt rateCheckedAt nextBalanceCheckAt nextRateCheckAt
      balances { ${balanceFields} } account { accountId updatedAt balance { ${balanceFields} }
      } rate { multiplier group observedAt syncedAt validUntil }
    }
  }`;

export function channelUpstreamQueryOptions(channelIds: string[]) {
  return {
    queryKey: ['channel-upstream', channelIds],
    gcTime: 5 * 60_000,
    staleTime: 30_000,
    refetchInterval: 30_000,
    refetchIntervalInBackground: false,
    enabled: channelIds.length > 0,
    queryFn: async ({ signal }: { signal: AbortSignal }) => {
      const data = await graphqlRequest<{ channelUpstreamStates: unknown }>(
        `query ChannelUpstreamStates($channelIds: [ID!]!) { channelUpstreamStates(channelIds: $channelIds) { ${upstreamStateFields} } }`,
        { channelIds },
        undefined,
        { signal }
      );
      return z.array(channelUpstreamStateSchema).parse(data.channelUpstreamStates);
    },
  };
}

export function useChannelUpstreamStates(channelIds: string[]) {
  return useQuery(channelUpstreamQueryOptions(channelIds));
}

export function useUpstreamRefreshPending(channelId?: string) {
  return (
    useIsMutating({
      mutationKey: ['channel-upstream-refresh'],
      predicate: (mutation) =>
        !channelId || (mutation.state.variables as { channelIds?: string[] })?.channelIds?.includes(channelId) === true,
    }) > 0
  );
}

export function useRefreshChannelUpstreams() {
  const queryClient = useQueryClient();
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();
  return useMutation({
    mutationKey: ['channel-upstream-refresh'],
    mutationFn: async (variables: UpstreamRefreshOptions) => {
      const ids = [...new Set(variables.channelIds)];
      if (variables.refreshUsage) {
        void refreshChannelTodayUsage(queryClient, ids).catch((error) => {
          const failure = handleError(error, { showToast: false });
          if (failure.type === 'canceled') return;
          const id = loadErrorRequestId(error);
          toast.error(t('channels.todayUsage.refreshFailed'), {
            id: 'channel-today-usage-refresh-failed',
            description: id ? t('common.loadFailure.requestId', { id }) : failure.message,
          });
        });
      }
      const states = await readCachedUpstreamStates(queryClient, ids,
        (batch) => queryClient.fetchQuery({ ...channelUpstreamQueryOptions(batch), staleTime: 0 }), variables.reuseSnapshot === true);
      return refreshUpstreamChannels(states, variables, async (channelId, keyRef) => {
        const data = await graphqlRequest<{
          refreshChannelUpstreams: { channels: unknown; refreshed: number; skipped: number; failed: number };
        }>(
          `mutation RefreshChannelUpstreams($channelIds: [ID!]!, $force: Boolean!, $includeDisabled: Boolean!, $keyRef: String!, $assignedOnly: Boolean!) {
            refreshChannelUpstreams(channelIds: $channelIds, force: $force, includeDisabled: $includeDisabled, keyRef: $keyRef, assignedOnly: $assignedOnly) {
              channels { ${upstreamStateFields} } refreshed skipped failed
            }
          }`,
          { channelIds: [channelId], keyRef, force: variables.force ?? false, includeDisabled: variables.includeDisabled ?? false, assignedOnly: variables.assignedOnly ?? false }
        );
        return {
          ...data.refreshChannelUpstreams,
          channels: z.array(channelUpstreamStateSchema).parse(data.refreshChannelUpstreams.channels),
        };
      });
    },
    onSuccess: async ({ channels, failed, refreshed, issues, superseded }, variables) => {
      if (variables.reuseSnapshot && !refreshed && !failed && !superseded?.size) return;
      if (!(await publishUpstreamStates(queryClient, channels, { superseded }))) return;
      if (failed && !variables.silent) {
        toast.warning(t('channels.upstream.incomplete', {
          items: issues.map((issue) => t(`channels.upstream.issue.${issue}`)).join(t('channels.upstream.issueSeparator')),
        }));
      } else if (variables.assignedOnly && !variables.silent) {
        const state = channels[0];
        if (refreshed) {
          if (state.balanceSummary.complete) toast.success(t('channels.upstream.balanceChecked'));
          else if (state.balanceSummary.balances.length) toast.warning(t('channels.upstream.partialAccountBalance'));
          else toast.info(t('channels.upstream.noAccountBalance'));
        } else if (state && !state.keys.some((key) => !key.disabled && state.accounts.some((account) => account.ref === key.accountRef))) {
          toast.info(t('channels.upstream.noAssignedKey'));
        } else {
          toast.info(t('channels.upstream.refreshSkipped'));
        }
      }
    },
    onError: (error, variables) => {
      if (!variables.silent) handleError(error, t('channels.upstream.refreshFailed'));
    },
  });
}

export function useRefreshUpstreamOnPage(channelIds: string[], readyIds: ReadonlySet<string>, canWrite: boolean) {
  const queryClient = useQueryClient();
  const { mutate, isPending } = useRefreshChannelUpstreams();
  const lastPage = useRef<string[]>([]);
  const waiting = useRef(new Set<string>());
  useEffect(() => {
    if (lastPage.current !== channelIds) {
      const current = new Set(channelIds);
      for (const id of waiting.current) if (!current.has(id)) waiting.current.delete(id);
      for (const id of channelsNeedingPageRefresh(lastPage.current, channelIds)) waiting.current.add(id);
      lastPage.current = channelIds;
    }
    if (!canWrite || isPending) return;
    // 单批快照失败只延后该批；已成功的渠道沿用原有刷新并发上限。
    const ready = [...waiting.current].filter((id) => readyIds.has(id));
    if (!ready.length) return;
    for (const id of ready) waiting.current.delete(id);
    const ids = channelsWithoutPendingRefresh(queryClient, ready);
    if (ids.length) mutate({ channelIds: ids, silent: true, reuseSnapshot: true, assignedOnly: true });
  }, [channelIds, readyIds, canWrite, isPending, mutate, queryClient]);
}

export function useSaveChannelUpstream(channelId: string) {
  const queryClient = useQueryClient();
  const { handleError } = useErrorHandler();
  const { t } = useTranslation();
  return useMutation({
    mutationFn: async (input: UpstreamInput) => {
      const data = await graphqlRequest<{ updateChannelUpstream: unknown }>(
        `mutation UpdateChannelUpstream($channelId: ID!, $input: UpdateChannelUpstreamInput!) { updateChannelUpstream(channelId: $channelId, input: $input) { ${upstreamStateFields} } }`,
        { channelId, input }
      );
      return channelUpstreamStateSchema.parse(data.updateChannelUpstream);
    },
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['channel-upstream'] });
      queryClient.invalidateQueries({ queryKey: ['channels'] });
      queryClient.invalidateQueries({ queryKey: ['channel', channelId] });
      queryClient.invalidateQueries({ queryKey: ['channelModelPrices'] });
      toast.success(t('channels.upstream.saved'));
    },
    onError: (error) => handleError(error, t('channels.routing.saveFailed')),
  });
}

export async function verifyUpstreamAccount(channelId: string, accountRef: string) {
  const data = await graphqlRequest<{
    verifyChannelUpstreamAccount: { success: boolean; accountId: number | null; requiresAccountId: boolean; errorCode: string };
  }>(
    `mutation VerifyChannelUpstreamAccount($channelId: ID!, $accountRef: String!) {
      verifyChannelUpstreamAccount(channelId: $channelId, accountRef: $accountRef) { success accountId requiresAccountId errorCode }
    }`,
    { channelId, accountRef }
  );
  return data.verifyChannelUpstreamAccount;
}

export function multiplierRange(values: string[]): string {
  if (!values.length) return '—';
  const numbers = values.map(Number);
  const min = Math.min(...numbers),
    max = Math.max(...numbers);
  return min === max ? `${min}×` : `${min}–${max}×`;
}
