import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import test from 'node:test';
import ts from 'typescript';

const sourcePath = join(import.meta.dirname, 'graphql.ts');
const source = readFileSync(sourcePath, 'utf8');
const transpiled = ts.transpileModule(source, {
  compilerOptions: {
    module: ts.ModuleKind.ESNext,
    target: ts.ScriptTarget.ES2023,
  },
}).outputText
  .replaceAll("import { ensureFreshAccessToken } from '@/lib/auth-session';", 'const ensureFreshAccessToken = async () => "";')
  .replaceAll("import { toast } from 'sonner';", 'const toast = { error() {} };')
  .replaceAll("import { getTokenFromStorage, removeTokenFromStorage } from '@/stores/authStore';", 'const getTokenFromStorage = () => ""; const removeTokenFromStorage = () => {};')
  .replaceAll("import i18n from '@/lib/i18n';", 'const i18n = { t: (key) => key };')
  .replaceAll("'@/lib/read-deadline'", JSON.stringify(pathToFileURL(join(import.meta.dirname, '../lib/read-deadline.ts')).href));

const moduleUrl = `data:text/javascript;base64,${Buffer.from(transpiled).toString('base64')}`;
const { isUnauthorizedGraphQLError, graphqlRequest } = await import(moduleUrl);

test('does not classify upstream unauthorized provider failures as login expiration', () => {
  const error = {
    message: 'model fetch returned error: failed to fetch models: GET - https://provider.example/v1/models with status 401 Unauthorized',
    path: ['syncChannelModels'],
  };

  assert.equal(isUnauthorizedGraphQLError(error), false);
});

test('classifies explicit GraphQL authentication codes as login expiration', () => {
  assert.equal(isUnauthorizedGraphQLError({ extensions: { code: 'UNAUTHENTICATED' } }), true);
});

test('a stalled query times out without being mistaken for authentication failure', async (t) => {
  t.mock.method(globalThis, 'fetch', async (_url, { signal }) => new Promise((_resolve, reject) => {
    signal.addEventListener('abort', () => reject(signal.reason), { once: true });
  }));
  await assert.rejects(graphqlRequest('query Stats { stats }', undefined, undefined, { timeoutMs: 10 }),
    (error) => error.status === 408 && !error.isAuthError);
});

test('mutations keep their original signal and are not given a read deadline', async (t) => {
  const controller = new AbortController();
  t.mock.method(globalThis, 'fetch', async (_url, init) => {
    assert.equal(init.signal, controller.signal);
    return Response.json({ data: { saved: true } });
  });
  assert.deepEqual(await graphqlRequest('# update\nmutation Save { saved }', undefined, undefined,
    { signal: controller.signal, timeoutMs: 1 }), { saved: true });
});

test('the deadline includes a stalled response body', async (t) => {
  t.mock.method(globalThis, 'fetch', async (_url, { signal }) => ({
    ok: true, status: 200, headers: new Headers({ 'content-type': 'application/json' }),
    json: () => new Promise((_resolve, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true })),
  }));
  await assert.rejects(graphqlRequest('{ stats }', undefined, undefined, { timeoutMs: 10 }), (error) => error.status === 408);
});

test('a response-body timeout preserves the server ID and the trace sent before the body', async (t) => {
  let sentTrace;
  const requestId = 'ar-12345678-1234-1234-1234-123456789abc';
  t.mock.method(globalThis, 'fetch', async (_url, { headers, signal }) => {
    sentTrace = headers['AH-Trace-Id'];
    return {
      ok: true, status: 200, headers: new Headers({ 'content-type': 'application/json', 'AH-Request-Id': requestId }),
      json: () => new Promise((_resolve, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true })),
    };
  });
  await assert.rejects(graphqlRequest('query ChannelStatus { stats }', { secret: 'not-in-diagnostics' }, undefined, { timeoutMs: 10 }), (error) => {
    assert.equal(error.extensions.code, 'CLIENT_READ_TIMEOUT');
    assert.equal(error.requestId, requestId);
    assert.match(sentTrace, /^at-[a-f0-9-]{36}$/);
    assert.equal(error.diagnostics.traceId, sentTrace);
    assert.equal(error.diagnostics.operationName, 'ChannelStatus');
    assert.equal(error.diagnostics.responseReceived, true);
    assert.ok(error.diagnostics.elapsedMs >= 0);
    assert.equal(JSON.stringify(error).includes('not-in-diagnostics'), false);
    return true;
  });
});

