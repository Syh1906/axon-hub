import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';
import ts from 'typescript';
import { QueryClient, MutationObserver } from '@tanstack/react-query';

const componentsDir = import.meta.dirname;
const srcRoot = join(componentsDir, '..', '..', '..');

function read(relativePath) {
  return readFileSync(join(srcRoot, relativePath), 'utf8');
}

function loadProductionSystemHooks({ graphqlRequest, hasSystemScope, toast, queryClient }) {
  const systemSource = ts.transpileModule(read('features/system/data/system.ts'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;

  const deps = {
    '@tanstack/react-query': {
      useQueryClient: () => queryClient,
      useQuery: (options) => options,
      useMutation: (options) => options,
    },
    '@/gql/graphql': {
      GraphQLRequestError: class GraphQLRequestError extends Error {
        constructor(message, opts = {}) {
          super(message);
          this.name = 'GraphQLRequestError';
          Object.assign(this, opts);
        }
      },
      graphqlRequest,
      graphqlMultipartRequest: async () => {
        throw new Error('unexpected multipart call');
      },
    },
    sonner: { toast },
    '@/stores/authStore': { useAuthStore: () => null },
    '@/lib/i18n': { default: { t: (key) => key } },
    '@/hooks/use-error-handler': { useErrorHandler: () => ({ handleError() {} }) },
    '@/hooks/usePermissions': { usePermissions: () => ({ hasSystemScope }) },
  };

  const exports = {};
  new Function('require', 'exports', systemSource)((name) => {
    assert.ok(name in deps, `unexpected dependency in system.ts: ${name}`);
    return deps[name];
  }, exports);
  return exports;
}

function loadProductionGlobalErrorHandler(toast) {
  const loadErrorSource = ts.transpileModule(read('lib/load-error.ts'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const loadErrorExports = {};
  new Function('require', 'exports', loadErrorSource)(() => ({}), loadErrorExports);

  const errorParserSource = ts.transpileModule(read('lib/error-parser.ts'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const errorParserExports = {};
  const errorParserDeps = {
    sonner: { toast },
    zod: { ZodError: class ZodError extends Error {} },
    './i18n': { default: { t: (key, opts) => (opts ? `${key}:${JSON.stringify(opts)}` : key) } },
    './load-error': loadErrorExports,
  };
  new Function('require', 'exports', errorParserSource)((name) => {
    assert.ok(name in errorParserDeps, `unexpected dependency in error-parser.ts: ${name}`);
    return errorParserDeps[name];
  }, errorParserExports);

  const handleServerErrorSource = ts.transpileModule(read('utils/handle-server-error.ts'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2023 },
  }).outputText;
  const handleServerErrorExports = {};
  new Function('require', 'exports', handleServerErrorSource)((name) => {
    assert.equal(name, '@/lib/error-parser');
    return errorParserExports;
  }, handleServerErrorExports);

  return handleServerErrorExports.handleServerError;
}

const enSystem = JSON.parse(read('locales/en/system.json'));
const zhSystem = JSON.parse(read('locales/zh-CN/system.json'));

const ROUTING_KEYS = [
  'system.quota.routing.title',
  'system.quota.routing.description',
  'system.quota.routing.mode.label',
  'system.quota.routing.mode.description',
  'system.quota.routing.modes.IGNORE_QUOTA',
  'system.quota.routing.modes.IGNORE_QUOTA.description',
  'system.quota.routing.modes.REMOVE_ON_EXHAUSTED',
  'system.quota.routing.modes.REMOVE_ON_EXHAUSTED.description',
  'system.quota.routing.modes.BACKPRESSURE',
  'system.quota.routing.modes.BACKPRESSURE.description',
];

test('useQuotaRoutingSettings disables query when read_settings scope is absent and enables it when present', () => {
  const queryClient = new QueryClient();
  const toast = { success() {}, error() {}, warning() {} };
  const withoutScope = loadProductionSystemHooks({
    graphqlRequest: async () => ({ quotaRoutingSettings: { defaultMode: 'IGNORE_QUOTA' } }),
    hasSystemScope: () => false,
    toast,
    queryClient,
  });
  const withScope = loadProductionSystemHooks({
    graphqlRequest: async () => ({ quotaRoutingSettings: { defaultMode: 'IGNORE_QUOTA' } }),
    hasSystemScope: (scope) => scope === 'read_settings',
    toast,
    queryClient,
  });

  assert.equal(withoutScope.useQuotaRoutingSettings().enabled, false);
  assert.equal(withScope.useQuotaRoutingSettings().enabled, true);
});

test('useUpdateQuotaRoutingSettings propagates failure to QueryClient default global handler once without swallowing or invalidating', async () => {
  const toasts = [];
  const toast = {
    success(msg) {
      toasts.push({ kind: 'success', msg });
    },
    error(msg, opts) {
      toasts.push({ kind: 'error', msg, opts });
    },
    warning(msg) {
      toasts.push({ kind: 'warning', msg });
    },
  };
  const handleServerError = loadProductionGlobalErrorHandler(toast);
  const queryClient = new QueryClient({
    defaultOptions: {
      mutations: {
        onError: (error) => {
          handleServerError(error);
        },
      },
    },
  });
  const invalidated = [];
  queryClient.invalidateQueries = async (filters) => {
    invalidated.push(filters?.queryKey);
  };

  const serverError = Object.assign(new Error('pq: secret db failure'), {
    name: 'GraphQLRequestError',
    status: 500,
    requestId: 'req-quota-500',
  });
  const { useUpdateQuotaRoutingSettings } = loadProductionSystemHooks({
    graphqlRequest: async () => {
      throw serverError;
    },
    hasSystemScope: () => true,
    toast,
    queryClient,
  });

  const observer = new MutationObserver(queryClient, useUpdateQuotaRoutingSettings());
  await assert.rejects(observer.mutate({ defaultMode: 'BACKPRESSURE' }), (err) => err === serverError);

  assert.equal(toasts.length, 1, 'must trigger exactly one error toast via global default handler');
  assert.equal(toasts[0].kind, 'error');
  assert.equal(toasts[0].msg, 'common.errors.internalServerError');
  assert.match(String(toasts[0].opts?.description ?? ''), /req-quota-500/);
  assert.equal(invalidated.length, 0, 'failed mutation must not invalidate quotaRoutingSettings');
});

test('useUpdateQuotaRoutingSettings invalidates quotaRoutingSettings and toasts success once on success', async () => {
  const toasts = [];
  const toast = {
    success(msg) {
      toasts.push({ kind: 'success', msg });
    },
    error(msg) {
      toasts.push({ kind: 'error', msg });
    },
    warning() {},
  };
  const queryClient = new QueryClient();
  const invalidated = [];
  queryClient.invalidateQueries = async (filters) => {
    invalidated.push(filters?.queryKey);
  };

  let sentVariables = null;
  const { useUpdateQuotaRoutingSettings } = loadProductionSystemHooks({
    graphqlRequest: async (_query, variables) => {
      sentVariables = variables;
      return { updateQuotaRoutingSettings: true };
    },
    hasSystemScope: () => true,
    toast,
    queryClient,
  });

  const observer = new MutationObserver(queryClient, useUpdateQuotaRoutingSettings());
  const result = await observer.mutate({ defaultMode: 'REMOVE_ON_EXHAUSTED' });

  assert.equal(result, true);
  assert.deepEqual(sentVariables, { input: { defaultMode: 'REMOVE_ON_EXHAUSTED' } });
  assert.deepEqual(invalidated, [['quotaRoutingSettings']]);
  assert.equal(toasts.length, 1);
  assert.equal(toasts[0].kind, 'success');
});

test('routing locale keys exist in both locales and legacy enforcement keys are absent', () => {
  for (const key of ROUTING_KEYS) {
    assert.ok(enSystem[key], `en/system.json missing ${key}`);
    assert.ok(zhSystem[key], `zh-CN/system.json missing ${key}`);
  }
  assert.equal(zhSystem['system.quota.routing.modes.IGNORE_QUOTA'], '忽略限额状态');
  assert.equal(zhSystem['system.quota.routing.modes.REMOVE_ON_EXHAUSTED'], '达到限额后摘除');
  assert.equal(zhSystem['system.quota.routing.modes.BACKPRESSURE'], '基于用量和时长限流');

  for (const [name, obj] of [
    ['en', enSystem],
    ['zh-CN', zhSystem],
  ]) {
    const legacy = Object.keys(obj).filter(
      (k) =>
        k.startsWith('system.quota.mode.') ||
        k.startsWith('system.quota.enabled.') ||
        k.startsWith('system.quota.enforcement.') ||
        k.startsWith('system.quota.channels.') ||
        k === 'system.quota.title' ||
        k === 'system.quota.description'
    );
    assert.deepEqual(legacy, [], `${name}/system.json still contains legacy enforcement keys`);
  }
});
