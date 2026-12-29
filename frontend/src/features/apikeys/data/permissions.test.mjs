import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import test from 'node:test';
import ts from 'typescript';

const require = createRequire(import.meta.url);
const zodUrl = pathToFileURL(require.resolve('zod')).href;

function transpileUrl(relPath, replacements = [], isTsx = false) {
  let code = ts.transpileModule(readFileSync(join(import.meta.dirname, relPath), 'utf8'), {
    fileName: isTsx ? 'file.tsx' : 'file.ts',
    compilerOptions: {
      module: ts.ModuleKind.ESNext,
      target: ts.ScriptTarget.ES2023,
      ...(isTsx ? { jsx: ts.JsxEmit.ReactJSX } : {}),
    },
  }).outputText;
  for (const [from, to] of replacements) {
    code = code.replaceAll(from, to);
  }
  return `data:text/javascript;base64,${Buffer.from(code).toString('base64')}`;
}

const { parsePositiveEntityID, canManageApiKey, canCreateProjectApiKey, buildServiceAccountScopesUpdate } = await import(
  transpileUrl('./permissions.ts', [
    [
      "import { extractNumberID } from '@/lib/utils';",
      "const extractNumberID = (gid) => { const parts = gid.split('/'); return parts[parts.length - 1] || gid; };",
    ],
  ])
);

const loadErrorUrl = transpileUrl('../../../lib/load-error.ts');
const errorParserUrl = transpileUrl('../../../lib/error-parser.ts', [
  ["import { toast } from 'sonner';", 'const toast = { error() {}, warning() {} };'],
  ["'zod'", JSON.stringify(zodUrl)],
  ["import i18n from './i18n';", 'const i18n = { t: (key, opts) => opts ? `${key}:${JSON.stringify(opts)}` : key };'],
  ["'./load-error'", JSON.stringify(loadErrorUrl)],
]);
const errorParser = await import(errorParserUrl);

const deleteDialog = await import(
  transpileUrl(
    '../components/delete-keys-dialog.tsx',
    [
      ["import { jsx as _jsx, jsxs as _jsxs } from \"react/jsx-runtime\";", 'const _jsx = () => null, _jsxs = () => null;'],
      ["import { Trash2 } from 'lucide-react';", 'const Trash2 = null;'],
      ["import { useTranslation } from 'react-i18next';", 'const useTranslation = () => ({ t: (k) => k });'],
      ["'@/lib/error-parser'", JSON.stringify(errorParserUrl)],
      ["import { extractNumberID } from '@/lib/utils';", 'const extractNumberID = (id) => id;'],
      ["import { Alert, AlertDescription } from '@/components/ui/alert';", 'const Alert = null, AlertDescription = null;'],
      ["import { ConfirmDialog } from '@/components/confirm-dialog';", 'const ConfirmDialog = null;'],
      ["import { useDeleteApiKeys } from '../data/apikeys';", 'const useDeleteApiKeys = () => ({});'],
    ],
    true
  )
);

// Need helpers in scope for standalone resolveDeleteErrorMessage transpilation
const { classifyMutationOutcome, LocalValidationError } = errorParser;

test('parsePositiveEntityID handles gid, numeric string, null, empty, and zero safely', () => {
  assert.equal(parsePositiveEntityID('gid://axonhub/User/42'), 42);
  assert.equal(parsePositiveEntityID('15'), 15);
  assert.equal(parsePositiveEntityID('0'), 0);
  assert.equal(parsePositiveEntityID('gid://axonhub/User/0'), 0);
  assert.equal(parsePositiveEntityID(''), 0);
  assert.equal(parsePositiveEntityID(null), 0);
  assert.equal(parsePositiveEntityID(undefined), 0);
  assert.equal(parsePositiveEntityID('abc'), 0);
});

