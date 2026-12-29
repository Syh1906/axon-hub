import { extractNumberID } from '@/lib/utils';

export type ApiKeyManageSubject = {
  type: string;
  userID?: string | null;
  user?: { id?: string | null } | null;
};

export type ApiKeyActor = {
  id?: string | null;
  isOwner?: boolean | null;
};

/**
 * Extracts a positive integer entity ID from a GUID string (e.g.
 * "gid://axonhub/User/42") or raw numeric string/number. Returns 0 for null,
 * empty, invalid, or zero IDs (such as orphan "gid://axonhub/User/0").
 */
export function parsePositiveEntityID(id: string | number | null | undefined): number {
  if (typeof id === 'number') {
    return Number.isSafeInteger(id) && id > 0 ? id : 0;
  }
  if (typeof id !== 'string') return 0;
  const trimmed = id.trim();
  if (!trimmed) return 0;
  const numeric = Number(extractNumberID(trimmed));
  return Number.isSafeInteger(numeric) && numeric > 0 ? numeric : 0;
}

/**
 * Unified Plan 1A management guard shared by /project/api-keys and
 * /project/key-groups. Enforces project write permission and blocks system
 * noauth keys; personal keys require either system Owner or matching creator.
 */
export function canManageApiKey(
  key: ApiKeyManageSubject,
  currentUser: ApiKeyActor | null | undefined,
  canWrite: boolean
): boolean {
  if (!canWrite || key.type === 'noauth') return false;
  if (key.type !== 'personal') return true;
  if (currentUser?.isOwner) return true;
  const creatorID = parsePositiveEntityID(key.userID ?? key.user?.id);
  const currentUserID = parsePositiveEntityID(currentUser?.id);
  return creatorID > 0 && creatorID === currentUserID;
}

/**
 * Verifies that every frozen bulk-action target still exists in the live dataset
 * and remains manageable by the current actor.
 */
export function areBulkTargetsManageable<T extends ApiKeyManageSubject & { id: string }>(
  targets: readonly T[],
  liveItems: readonly T[],
  currentUser: ApiKeyActor | null | undefined,
  canWrite: boolean
): boolean {
  if (targets.length === 0) return false;
  const liveById = new Map(liveItems.map((item) => [item.id, item]));
  return targets.every((target) => {
    const live = liveById.get(target.id);
    return !!live && canManageApiKey(live, currentUser, canWrite);
  });
}

/**
 * Shared cross-layer check for creating project-level ("user") API keys,
 * matching backend CanGrantScopes(write_users, write_roles) across system and project scopes.
 */
export function canCreateProjectApiKey(hasScope: (scope: string) => boolean): boolean {
  return hasScope('write_users') && hasScope('write_roles');
}

/**
 * Builds the 3-state scopes patch for service account API key edits:
 * - unchanged normalized set -> omit both fields
 * - cleared to empty -> { clearScopes: true }
 * - changed to non-empty -> { scopes: nextNormalized }
 */
export function buildServiceAccountScopesUpdate(
  initialScopes: string[] | null | undefined,
  nextScopes: string[] | null | undefined
): { scopes?: string[]; clearScopes?: boolean } {
  const normalize = (list: string[] | null | undefined) =>
    Array.from(new Set((list ?? []).map((s) => s.trim()).filter(Boolean))).sort();
  const prev = normalize(initialScopes);
  const next = normalize(nextScopes);
  if (prev.length === next.length && prev.every((v, i) => v === next[i])) {
    return {};
  }
  if (next.length === 0) {
    return { clearScopes: true };
  }
  return { scopes: next };
}