test('a timeout before headers retains a unique client trace without claiming the server received it', async (t) => {
  const traces = [];
  t.mock.method(globalThis, 'fetch', async (_url, { headers, signal }) => {
    traces.push(headers['AH-Trace-Id']);
    return new Promise((_resolve, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true }));
  });
  for (let i = 0; i < 2; i++) await assert.rejects(graphqlRequest('query Stats { stats }', undefined, undefined, { timeoutMs: 10 }), (error) => {
    assert.equal(error.requestId, undefined);
    assert.equal(error.diagnostics.responseReceived, false);
    assert.equal(error.diagnostics.traceId, traces.at(-1));
    return true;
  });
  assert.notEqual(traces[0], traces[1]);
});

test('server receive and execution timeouts retain their original classification', async (t) => {
  for (const code of ['REQUEST_BODY_TIMEOUT', 'REQUEST_TIMEOUT']) {
    t.mock.method(globalThis, 'fetch', async () => Response.json({ errors: [{ message: 'timed out', extensions: { code } }] }));
    await assert.rejects(graphqlRequest('query Stats { stats }'), (error) => {
      assert.equal(error.extensions.code, code);
      assert.equal(error.diagnostics.responseReceived, true);
      return true;
    });
  }
});

const templatesSource = readFileSync(join(import.meta.dirname, '../features/channels/data/templates.ts'), 'utf8');
const templateDocument = (name) => templatesSource.match(new RegExp(`const ${name} = \x60([\\s\\S]*?)\x60;`))[1];
for (const name of ['CREATE_CHANNEL_OVERRIDE_TEMPLATE', 'UPDATE_CHANNEL_OVERRIDE_TEMPLATE']) {
  test(`${name} preserves write semantics with a leading fragment`, async (t) => {
    const query = templateDocument(name).replace('${TEMPLATE_FRAGMENT}', templateDocument('TEMPLATE_FRAGMENT'));
    const controller = new AbortController();
    t.mock.method(globalThis, 'fetch', async (_url, init) => {
      assert.equal(init.signal, controller.signal);
      assert.equal(JSON.parse(init.body).query, query);
      await new Promise(resolve => setTimeout(resolve, 10));
      return Response.json({ data: { saved: true } });
    });
    assert.deepEqual(await graphqlRequest(query, undefined, undefined, { signal: controller.signal, timeoutMs: 1 }), { saved: true });
  });
}

test('the real template listing still receives a read deadline', async (t) => {
  const query = templateDocument('QUERY_CHANNEL_OVERRIDE_TEMPLATES').replace('${TEMPLATE_FRAGMENT}', templateDocument('TEMPLATE_FRAGMENT'));
  t.mock.method(globalThis, 'fetch', async (_url, { signal }) => new Promise((_resolve, reject) => {
    signal.addEventListener('abort', () => reject(signal.reason), { once: true });
  }));
  await assert.rejects(graphqlRequest(query, undefined, undefined, { timeoutMs: 10 }), (error) => error.status === 408);
});


// Exercise the production retry callback, including errors with no extensions.
const mainSource = ts.createSourceFile('main.tsx', readFileSync(join(import.meta.dirname, '../main.tsx'), 'utf8'), ts.ScriptTarget.Latest, true, ts.ScriptKind.TSX);
let retrySource;
function findRetry(node) {
  if (ts.isPropertyAssignment(node) && node.name.getText(mainSource) === 'retry' && ts.isArrowFunction(node.initializer)) {
    retrySource = node.initializer.getText(mainSource);
  }
  ts.forEachChild(node, findRetry);
}
findRetry(mainSource);
assert.ok(retrySource);
const retryModule = ts.transpileModule(`export default ${retrySource.replaceAll('import.meta.env.DEV', 'false')}`, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
}).outputText;
const { default: productionRetry } = await import(`data:text/javascript;base64,${Buffer.from(retryModule).toString('base64')}`);

test('生产态普通 GraphQL 业务错误不重复查询，网络短暂失败仍沿用重试策略', async (t) => {
  t.mock.method(globalThis, 'fetch', async () => Response.json({ errors: [{ message: 'query deadline exceeded' }] }));
  await assert.rejects(graphqlRequest('query Stats { stats }'), (error) => {
    assert.equal(error.message, 'query deadline exceeded');
    assert.equal(error.isAuthError, false);
    assert.equal(productionRetry(0, error), false);
    return true;
  });
  t.mock.method(globalThis, 'fetch', async () => { throw new TypeError('connection interrupted'); });
  await assert.rejects(graphqlRequest('query Stats { stats }'), (error) => {
    assert.equal(productionRetry(0, error), true);
    assert.equal(productionRetry(3, error), false);
    return true;
  });
});