test('canManageApiKey enforces Plan 1A across personal, user, service_account, orphan, and noauth keys', () => {
  const sysOwner = { id: 'gid://axonhub/User/1', isOwner: true };
  const creator = { id: 'gid://axonhub/User/10', isOwner: false };
  const other = { id: 'gid://axonhub/User/20', isOwner: false };

  const personal = { type: 'personal', userID: '10', user: null };
  const orphan = { type: 'personal', userID: null, user: null };
  const zeroOwner = { type: 'personal', userID: '0', user: null };
  const userKey = { type: 'user', userID: '10' };
  const svcKey = { type: 'service_account', userID: '10' };
  const noauthKey = { type: 'noauth', userID: '1' };

  // Write scope is always required
  assert.equal(canManageApiKey(personal, creator, false), false);
  assert.equal(canManageApiKey(personal, sysOwner, false), false);

  // noauth is always blocked
  assert.equal(canManageApiKey(noauthKey, sysOwner, true), false);

  // personal key: creator or system owner only (even when user edge is omitted and only userID is present)
  assert.equal(canManageApiKey(personal, creator, true), true);
  assert.equal(canManageApiKey(personal, sysOwner, true), true);
  assert.equal(canManageApiKey(personal, other, true), false);

  // orphan / userID=0 personal key: only system owner
  assert.equal(canManageApiKey(orphan, sysOwner, true), true);
  assert.equal(canManageApiKey(orphan, creator, true), false);
  assert.equal(canManageApiKey(zeroOwner, sysOwner, true), true);
  assert.equal(canManageApiKey(zeroOwner, creator, true), false);

  // user & service_account keys follow project write scope
  assert.equal(canManageApiKey(userKey, other, true), true);
  assert.equal(canManageApiKey(svcKey, other, true), true);
});

test('classifyMutationOutcome enforces conservative precedence: local > auth > 5xx/uncertain > whitelisted rejected', () => {
  assert.deepEqual(classifyMutationOutcome(new LocalValidationError('select project')), {
    kind: 'local',
    message: 'select project',
  });

  assert.deepEqual(classifyMutationOutcome({ name: 'GraphQLRequestError', status: 401, isAuthError: true, requestId: 'r1' }), {
    kind: 'auth',
    requestId: 'r1',
  });

  // HTTP 500 carrying whitelisted FORBIDDEN extensions MUST stay uncertain (never overridden)
  assert.deepEqual(
    classifyMutationOutcome({
      name: 'GraphQLRequestError',
      status: 500,
      extensions: { code: 'FORBIDDEN', resource: 'api_key_personal_owner' },
      requestId: 'r500',
    }),
    { kind: 'uncertain', requestId: 'r500' }
  );

  // Unknown 403 proxy/WAF response without extensions MUST stay uncertain
  assert.deepEqual(
    classifyMutationOutcome({
      name: 'GraphQLRequestError',
      status: 403,
      message: 'Forbidden',
      requestId: 'rwaf',
    }),
    { kind: 'uncertain', requestId: 'rwaf' }
  );

  // Server timeout stays uncertain
  assert.deepEqual(
    classifyMutationOutcome({
      name: 'GraphQLRequestError',
      extensions: { code: 'REQUEST_TIMEOUT' },
      requestId: 'rto',
    }),
    { kind: 'uncertain', requestId: 'rto' }
  );

  // Trusted HTTP 200 GraphQL FORBIDDEN (status === undefined) -> rejected
  assert.deepEqual(
    classifyMutationOutcome({
      name: 'GraphQLRequestError',
      message: 'denied',
      extensions: { code: 'FORBIDDEN', resource: 'api_key_personal_owner' },
      requestId: 'r200',
    }),
    {
      kind: 'rejected',
      code: 'FORBIDDEN',
      resource: 'api_key_personal_owner',
      message: 'denied',
      requestId: 'r200',
    }
  );

  // Trusted parsed HTTP 403 with extensions -> rejected
  assert.deepEqual(
    classifyMutationOutcome({
      name: 'GraphQLRequestError',
      status: 403,
      message: 'scope missing',
      extensions: { code: 'FORBIDDEN', resource: 'middleware_forbidden' },
      requestId: 'r403',
    }),
    {
      kind: 'rejected',
      code: 'FORBIDDEN',
      resource: 'middleware_forbidden',
      message: 'scope missing',
      requestId: 'r403',
    }
  );
});

