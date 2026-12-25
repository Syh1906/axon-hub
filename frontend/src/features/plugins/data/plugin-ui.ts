import { useQuery } from '@tanstack/react-query';
import { graphqlRequest } from '@/gql/graphql';

const PLUGIN_UI_ENTRIES_QUERY = `
  query PluginUIEntries {
    pluginUIEntries {
      groupLeaderboardRevision
      actions {
        pluginID key slot title icon revision supportsBatch
        effect { type entry }
      }
      pages {
        pluginID
        key
        entry
        title
      }
    }
  }
`;

const CREATE_PLUGIN_UI_SESSION_MUTATION = `
  mutation CreatePluginUISession($pluginID: String!, $entry: String!, $groupAction: PluginGroupActionInput) {
    createPluginUISession(pluginID: $pluginID, entry: $entry, groupAction: $groupAction) {
      token
      serverTime
      config
      canWriteKV
    }
  }
`;

export interface PluginUIPage {
  pluginID: string;
  key: string;
  entry: string;
  title: string | Record<string, string>;
}

export interface PluginUIAction {
  pluginID: string;
  key: string;
  slot: 'app.header.actions' | 'key-group.actions';
  supportsBatch: boolean;
  title: string | Record<string, string>;
  icon: 'puzzle' | 'search' | 'activity' | 'settings';
  effect: { type: 'dialog' | 'popover'; entry: string };
  revision: string;
}

export interface PluginUIEntriesResult {
  pluginUIEntries: {
    groupLeaderboardRevision: string;
    pages: PluginUIPage[];
    actions: PluginUIAction[];
  };
}

export interface PluginUISession {
  token: string;
  serverTime: string;
  config: Record<string, unknown>;
  canWriteKV: boolean;
}

export function usePluginUIEntries(enabled = true) {
  return useQuery({
    queryKey: ['pluginUIEntries'],
    enabled,
    queryFn: ({ signal }) => graphqlRequest<PluginUIEntriesResult>(PLUGIN_UI_ENTRIES_QUERY, undefined, undefined, { signal }),
    staleTime: 30_000,
    gcTime: 5 * 60_000,
  });
}

export function createPluginUISession(
  pluginID: string,
  entry: string,
  signal?: AbortSignal,
  group?: { project: string; groupAction: Pick<PluginUIAction, 'key' | 'revision'> }
) {
  return graphqlRequest<{ createPluginUISession: PluginUISession }>(
    CREATE_PLUGIN_UI_SESSION_MUTATION,
    {
      pluginID,
      entry,
      groupAction: group?.groupAction,
    },
    group ? { 'X-Project-ID': group.project } : undefined,
    { signal }
  ).then((result) => result.createPluginUISession);
}

export function pluginFrameSrc(token: string, entry: string) {
  const clean = entry.replace(/^\/+/, '');
  const path = clean
    .split('/')
    .filter((part) => part.length > 0)
    .map((part) => encodeURIComponent(part))
    .join('/');
  return `/admin/plugin-ui/${encodeURIComponent(token)}/${path}`;
}