test('读取失败保留服务端分类和请求编号，不误判为登录失效', async (t) => {
  const requestId = 'ar-12345678-1234-1234-1234-123456789abc';
  t.mock.method(globalThis, 'fetch', async () =>
    Response.json(
      {
        errors: [
          {
            message: 'request body was interrupted',
            extensions: { code: 'REQUEST_BODY_INCOMPLETE', phase: 'request_body' },
          },
        ],
      },
      { status: 400, headers: { 'AH-Request-Id': requestId } }
    )
  );
  await assert.rejects(graphqlRequest('query Me { me { id } }'), (error) => {
    assert.equal(error.status, 400);
    assert.equal(error.extensions.code, 'REQUEST_BODY_INCOMPLETE');
    assert.equal(error.requestId, requestId);
    assert.equal(error.isAuthError, false);
    return true;
  });
});

test('HTTP 200 GraphQL FORBIDDEN retains extensions and non-forbidden keeps status undefined', async (t) => {
  const requestId = 'ar-200-forbidden';
  t.mock.method(globalThis, 'fetch', async () =>
    Response.json(
      {
        errors: [
          {
            message: 'personal API keys can only be deleted by their creator or a system owner',
            extensions: { code: 'FORBIDDEN', resource: 'api_key_personal_owner' },
          },
        ],
      },
      { status: 200, headers: { 'AH-Request-Id': requestId } }
    )
  );
  await assert.rejects(graphqlRequest('mutation DeleteAPIKeys { deleteAPIKeys(ids: ["1"]) }'), (error) => {
    assert.equal(error.status, 403);
    assert.equal(error.extensions.code, 'FORBIDDEN');
    assert.equal(error.extensions.resource, 'api_key_personal_owner');
    assert.equal(error.requestId, requestId);
    assert.equal(error.isAuthError, false);
    return true;
  });

  t.mock.method(globalThis, 'fetch', async () =>
    Response.json(
      {
        errors: [
          {
            message: 'conflict',
            extensions: { code: 'CONFLICT' },
          },
        ],
      },
      { status: 200, headers: { 'AH-Request-Id': 'ar-200-conflict' } }
    )
  );
  await assert.rejects(graphqlRequest('mutation SaveBudget { saveAPIKeyBudget }'), (error) => {
    assert.equal(error.status, undefined);
    assert.equal(error.extensions.code, 'CONFLICT');
    assert.equal(error.requestId, 'ar-200-conflict');
    return true;
  });
});

test('HTTP 403 GraphQL JSON error retains extensions and requestId', async (t) => {
  const requestId = 'ar-403-gql';
  t.mock.method(globalThis, 'fetch', async () =>
    Response.json(
      {
        errors: [
          {
            message: 'permission denied',
            extensions: { code: 'FORBIDDEN', resource: 'project_scope' },
          },
        ],
      },
      { status: 403, headers: { 'AH-Request-Id': requestId } }
    )
  );
  await assert.rejects(graphqlRequest('mutation DeleteAPIKeys { deleteAPIKeys(ids: ["1"]) }'), (error) => {
    assert.equal(error.status, 403);
    assert.equal(error.extensions.code, 'FORBIDDEN');
    assert.equal(error.extensions.resource, 'project_scope');
    assert.equal(error.requestId, requestId);
    assert.equal(error.isAuthError, false);
    return true;
  });
});

test('HTTP 403 middleware JSON error maps to trusted FORBIDDEN middleware_forbidden', async (t) => {
  const requestId = 'ar-403-mw';
  t.mock.method(globalThis, 'fetch', async () =>
    Response.json(
      { error: { message: 'project write scope required' } },
      { status: 403, headers: { 'AH-Request-Id': requestId } }
    )
  );
  await assert.rejects(graphqlRequest('mutation DeleteAPIKeys { deleteAPIKeys(ids: ["1"]) }'), (error) => {
    assert.equal(error.status, 403);
    assert.equal(error.message, 'project write scope required');
    assert.equal(error.extensions.code, 'FORBIDDEN');
    assert.equal(error.extensions.resource, 'middleware_forbidden');
    assert.equal(error.requestId, requestId);
    assert.equal(error.isAuthError, false);
    return true;
  });
});