test('apiKeySchema preserves userID across parse without stripping it', async () => {
  const schemaSrc = readFileSync(join(import.meta.dirname, './schema.ts'), 'utf8');
  assert.match(schemaSrc, /userID:\s*z\.string\(\)\.nullable\(\)\.optional\(\)/);
  const querySrc = readFileSync(join(import.meta.dirname, './apikeys.ts'), 'utf8');
  const matches = querySrc.match(/\buserID\b/g) ?? [];
  assert.ok(matches.length >= 4, `expected userID in all 4 query/mutation builders, got ${matches.length}`);
});

test('DeleteKeysDialog resolveDeleteErrorMessage maps resources and keeps 5xx conservative', () => {
  const t = (key) => key;
  assert.deepEqual(deleteDialog.resolveDeleteErrorMessage(new LocalValidationError('select project'), t), {
    message: 'select project',
  });
  assert.equal(
    deleteDialog.resolveDeleteErrorMessage({ name: 'GraphQLRequestError', status: 401, isAuthError: true }, t),
    null
  );
  assert.deepEqual(
    deleteDialog.resolveDeleteErrorMessage(
      { name: 'GraphQLRequestError', status: 403, extensions: { code: 'FORBIDDEN', resource: 'api_key_personal_owner' }, requestId: 'req-p' },
      t
    ),
    { message: 'apikeys.delete.errors.personalOwnerOnly', requestId: 'req-p' }
  );
  assert.deepEqual(
    deleteDialog.resolveDeleteErrorMessage(
      { name: 'GraphQLRequestError', status: 403, extensions: { code: 'FORBIDDEN', resource: 'api_key_noauth' }, requestId: 'req-n' },
      t
    ),
    { message: 'apikeys.delete.errors.systemKeyProtected', requestId: 'req-n' }
  );
  assert.deepEqual(
    deleteDialog.resolveDeleteErrorMessage(
      { name: 'GraphQLRequestError', status: 500, extensions: { code: 'FORBIDDEN', resource: 'api_key_personal_owner' }, requestId: 'req-5' },
      t
    ),
    { message: 'apikeys.delete.failed', requestId: 'req-5' }
  );
  assert.deepEqual(
    deleteDialog.resolveDeleteErrorMessage(
      { name: 'GraphQLRequestError', status: 403, message: 'Forbidden', requestId: 'req-w' },
      t
    ),
    { message: 'apikeys.delete.failed', requestId: 'req-w' }
  );
});

test('canCreateProjectApiKey requires both write_users and write_roles across system/project scopes', () => {
  assert.equal(canCreateProjectApiKey((s) => s === 'write_users' || s === 'write_roles'), true);
  assert.equal(canCreateProjectApiKey((s) => s === 'write_users'), false);
  assert.equal(canCreateProjectApiKey((s) => s === 'write_roles'), false);
  assert.equal(canCreateProjectApiKey(() => false), false);
});

test('buildServiceAccountScopesUpdate emits 3-state payload: omit unchanged, clearScopes on empty, scopes on change', () => {
  // Reordered identical set -> omit both fields
  assert.deepEqual(buildServiceAccountScopesUpdate(['read_requests', 'write_api_keys'], ['write_api_keys', 'read_requests']), {});
  assert.deepEqual(buildServiceAccountScopesUpdate(null, []), {});

  // Cleared from non-empty to empty -> explicit clearScopes: true
  assert.deepEqual(buildServiceAccountScopesUpdate(['read_requests'], []), { clearScopes: true });

  // Changed to non-empty -> deduplicated sorted scopes without clearScopes
  assert.deepEqual(buildServiceAccountScopesUpdate(['read_requests'], ['write_api_keys', 'read_requests', 'write_api_keys']), {
    scopes: ['read_requests', 'write_api_keys'],
  });
});

