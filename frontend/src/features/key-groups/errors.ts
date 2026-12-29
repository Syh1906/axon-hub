import { classifyMutationOutcome } from '@/lib/error-parser';
import i18n from '@/lib/i18n';

const KNOWN_MANAGEMENT_ERRORS: Record<string, string> = {
  'fixed balance changed; reload before saving': 'stale',
  'fixed balance cannot be negative': 'negativeBalance',
  'fixed balance must be empty to disable': 'fixedInUse',
  'invalid fixed credit change': 'fixedAmount',
  'budget schedule changes before the grant deadline': 'grantScheduleChange',
  'existing temporary budget expires at a different time': 'windowChanged',
  'temporary budget window changed; reopen before saving': 'windowChanged',
  'invalid temporary amount': 'invalidGrant',
  'budget amount exceeds storage range': 'invalidGrant',
  'group name already exists': 'duplicateGroup',
  'group changed; reload before saving': 'stale',
  'key changed; reload before saving': 'stale',
  'budget changed; reload before saving': 'stale',
  'budget settings changed; reload before saving': 'stale',
  'group name required': 'nameRequired',
  'name must contain 1 to 128 characters': 'nameRequired',
  'key name must contain 1 to 128 characters': 'nameRequired',
  'service account scopes must be explicitly selected': 'scopesRequired',
  'personal API key can only be modified by its creator or a system owner': 'personalOwnerOnly',
  'personal API key can only be modified by its creator': 'personalOwnerOnly',
  'personal API keys can only be deleted by their creator or a system owner': 'personalOwnerOnly',
  'system key cannot be managed here': 'systemKeyProtected',
  'noauth API key cannot be modified': 'systemKeyProtected',
  'noauth API key cannot be deleted': 'systemKeyProtected',
  'noauth type API key cannot be modified': 'systemKeyProtected',
  'noauth type API key cannot be deleted': 'systemKeyProtected',
  'noauth type API key cannot be rotated': 'systemKeyProtected',
  'operation row already committed with different input': 'operationConflict',
  'only project owner or admin can create user API keys': 'userKeyAdminOnly',
  'permission denied: project API keys require project admin permissions': 'userKeyAdminOnly',
  'insufficient permissions to grant requested scopes': 'scopesInsufficient',
  'insufficient permissions to grant the requested API key scopes': 'scopesInsufficient',
  'template does not belong to current project': 'templateInvalid',
  'template and API key must belong to the same project': 'templateInvalid',
  'template has no profiles': 'templateInvalid',
  'template has no profile': 'templateInvalid',
};

export function managementError(message: string): string {
  if (!message) return '';
  if (KNOWN_MANAGEMENT_ERRORS[message]) {
    return i18n.t('kg.error.' + KNOWN_MANAGEMENT_ERRORS[message]);
  }
  if (message.startsWith('duplicate name in submitted scope:')) {
    return i18n.t('kg.error.duplicateRow');
  }
  const quotedName = message.match(/name '(.*)' already exists/)?.[1] ?? '';
  if (message.startsWith('cannot move group members to ungrouped:')) {
    if (message.includes('already exists')) {
      return i18n.t('kg.error.deleteConflict', { name: quotedName });
    }
    return i18n.t('kg.error.rowFailed');
  }
  if (message.includes('API Key in target group') && message.endsWith('already exists')) {
    return i18n.t('kg.error.duplicateKey', { name: quotedName });
  }
  if (message.startsWith('duplicate key name in group:')) {
    const dupName = message.slice('duplicate key name in group:'.length).trim();
    return i18n.t('kg.error.duplicateKey', { name: dupName });
  }
  const lower = message.toLowerCase();
  if (lower.includes('invalid cidr') || lower.includes('invalid ip')) {
    return i18n.t('kg.error.invalidIP');
  }
  if (
    (lower.includes('only project owner or admin') && lower.includes('user api key')) ||
    lower.includes('project api keys require project admin permissions')
  ) {
    return i18n.t('kg.error.userKeyAdminOnly');
  }
  if (lower.includes('insufficient permissions') && lower.includes('scope')) {
    return i18n.t('kg.error.scopesInsufficient');
  }
  if (
    lower.includes('template') &&
    (lower.includes('current project') || lower.includes('same project') || lower.includes('no profile') || lower.includes('not found'))
  ) {
    return i18n.t('kg.error.templateInvalid');
  }
  return i18n.t('kg.error.rowFailed');
}

export function formatSafeManagementError(error: unknown, fallbackKey = 'kg.error.requestFailed'): string {
  const outcome = classifyMutationOutcome(error);
  if (outcome.kind === 'auth') return '';
  if (outcome.kind === 'local') return outcome.message;
  let base: string;
  if (outcome.kind === 'rejected') {
    if (outcome.code === 'FORBIDDEN') {
      if (outcome.resource === 'api_key_personal_owner') {
        base = i18n.t('kg.error.personalOwnerOnly');
      } else if (outcome.resource === 'api_key_noauth') {
        base = i18n.t('kg.error.systemKeyProtected');
      } else {
        base = i18n.t('common.errors.forbidden');
      }
    } else if (outcome.code === 'CONFLICT') {
      base = i18n.t('kg.error.stale');
    } else if (outcome.code === 'NOT_FOUND') {
      base = i18n.t('apikeys.delete.errors.notFoundOrChanged');
    } else {
      base = i18n.t('common.errors.validationError');
    }
  } else {
    base = i18n.t(fallbackKey);
  }
  const requestId = 'requestId' in outcome ? outcome.requestId : undefined;
  return requestId ? `${base} (${i18n.t('common.loadFailure.requestId', { id: requestId })})` : base;
}
