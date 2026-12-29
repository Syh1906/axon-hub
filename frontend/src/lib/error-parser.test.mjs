import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import test from 'node:test';
import { QueryClient, MutationObserver } from '@tanstack/react-query';
import ts from 'typescript';

const require = createRequire(import.meta.url);
const zodUrl = pathToFileURL(require.resolve('zod')).href;

const loadErrorUrl = `data:text/javascript;base64,${Buffer.from(
  ts.transpileModule(readFileSync(join(import.meta.dirname, './load-error.ts'), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
  }).outputText
).toString('base64')}`;

const errorParserCode = ts
  .transpileModule(readFileSync(join(import.meta.dirname, './error-parser.ts'), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
  })
  .outputText.replaceAll(
    "import { toast } from 'sonner';",
    'export const __toasts = []; const toast = { error(msg, opts) { __toasts.push({ msg, opts }); } };'
  )
  .replaceAll("'zod'", JSON.stringify(zodUrl))
  .replaceAll("import i18n from './i18n';", 'const i18n = { t: (k, p) => (p && Object.keys(p).length > 0) ? `${k}:${JSON.stringify(p)}` : k };')
  .replaceAll("'./load-error'", JSON.stringify(loadErrorUrl));

const errorParserUrl = `data:text/javascript;base64,${Buffer.from(errorParserCode).toString('base64')}`;
const {
  __toasts,
  LocalValidationError,
  classifyMutationOutcome,
  formatSafeGraphQLError,
  formatInlineError,
  notifyGraphQLError,
  parseGraphQLErrors,
} = await import(errorParserUrl);

function resetToasts() {
  __toasts.length = 0;
}

test('formatSafeGraphQLError and notifyGraphQLError suppress AbortError and transport-handled auth, but surface unhandled 401/UNAUTHENTICATED', () => {
  resetToasts();
  const abort = new DOMException('aborted', 'AbortError');
  assert.equal(formatSafeGraphQLError(abort).kind, 'canceled');
  assert.equal(notifyGraphQLError(abort).kind, 'canceled');
  assert.equal(notifyGraphQLError({ message: 'unauthorized', status: 401, isAuthError: true }).kind, 'auth');
  assert.equal(__toasts.length, 0);

  // Unhandled 401 (e.g. REST ApiError without transport logout/redirect) still surfaces safe session-expired copy.
  const rest401 = notifyGraphQLError({ message: 'Unauthorized', status: 401 });
  assert.equal(rest401.kind, 'auth');
  assert.equal(rest401.message, 'common.errors.sessionExpired');
  assert.equal(__toasts.length, 1);

  resetToasts();
  const unauthGql = notifyGraphQLError({ message: 'unauthenticated', extensions: { code: 'UNAUTHENTICATED' } });
  assert.equal(unauthGql.kind, 'auth');
  assert.equal(unauthGql.message, 'common.errors.sessionExpired');
  assert.equal(__toasts.length, 1);
});