test('read schema tolerates null modelMappings & Role.scopes while import schema remains strict', async () => {
  const schemaMod = await import(
    transpileUrl('./schema.ts', [
      ["'zod'", JSON.stringify(zodUrl)],
      ["import { pageInfoSchema } from '@/gql/pagination';", `import { z as _pz } from ${JSON.stringify(zodUrl)}; const pageInfoSchema = _pz.object({ hasNextPage: _pz.boolean(), hasPreviousPage: _pz.boolean() });`],
      ["import { userSchema } from '@/features/users/data/schema';", `import { z as _uz } from ${JSON.stringify(zodUrl)}; const userSchema = _uz.object({ id: _uz.string() });`],
      ["import { isValidLoadBalanceStrategy, isValidTraceStickyMode, normalizeRoutingPolicyValue, ROUTING_POLICY_DEFAULT } from '@/lib/routing-policy';", "const isValidLoadBalanceStrategy = () => true, isValidTraceStickyMode = () => true, normalizeRoutingPolicyValue = (v) => v, ROUTING_POLICY_DEFAULT = 'default';"],
    ])
  );

  // Read-side profile schema normalizes null/undefined modelMappings to []
  const readProfile = schemaMod.apiKeyProfileReadSchema.parse({ name: 'default', modelMappings: null });
  assert.deepEqual(readProfile.modelMappings, []);
  assert.deepEqual(schemaMod.normalizeApiKeyProfile({ name: 'default', modelMappings: null }).modelMappings, []);

  // Strict import/write schema rejects missing or null modelMappings
  assert.throws(() => schemaMod.apiKeyProfileSchema.parse({ name: 'default', modelMappings: null }));
  assert.throws(() => schemaMod.apiKeyProfileSchema.parse({ name: 'default' }));

  // Role read schema normalizes null scopes to []
  const roleSchemaMod = await import(
    transpileUrl('../../roles/data/schema.ts', [
      ["'zod'", JSON.stringify(zodUrl)],
      ["import { pageInfoSchema } from '@/gql/pagination';", `import { z as _z } from ${JSON.stringify(zodUrl)}; const pageInfoSchema = _z.object({ hasNextPage: _z.boolean() });`],
    ])
  );
  const parsedRole = roleSchemaMod.roleSchema.parse({
    id: '1',
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
    name: 'Viewer',
    scopes: null,
  });
  assert.deepEqual(parsedRole.scopes, []);

  // apiKeySchema preserves top-level userID even when user relation edge is omitted
  const parsedKey = schemaMod.apiKeySchema.parse({
    id: 'gid://axonhub/APIKey/1',
    userID: 'gid://axonhub/User/42',
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
    key: 'ah-test',
    name: 'my-key',
    type: 'personal',
    status: 'enabled',
  });
  assert.equal(parsedKey.userID, 'gid://axonhub/User/42');
});

test('areBulkTargetsManageable rejects removed or demoted live targets', async () => {
  const permMod = await import(
    transpileUrl('./permissions.ts', [["import { extractNumberID } from '@/lib/utils';", 'const extractNumberID = (v) => String(v).split("/").pop();']])
  );
  const targets = [
    { id: '1', type: 'personal', userID: 'gid://axonhub/User/10' },
    { id: '2', type: 'service_account', userID: 'gid://axonhub/User/20' },
  ];
  assert.equal(permMod.areBulkTargetsManageable(targets, targets, { id: 'gid://axonhub/User/10', isOwner: false }, true), true);
  // One target removed from live dataset
  assert.equal(permMod.areBulkTargetsManageable(targets, [targets[0]], { id: 'gid://axonhub/User/10', isOwner: false }, true), false);
  // Actor demoted (cannot manage personal key owned by another user)
  assert.equal(permMod.areBulkTargetsManageable(targets, targets, { id: 'gid://axonhub/User/99', isOwner: false }, true), false);
  // Empty target list
  assert.equal(permMod.areBulkTargetsManageable([], targets, { id: 'gid://axonhub/User/10', isOwner: true }, true), false);
});