test('HTTP 403 non-JSON proxy/WAF page stays without extensions so destructive dialogs fail conservatively', async (t) => {
  const requestId = 'ar-403-waf';
  t.mock.method(globalThis, 'fetch', async () =>
    new Response('<html><body>403 Forbidden by WAF</body></html>', {
      status: 403,
      headers: { 'content-type': 'text/html', 'AH-Request-Id': requestId },
    })
  );
  await assert.rejects(graphqlRequest('mutation DeleteAPIKeys { deleteAPIKeys(ids: ["1"]) }'), (error) => {
    assert.equal(error.status, 403);
    assert.equal(error.extensions, undefined);
    assert.equal(error.requestId, requestId);
    assert.equal(error.isAuthError, false);
    return true;
  });
});

test('HTTP 403 malformed or codeless GraphQL JSON errors stay untrusted without fabricated FORBIDDEN code', async (t) => {
  for (const payload of [
    { errors: ['bad'] },
    { errors: [null] },
    { errors: [{ message: '   ' }] },
    { errors: [{ message: 'denied without code' }] },
    { errors: [{ message: 'denied with non-string code', extensions: { code: 403 } }] },
  ]) {
    t.mock.method(globalThis, 'fetch', async () =>
      Response.json(payload, { status: 403, headers: { 'AH-Request-Id': 'ar-403-malformed' } })
    );
    await assert.rejects(graphqlRequest('mutation DeleteAPIKeys { deleteAPIKeys(ids: ["1"]) }'), (error) => {
      assert.equal(error.status, 403);
      assert.equal(error.extensions, undefined);
      assert.equal(error.isAuthError, false);
      return true;
    });
  }
});

test('graphqlMultipartRequest enforces HTTP status precedence, traceId, AbortError, and multi-error auth detection', async (t) => {
  const statefulSource = ts
    .transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
    })
    .outputText.replaceAll("import { ensureFreshAccessToken } from '@/lib/auth-session';", 'const ensureFreshAccessToken = async () => "live-tok";')
    .replaceAll("import { toast } from 'sonner';", 'export const __toasts = []; const toast = { error(m) { __toasts.push(m); } };')
    .replaceAll(
      "import { getTokenFromStorage, removeTokenFromStorage } from '@/stores/authStore';",
      'export let __removed = 0; const getTokenFromStorage = () => "live-tok"; const removeTokenFromStorage = () => { __removed++; };'
    )
    .replaceAll("import i18n from '@/lib/i18n';", 'const window = { location: { pathname: "/plugins", search: "", hash: "", href: "" } }; const i18n = { t: (key) => key };')
    .replaceAll("'@/lib/read-deadline'", JSON.stringify(pathToFileURL(join(import.meta.dirname, '../lib/read-deadline.ts')).href));

  const mod = await import(`data:text/javascript;base64,${Buffer.from(statefulSource).toString('base64')}`);
  const dummyFile = new File(['hello'], 'plugin.zip', { type: 'application/zip' });

  // 1. HTTP 502 with UNAUTHENTICATED in JSON body must stay 502 and NEVER clear auth token
  let seenTraceId = '';
  let seenUrl = '';
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    seenUrl = String(url);
    seenTraceId = init?.headers?.['AH-Trace-Id'] ?? '';
    return Response.json(
      { errors: [{ message: 'upstream auth', extensions: { code: 'UNAUTHENTICATED' } }] },
      { status: 502, headers: { 'AH-Request-Id': 'req-mp-502' } }
    );
  });
  await assert.rejects(
    mod.graphqlMultipartRequest('mutation InstallPlugin($file: Upload!) { installPlugin(file: $file) { id } }', { file: null }, { 'variables.file': dummyFile }),
    (error) => {
      assert.equal(error.status, 502);
      assert.equal(error.isAuthError, false);
      assert.equal(error.requestId, 'req-mp-502');
      assert.ok(error.diagnostics?.traceId);
      return true;
    }
  );
  assert.equal(seenUrl, '/admin/graphql');
  assert.ok(seenTraceId.length > 0);
  assert.equal(mod.__removed, 0, 'HTTP 502 must never clear active auth token');

  // 2. HTTP 200 with UNAUTHENTICATED at index 1 triggers auth clear + 401
  t.mock.method(globalThis, 'fetch', async () =>
    Response.json(
      {
        errors: [
          { message: 'secondary error', extensions: { code: 'INTERNAL_SERVER_ERROR' } },
          { message: 'expired', extensions: { code: 'UNAUTHENTICATED' } },
        ],
      },
      { status: 200, headers: { 'AH-Request-Id': 'req-mp-200-auth' } }
    )
  );
  await assert.rejects(
    mod.graphqlMultipartRequest('mutation InstallPlugin($file: Upload!) { installPlugin(file: $file) { id } }', { file: null }, { 'variables.file': dummyFile }),
    (error) => {
      assert.equal(error.status, 401);
      assert.equal(error.isAuthError, true);
      assert.equal(error.requestId, 'req-mp-200-auth');
      return true;
    }
  );
  assert.equal(mod.__removed, 1);

  // 3. AbortError thrown during response.json() must propagate as AbortError
  t.mock.method(globalThis, 'fetch', async () => ({
    status: 200,
    ok: true,
    headers: new Headers({ 'content-type': 'application/json', 'AH-Request-Id': 'req-mp-abort' }),
    json: async () => {
      throw new DOMException('aborted reading body', 'AbortError');
    },
  }));
  await assert.rejects(
    mod.graphqlMultipartRequest('mutation InstallPlugin($file: Upload!) { installPlugin(file: $file) { id } }', { file: null }, { 'variables.file': dummyFile }),
    (error) => error instanceof DOMException && error.name === 'AbortError'
  );

  // 4. Non-JSON 403 and 504 proxy/gateway pages stay without extensions and retain status + requestId
  for (const [status, reqId] of [
    [403, 'req-mp-waf-403'],
    [504, 'req-mp-gw-504'],
  ]) {
    t.mock.method(globalThis, 'fetch', async () =>
      new Response(`<html>${status} Gateway</html>`, {
        status,
        headers: { 'content-type': 'text/html', 'AH-Request-Id': reqId },
      })
    );
    await assert.rejects(
      mod.graphqlMultipartRequest('mutation InstallPlugin($file: Upload!) { installPlugin(file: $file) { id } }', { file: null }, { 'variables.file': dummyFile }),
      (error) => {
        assert.equal(error.status, status);
        assert.equal(error.extensions, undefined);
        assert.equal(error.requestId, reqId);
        assert.equal(error.isAuthError, false);
        return true;
      }
    );
  }

  // 5. Network failure wraps in GraphQLRequestError with diagnostics.traceId
  t.mock.method(globalThis, 'fetch', async () => {
    throw new TypeError('Failed to fetch');
  });
  await assert.rejects(
    mod.graphqlMultipartRequest('mutation InstallPlugin($file: Upload!) { installPlugin(file: $file) { id } }', { file: null }, { 'variables.file': dummyFile }),
    (error) => {
      assert.equal(error.name, 'GraphQLRequestError');
      assert.equal(error.status, undefined);
      assert.ok(error.diagnostics?.traceId);
      return true;
    }
  );
});