test('HTTP 304 reports once, 403 maps middleware/business errors safely, and 5xx overrides whitelisted codes', () => {
  resetToasts();
  const r304 = notifyGraphQLError({ status: 304, requestId: 'ar-12345678-1234-1234-1234-123456789abc' });
  assert.equal(r304.message, 'common.errors.contentNotModified');
  assert.equal(__toasts.length, 1);

  resetToasts();
  // HTTP 403 with explicit middleware error message / FORBIDDEN code maps safely without leaking raw SQL
  const middleware403Err = {
    name: 'GraphQLRequestError',
    status: 403,
    message: 'project access denied',
    extensions: { code: 'FORBIDDEN', resource: 'middleware_forbidden' },
    requestId: 'ar-12345678-1234-1234-1234-123456789ab1',
  };
  assert.equal(classifyMutationOutcome(middleware403Err).kind, 'rejected');
  const r403Middleware = formatSafeGraphQLError(middleware403Err);
  assert.equal(r403Middleware.kind, 'graphql');
  assert.equal(r403Middleware.message, 'common.errors.forbidden');
  assert.equal(r403Middleware.requestId, 'ar-12345678-1234-1234-1234-123456789ab1');

  // Non-JSON / uncoded HTTP 403 stays conservative (uncertain outcome, does not leak HTML/proxy body)
  const nonJson403 = {
    name: 'GraphQLRequestError',
    status: 403,
    message: '<html>403 Forbidden by Cloudflare WAF</html>',
    requestId: 'ar-12345678-1234-1234-1234-123456789ab2',
  };
  assert.equal(classifyMutationOutcome(nonJson403).kind, 'uncertain');
  const r403Html = formatSafeGraphQLError(nonJson403);
  assert.equal(r403Html.message, 'common.errors.forbidden');
  assert.doesNotMatch(r403Html.message, /Cloudflare/);

  // HTTP 500 must NEVER leak raw SQL/backend message or be classified as deterministic rejection even with INVALID_INPUT
  const raw500 = {
    name: 'GraphQLRequestError',
    status: 500,
    message: 'pq: relation "secrets" does not exist',
    extensions: { code: 'INVALID_INPUT' },
    requestId: 'ar-12345678-1234-1234-1234-123456789abd',
  };
  assert.equal(classifyMutationOutcome(raw500).kind, 'uncertain');
  const r500 = notifyGraphQLError(raw500);
  assert.equal(r500.message, 'common.errors.internalServerError');
  assert.equal(__toasts.length, 1);
  assert.match(__toasts[0].opts.description, /ar-12345678-1234-1234-1234-123456789abd/);

  // Unknown generic Error must not leak raw message
  const inline = formatInlineError(new Error('raw internal stack detail'));
  assert.equal(inline, 'common.errors.somethingWentWrong');
  // LocalValidationError preserves explicit user-facing message
  assert.equal(formatInlineError(new LocalValidationError('select a project')), 'select a project');
});

test('QueryClient + MutationObserver enforces single toast, inline suppression, rollback, silent flag, and business failure non-duplication', async () => {
  const client = new QueryClient({
    defaultOptions: {
      mutations: {
        onError: (error) => {
          notifyGraphQLError(error);
        },
      },
    },
  });

  // 1. Default rule: mutation without hook-level onError reports once via global default
  resetToasts();
  const defaultObs = new MutationObserver(client, {
    mutationFn: async () => {
      throw {
        name: 'GraphQLRequestError',
        message: 'personal API keys can only be modified by their creator',
        status: 403,
        extensions: { code: 'FORBIDDEN', resource: 'api_key_personal_owner' },
        requestId: 'ar-12345678-1234-1234-1234-123456789abe',
      };
    },
  });
  await assert.rejects(() => defaultObs.mutate());
  assert.equal(__toasts.length, 1);
  assert.equal(__toasts[0].msg, 'kg.error.personalOwnerOnly');

  // 2. Inline-only dialog rule: hook-level onError: () => {} suppresses global default toast
  resetToasts();
  const inlineObs = new MutationObserver(client, {
    mutationFn: async () => {
      throw { name: 'GraphQLRequestError', message: 'forbidden', status: 403, extensions: { code: 'FORBIDDEN' } };
    },
    onError: () => {},
  });
  await assert.rejects(() => inlineObs.mutate());
  assert.equal(__toasts.length, 0);

  // 3. Optimistic rollback rule: rollback + explicit notifyGraphQLError fires exactly once
  resetToasts();
  let rolledBack = false;
  const rollbackObs = new MutationObserver(client, {
    mutationFn: async () => {
      throw { name: 'GraphQLRequestError', message: 'conflict', extensions: { code: 'CONFLICT' } };
    },
    onError: (error) => {
      rolledBack = true;
      notifyGraphQLError(error);
    },
  });
  await assert.rejects(() => rollbackObs.mutate());
  assert.equal(rolledBack, true);
  assert.equal(__toasts.length, 1);
  assert.equal(__toasts[0].msg, 'common.errors.conflict');

  // 4. Silent flag rule: variables.silent suppresses toast while non-silent reports once
  resetToasts();
  const silentObs = new MutationObserver(client, {
    mutationFn: async (_vars) => {
      throw { name: 'GraphQLRequestError', message: 'forbidden', extensions: { code: 'FORBIDDEN' } };
    },
    onError: (error, vars) => {
      if (!vars?.silent) notifyGraphQLError(error);
    },
  });
  await assert.rejects(() => silentObs.mutate({ silent: true }));
  assert.equal(__toasts.length, 0);
  await assert.rejects(() => silentObs.mutate({ silent: false }));
  assert.equal(__toasts.length, 1);

  // 5. Business success: false in onSuccess does not trigger global onError (single toast only)
  resetToasts();
  const businessFailObs = new MutationObserver(client, {
    mutationFn: async () => ({ success: false, error: 'proxy unreachable' }),
    onSuccess: (data) => {
      if (!data.success) {
        __toasts.push({ msg: data.error, opts: undefined });
      }
    },
  });
  const res = await businessFailObs.mutate();
  assert.equal(res.success, false);
  assert.equal(__toasts.length, 1);
  assert.equal(__toasts[0].msg, 'proxy unreachable');

  client.clear();
});

