import { hashKey } from '@tanstack/react-query';
import { graphqlRequest, GraphQLRequestError } from '@/gql/graphql';
import type { PluginUIAction } from './plugin-ui';

type GroupRow = {
  groupID: number;
  name: string;
  version: string;
  value: Record<string, unknown> | null;
  status: string;
};

type Change = Pick<GroupRow, 'groupID' | 'version' | 'value'>;
type Meta = { currencyCode: string; currencyDisplayDecimals: number | null; timezone: string };
type Target = Pick<PluginUIAction, 'pluginID' | 'key' | 'revision'>;

const fields = 'groupID name version value status';
const read = `query PluginGroupConfigs($pluginID:String!, $action:String!, $revision:String!, $ids:[Int!]!, $meta:Boolean!) {
  pluginGroupConfigs(pluginID:$pluginID, action:$action, revision:$revision, groupIDs:$ids) { ${fields} }
  meta: managedGroupUsageMeta(groupRef:0) @include(if:$meta) { currencyCode currencyDisplayDecimals timezone }
}`;
const write = `mutation SavePluginGroupConfigs($pluginID:String!, $action:String!, $revision:String!, $changes:[PluginGroupChangeInput!]!, $validUntil:Time) {
  savePluginGroupConfigs(pluginID:$pluginID, action:$action, revision:$revision, changes:$changes, validUntil:$validUntil) { ${fields} }
}`;

// The parent owns the selection and revision. The frame supplies values only
// for rows it received and cannot choose a project or another installation.
export async function openGroupBridge(
  project: string,
  action: Target,
  ids: number[],
  signal: AbortSignal,
  onSaved: (ids: number[]) => void,
  popover?: { onSaving: (saving: boolean) => void }
) {
  const headers = { 'X-Project-ID': project };
  const target = { pluginID: action.pluginID, action: action.key, revision: action.revision };
  const load = (ids: number[], meta: boolean, signal: AbortSignal, timeoutMs?: number) =>
    graphqlRequest<{ pluginGroupConfigs: GroupRow[]; meta?: Meta }>(read, { ...target, ids, meta }, headers, { signal, timeoutMs });
  const first = await load(ids.slice(0, 100), true, signal);
  const groups = [...first.pluginGroupConfigs];
  for (let i = 100; i < ids.length; i += 100) {
    signal.throwIfAborted();
    groups.push(...(await load(ids.slice(i, i + 100), false, signal)).pluginGroupConfigs);
  }
  const versions = new Map(groups.filter(row => row.status === 'ok').map(row => [row.groupID, row.version]));
  let saving = false;
  async function save(params: Record<string, unknown>, signal: AbortSignal) {
    const { changes, validUntil } = params;
    if (saving || !Array.isArray(changes) || !changes.length || changes.length > 100 ||
        (validUntil != null && typeof validUntil !== 'string')) throw new Error('Invalid group submission');
    const seen = new Set<number>();
    const items = changes.map((item: Change) => {
      if (!item || typeof item.version !== 'string' || seen.has(item.groupID) || versions.get(item.groupID) !== item.version) {
        throw new Error('Invalid group selection');
      }
      seen.add(item.groupID);
      return { groupID: item.groupID, version: item.version, value: item.value };
    });
    saving = true;
    popover?.onSaving(true);
    try {
      let result: GroupRow[];
      try {
        // Reserve time for a read-back within the SDK's 15 second call limit.
        const writeSignal = AbortSignal.any([signal, AbortSignal.timeout(9000)]);
        result = (await graphqlRequest<{ savePluginGroupConfigs: GroupRow[] }>(
          write, { ...target, changes: items, validUntil }, headers, { signal: writeSignal }
        )).savePluginGroupConfigs;
      } catch (error) {
        signal.throwIfAborted();
        if (error instanceof GraphQLRequestError) {
          const code = error.status === 401 || error.status === 403 ? 'FORBIDDEN' : error.extensions?.code;
          if (['FORBIDDEN', 'GROUP_ACTION_CHANGED', 'GROUP_ACCESS_UNAVAILABLE', 'GROUP_PREVIEW_EXPIRED'].includes(code)) {
            return items.map(({ groupID }) => ({ groupID, status: 'failed', error: code }));
          }
          if (!error.status && error.extensions && !['REQUEST_TIMEOUT', 'CLIENT_READ_TIMEOUT'].includes(code)) {
            return items.map(({ groupID }) => ({ groupID, status: 'failed' }));
          }
        }
        // A lost response must never turn an adjustment into another increment.
        const current = (await load([...seen], false, signal, 4500)).pluginGroupConfigs;
        result = current.map((row, i) => ({
          ...row,
          status: row.status === 'ok' && row.version !== items[i].version &&
            hashKey([row.value]) === hashKey([items[i].value]) ? 'saved' : 'unknown',
        }));
      }
      signal.throwIfAborted();
      const done = result.filter(row => row.status === 'saved' || row.status === 'unchanged').map(row => row.groupID);
      for (const id of done) versions.delete(id);
      if (done.length) onSaved(done);
      return result;
    } finally {
      saving = false;
      popover?.onSaving(false);
    }
  }
  const { currencyCode, currencyDisplayDecimals, timezone } = first.meta!;
  return {
    project,
    groupAction: { key: action.key, revision: action.revision },
    context: { groups, currency: currencyCode, currencyDisplayDecimals, timezone, presentation: popover ? 'popover' : 'dialog' },
    save,
  };
}

export type GroupBridge = Awaited<ReturnType<typeof openGroupBridge>>;