test('HTTP 401 from an old token does not clear or toast over a newer login session', async (t) => {
  const statefulSource = ts
    .transpileModule(source, {
      compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 },
    })
    .outputText.replaceAll("import { ensureFreshAccessToken } from '@/lib/auth-session';", 'export let __reqToken = "old-tok"; const ensureFreshAccessToken = async () => __reqToken;')
    .replaceAll("import { toast } from 'sonner';", 'export const __toasts = []; const toast = { error(m) { __toasts.push(m); } };')
    .replaceAll(
      "import { getTokenFromStorage, removeTokenFromStorage } from '@/stores/authStore';",
      'export let __storedToken = "new-tok"; export let __removed = 0; const getTokenFromStorage = () => __storedToken; const removeTokenFromStorage = () => { __removed++; __storedToken = ""; };'
    )
    .replaceAll("import i18n from '@/lib/i18n';", 'const window = { location: { pathname: "/plugins", search: "", hash: "", href: "" } }; const i18n = { t: (key) => key };')
    .replaceAll("'@/lib/read-deadline'", JSON.stringify(pathToFileURL(join(import.meta.dirname, '../lib/read-deadline.ts')).href));

  const mod = await import(`data:text/javascript;base64,${Buffer.from(statefulSource).toString('base64')}`);
  t.mock.method(globalThis, 'fetch', async () => new Response('Unauthorized', { status: 401 }));

  await assert.rejects(mod.graphqlRequest('query { me { id } }'), (error) => {
    assert.equal(error.status, 401);
    assert.equal(error.isAuthError, true);
    return true;
  });
  assert.equal(mod.__removed, 0, 'stale-token 401 must not remove the newer stored token');
  assert.equal(mod.__toasts.length, 0, 'stale-token 401 must not toast sessionExpired over a newer session');
});