test('INVALID_INPUT masks arbitrary DB/SQLSTATE strings and DUPLICATE_NAME/ALREADY_EXISTS classify as rejected', () => {
  for (const raw of [
    'pq: relation "api_keys" does not exist',
    'ent: constraint failed: UNIQUE constraint failed: api_keys.name',
    'duplicate key value violates unique constraint "api_keys_name_key"',
    'SQLSTATE 23505: unique constraint failed: api_keys.name',
    'ERROR: null value in column "key" violates not-null constraint',
    "Error 1062 (23000): Duplicate entry 'secret' for key 'api_keys.name'",
  ]) {
    const formatted = formatSafeGraphQLError({
      name: 'GraphQLRequestError',
      status: 200,
      message: raw,
      extensions: { code: 'INVALID_INPUT' },
      requestId: 'ar-db-leak',
    });
    assert.equal(formatted.kind, 'graphql');
    assert.equal(formatted.message, 'common.errors.validationError');
  }

  for (const code of ['DUPLICATE_NAME', 'ALREADY_EXISTS']) {
    const outcome = classifyMutationOutcome({
      name: 'GraphQLRequestError',
      status: 200,
      message: 'already exists',
      extensions: { code },
    });
    assert.equal(outcome.kind, 'rejected');
    assert.equal(outcome.code, code);
  }
});

test('parseGraphQLErrors ignores AbortError, ZodError, LocalValidationError, and plain Error without extensions', async () => {
  const { z } = await import(zodUrl);
  let zodErr;
  try {
    z.object({ name: z.string() }).parse({ name: 123 });
  } catch (e) {
    zodErr = e;
  }
  const abortErr = new DOMException('Aborted', 'AbortError');
  assert.deepEqual(parseGraphQLErrors(abortErr), []);
  assert.deepEqual(parseGraphQLErrors(zodErr), []);
  assert.deepEqual(parseGraphQLErrors(new LocalValidationError('missing project')), []);
  assert.deepEqual(parseGraphQLErrors(new Error('plain runtime error')), []);

  const gqlErrors = parseGraphQLErrors({
    name: 'GraphQLRequestError',
    message: 'forbidden',
    extensions: { code: 'FORBIDDEN' },
  });
  assert.equal(gqlErrors.length, 1);
  assert.equal(gqlErrors[0].code, 'FORBIDDEN');

  // Non-string extensions.code must never leak through as a non-string code
  const malformedCode = parseGraphQLErrors({
    name: 'GraphQLRequestError',
    message: 'bad code',
    extensions: { code: 12345 },
  });
  assert.equal(malformedCode.length, 1);
  assert.equal(malformedCode[0].code, 'INTERNAL_SERVER_ERROR');
});

