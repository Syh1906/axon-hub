import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { graphqlRequest } from '@/gql/graphql';

export const stages = ['received', 'first', 'event', 'retry', 'final'] as const;
export type Stage = (typeof stages)[number];
export const fields = ['text', 'status', 'header', 'json', 'event', 'error', 'attempt', 'model', 'matchedRule'] as const;
export type Condition = { field: (typeof fields)[number]; path?: string; match: 'exact' | 'prefix' | 'contains' | 'regex'; value: string };
export type Action = {
  kind: 'log' | 'error' | 'replace' | 'drop';
  status?: number;
  code?: string;
  message?: string;
  body?: Record<string, unknown>;
  retry?: boolean;
};
export type ReplyRule = {
  name: string;
  enabled: boolean;
  priority: number;
  stage: Stage;
  any?: boolean;
  normalize?: boolean;
  prefixes?: string[];
  rejectIncomplete?: boolean;
  conditions: Condition[];
  actions: Action[];
};
export type ReplyConfig = {
  mode: 'inherit' | 'custom' | 'off';
  rules: ReplyRule[];
  maxBytes?: number;
  waitMs?: number;
  onLimit?: 'pass' | 'error';
};
export type SampleResult = { matched: string[]; rule?: string; terminal?: Action };
export const noticeStart = 'This service has been disabled in this account for violation of Terms of Service.';
export const noticeURL = 'https://antigravity.google.com/appeal';
export const noticeSample = {
  message: {
    role: 'assistant',
    content: [
      {
        type: 'text',
        text: (
          '\nimage ' +
          noticeStart +
          ' Please submit an appeal to continue using this product.\n\nSubmit Appeal: [' +
          noticeURL +
          '\n](' +
          noticeURL +
          '\n)'
        ).replaceAll(' ', '\u00a0'),
      },
    ],
  },
};

export function newRule(name: string, message: string, gemini: boolean): ReplyRule {
  return {
    name,
    enabled: true,
    priority: 20,
    stage: 'first',
    normalize: true,
    prefixes: gemini ? [noticeStart, 'image ' + noticeStart] : [],
    rejectIncomplete: gemini,
    conditions: gemini ? [{ field: 'text', match: 'contains', value: noticeURL }] : [{ field: 'text', match: 'contains', value: '' }],
    actions: [{ kind: 'log' }, { kind: 'error', status: 502, code: 'upstream_reply_rejected', message, retry: false }],
  };
}

const query = 'query ReplyRules($channelID: ID) { replyRules(channelID: $channelID) }';
const save =
  'mutation SaveReplyRules($channelID: ID, $config: JSONRawMessageInput!) { saveReplyRules(channelID: $channelID, config: $config) }';
const test =
  'query TestReplyRules($config: JSONRawMessageInput!, $sample: JSONRawMessageInput!) { testReplyRules(config: $config, sample: $sample) }';

export function useReplyRules(channelID?: string) {
  return useQuery({
    queryKey: ['reply-rules', channelID ?? null],
    queryFn: async ({ signal }) =>
      (await graphqlRequest<{ replyRules: ReplyConfig }>(query, { channelID }, undefined, { signal })).replyRules,
  });
}
export function useSaveReplyRules(channelID?: string) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: (config: ReplyConfig) => graphqlRequest<{ saveReplyRules: boolean }>(save, { channelID, config }),
    onSuccess: async () => {
      await client.invalidateQueries({ queryKey: ['reply-rules', channelID ?? null], exact: true });
    },
    // Callers handle feedback explicitly (list inline toast vs editor modal alert) to avoid duplicate reports.
    onError: () => {},
  });
}
export async function testReplyRules(config: ReplyConfig, sample: unknown) {
  return (await graphqlRequest<{ testReplyRules: SampleResult }>(test, { config, sample })).testReplyRules;
}