test('useErrorHandler invokes onErrorCode/onDuplicate, skips non-GraphQL errors, and forwards fallbackKey', async () => {
  const hookSource = ts
    .transpileModule(readFileSync(join(import.meta.dirname, '../hooks/use-error-handler.ts'), 'utf8'), {
      compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
    })
    .outputText.replaceAll("import { useCallback } from 'react';", 'const useCallback = (fn) => fn;')
    .replaceAll("'@/lib/error-parser'", JSON.stringify(errorParserUrl));
  const { useErrorHandler } = await import(
    `data:text/javascript;base64,${Buffer.from(hookSource).toString('base64')}`
  );
  const { handleError } = useErrorHandler();

  // AbortError does not invoke onErrorCode or emit toast
  resetToasts();
  let codeCalled = false;
  const abortRes = handleError(new DOMException('Aborted', 'AbortError'), {
    onErrorCode: () => {
      codeCalled = true;
    },
  });
  assert.equal(codeCalled, false);
  assert.equal(abortRes.type, 'canceled');
  assert.equal(__toasts.length, 0);

  // Unknown error forwards fallbackKey
  resetToasts();
  const fallbackRes = handleError(new Error('unexpected failure'), {
    fallbackKey: 'common.errors.loadFailed',
    showToast: true,
  });
  assert.equal(fallbackRes.message, 'common.errors.loadFailed');
  assert.equal(__toasts.length, 1);
  assert.equal(__toasts[0].msg, 'common.errors.loadFailed');

  // onErrorCode returning true handles error and suppresses toast
  resetToasts();
  let capturedCode = '';
  const handledRes = handleError(
    { name: 'GraphQLRequestError', message: 'conflict', extensions: { code: 'CONFLICT' } },
    {
      onErrorCode: (code) => {
        capturedCode = code;
        return true;
      },
    }
  );
  assert.equal(capturedCode, 'CONFLICT');
  assert.equal(handledRes.handled, true);
  assert.equal(__toasts.length, 0);

  // onDuplicate receives structured duplicate metadata and suppresses toast
  resetToasts();
  let dupInfo = null;
  const dupRes = handleError(
    {
      name: 'GraphQLRequestError',
      message: 'duplicate',
      extensions: { code: 'DUPLICATE_NAME', resource: 'api_key', field: 'name', value: 'prod' },
    },
    {
      onDuplicate: (info) => {
        dupInfo = info;
      },
    }
  );
  assert.deepEqual(dupInfo, { resource: 'api_key', field: 'name', value: 'prod' });
  assert.equal(dupRes.type, 'duplicate');
  assert.equal(__toasts.length, 0);

  // HTTP 500 carrying DUPLICATE_NAME/CONFLICT must bypass onDuplicate/onErrorCode and report server error
  resetToasts();
  let dupCalledOn500 = false;
  let codeCalledOn500 = false;
  const server500Dup = handleError(
    {
      name: 'GraphQLRequestError',
      status: 500,
      requestId: 'req-500-dup',
      message: 'duplicate',
      extensions: { code: 'DUPLICATE_NAME', resource: 'template', field: 'name', value: 'leaked' },
    },
    {
      onDuplicate: () => {
        dupCalledOn500 = true;
      },
      onErrorCode: () => {
        codeCalledOn500 = true;
        return true;
      },
    }
  );
  assert.equal(dupCalledOn500, false);
  assert.equal(codeCalledOn500, false);
  assert.equal(server500Dup.type, 'unknown');
  assert.equal(__toasts.length, 1);
  assert.equal(__toasts[0].msg, 'common.errors.internalServerError');

  // HTTP 408 Request Timeout even with FORBIDDEN stays uncertain in classifyMutationOutcome
  const timeoutOutcome = classifyMutationOutcome({
    name: 'GraphQLRequestError',
    status: 408,
    requestId: 'req-408',
    extensions: { code: 'FORBIDDEN' },
  });
  assert.equal(timeoutOutcome.kind, 'uncertain');
  assert.equal(timeoutOutcome.requestId, 'req-408');

  // Non-string extensions.code never throws TypeError in code.toLowerCase()
  resetToasts();
  const malformedRes = handleError(
    { name: 'GraphQLRequestError', message: 'bad', extensions: { code: { nested: true } } },
    { showToast: false }
  );
  assert.equal(malformedRes.code, 'INTERNAL_SERVER_ERROR');
  assert.equal(malformedRes.type, 'internal_server_error');
});

test('production useDeleteRole rolls back optimistic cache and surfaces exactly one safe toast on failure', async () => {
  resetToasts();
  const rolesSource = ts.transpileModule(
    readFileSync(join(import.meta.dirname, '../features/roles/data/roles.ts'), 'utf8'),
    { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 } }
  ).outputText;

  const client = new QueryClient({
    defaultOptions: {
      mutations: {
        onError: (error) => {
          notifyGraphQLError(error);
        },
      },
    },
  });

  const initialData = {
    edges: [
      { node: { id: 'role-1', name: 'Admin' }, cursor: 'c1' },
      { node: { id: 'role-2', name: 'Viewer' }, cursor: 'c2' },
    ],
    totalCount: 2,
  };
  client.setQueryData(['roles', 'list'], initialData);

  const serverError = Object.assign(new Error('role in use'), {
    name: 'GraphQLRequestError',
    status: 500,
    requestId: 'req-role-del-500',
  });
  let inFlightCache = null;
  const deps = {
    '@tanstack/react-query': {
      useQueryClient: () => client,
      useQuery: (opts) => opts,
      useMutation: (opts) => opts,
    },
    'react-i18next': { useTranslation: () => ({ t: (k) => k }) },
    '@/gql/graphql': {
      graphqlRequest: async () => {
        inFlightCache = client.getQueryData(['roles', 'list']);
        throw serverError;
      },
    },
    sonner: { toast: { success() {}, error() {} } },
    '@/lib/i18n': { default: { t: (k) => k } },
    '@/hooks/use-error-handler': { useErrorHandler: () => ({ handleError() {} }) },
    '@/lib/error-parser': { notifyGraphQLError },
    './schema': { roleConnectionSchema: {}, roleSchema: {} },
  };
  const exports = {};
  new Function('require', 'exports', rolesSource)((name) => {
    assert.ok(name in deps, `unexpected dependency in roles.ts: ${name}`);
    return deps[name];
  }, exports);

  const observer = new MutationObserver(client, exports.useDeleteRole());
  await assert.rejects(observer.mutate('role-1'), (err) => err === serverError);

  assert.equal(inFlightCache?.totalCount, 1, 'optimistic delete must remove role-1 before request settles');
  assert.deepEqual(
    inFlightCache?.edges.map((e) => e.node.id),
    ['role-2']
  );
  assert.deepEqual(client.getQueryData(['roles', 'list']), initialData, 'optimistic delete must roll back on failure');
  assert.equal(__toasts.length, 1, 'rollback onError must notify exactly once without duplicating global handler');
  assert.equal(__toasts[0].msg, 'common.errors.internalServerError');
  assert.match(String(__toasts[0].opts?.description ?? ''), /req-role-del-500/);
});

test('production useTestChannel enforces silent mode and single-toast behavior across GraphQL errors and business failure', async () => {
  const channelsSource = ts.transpileModule(
    readFileSync(join(import.meta.dirname, '../features/channels/data/channels.ts'), 'utf8'),
    { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 } }
  ).outputText;

  let nextImpl = async () => ({ testChannel: { latency: 12, success: true } });
  const directToasts = [];
  const client = new QueryClient({
    defaultOptions: {
      mutations: {
        onError: (error) => {
          notifyGraphQLError(error);
        },
      },
    },
  });

  const chainProxy = new Proxy(function () {}, {
    get: () => chainProxy,
    apply: () => chainProxy,
  });
  const deps = {
    react: { useEffect() {} },
    zod: require('zod'),
    '@tanstack/react-query': {
      keepPreviousData: undefined,
      useQueryClient: () => client,
      useQuery: (opts) => opts,
      useMutation: (opts) => opts,
    },
    '@/gql/graphql': {
      graphqlRequest: (...args) => nextImpl(...args),
    },
    '@/gql/prices': { MODEL_PRICE_FIELDS: '' },
    'react-i18next': { useTranslation: () => ({ t: (k) => k }) },
    sonner: {
      toast: {
        success: (msg) => directToasts.push({ kind: 'success', msg }),
        error: (msg) => directToasts.push({ kind: 'error', msg }),
      },
    },
    '@/stores/projectStore': { useSelectedProjectId: () => '1' },
    '@/hooks/use-error-handler': { useErrorHandler: () => ({ handleError() {} }) },
    '@/lib/error-parser': { notifyGraphQLError },
    '../utils/merge': { mergeChannelSettingsForUpdate: (v) => v },
    './channel-create-operations': { CREATE_CHANNEL_MUTATION: '', DUPLICATE_CHANNEL_MUTATION: '', BULK_CREATE_CHANNELS_MUTATION: '' },
    './channel-identity-cache': { invalidateChannelIdentityQueries: async () => {} },
    './channel-query-error': { shouldNotifyChannelQueryError: () => false },
    './channel-upstream-refresh': { invalidateChannelUpstreamStates: async () => {} },
    './channel-query-fields': new Proxy({}, { get: () => '' }),
    './channel-probe': { useChannelProbeData: () => ({}) },
    './schema': new Proxy({}, { get: () => chainProxy }),
  };
  const exports = {};
  new Function('require', 'exports', channelsSource)((name) => {
    assert.ok(name in deps, `unexpected dependency in channels.ts: ${name}`);
    return deps[name];
  }, exports);

  const serverErr = Object.assign(new Error('upstream boom'), {
    name: 'GraphQLRequestError',
    status: 502,
    requestId: 'req-ch-502',
  });

  // 1. silent: true suppresses both thrown GraphQL error and business success:false
  resetToasts();
  directToasts.length = 0;
  nextImpl = async () => {
    throw serverErr;
  };
  const silentObserver = new MutationObserver(client, exports.useTestChannel({ silent: true }));
  await assert.rejects(silentObserver.mutate({ channelID: '1' }), (err) => err === serverErr);
  assert.equal(__toasts.length, 0, 'silent useTestChannel must suppress global and hook error toasts');
  assert.equal(directToasts.length, 0);

  nextImpl = async () => ({ testChannel: { latency: 0, success: false, error: 'bad api key' } });
  const silentBiz = await silentObserver.mutate({ channelID: '1' });
  assert.equal(silentBiz.success, false);
  assert.equal(__toasts.length, 0);
  assert.equal(directToasts.length, 0, 'silent useTestChannel must suppress business failure toast');

  // 2. default (non-silent) surfaces exactly one safe toast on GraphQL throw and one on success:false
  resetToasts();
  directToasts.length = 0;
  nextImpl = async () => {
    throw serverErr;
  };
  const loudObserver = new MutationObserver(client, exports.useTestChannel());
  await assert.rejects(loudObserver.mutate({ channelID: '1' }), (err) => err === serverErr);
  assert.equal(__toasts.length, 1, 'default useTestChannel must notify exactly once via notifyGraphQLError');
  assert.equal(__toasts[0].msg, 'common.errors.internalServerError');

  resetToasts();
  directToasts.length = 0;
  nextImpl = async () => ({ testChannel: { latency: 0, success: false, error: 'bad api key' } });
  await loudObserver.mutate({ channelID: '1' });
  assert.equal(directToasts.length, 1);
  assert.equal(directToasts[0].kind, 'error');
  assert.equal(directToasts[0].msg, 'bad api key');
});
