import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import ts from 'typescript';

const src = readFileSync(new URL('./data/model-circuits.ts', import.meta.url), 'utf8');
const script = ts.transpileModule(src, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 },
}).outputText.replace("'zod'", JSON.stringify(import.meta.resolve('zod')));
const { readCircuitDraft, checkRoutes, circuitSettings, importCircuitRoutes } =
  await import(`data:text/javascript;base64,${Buffer.from(script).toString('base64')}`);
const fields = Object.entries({ windowSeconds: 60, threshold: 3, cooldownMinutes: 75 })
  .map(([name, value]) => ({ name, defaultJSON: String(value) }));
const lane = { apiKeyId: 12, primaryChannelId: 8, fallbackChannelId: 16 };
const route = { model: 'chat', primary: ['a', 'b'], lanes: [lane] };

test('旧配置导入只提取规则，保存后还原数值、模型和渠道', () => {
  const draft = readCircuitDraft({ config: {}, configFields: fields });
  assert.deepEqual(draft.routes, []);
  const legacy = importCircuitRoutes(JSON.stringify({ stateDir: '/example', routes: [route] }));
  draft.routes = legacy.routes;
  draft.threshold = '4';
  assert.equal(checkRoutes(draft.routes), undefined);
  const config = circuitSettings(draft);
  assert.equal(config.threshold, 4);
  assert.equal(config.windowSeconds, 60);
  assert.equal(config.cooldownMinutes, 75);
  assert.ok(!JSON.stringify(config).includes('stateDir'));
  assert.deepEqual(readCircuitDraft({ config, configFields: fields }), draft);
});

test('旧版空备用模型和空重试模式可以导入、回读并再次保存', () => {
  const legacy = [{ ...route, fallback: null, nativeRetries: null }];
  const expected = [{ ...route, fallback: [], nativeRetries: false }];
  assert.deepEqual(importCircuitRoutes(JSON.stringify({ routes: legacy })).routes, expected);
  const draft = readCircuitDraft({ config: { routes: JSON.stringify(legacy) }, configFields: fields });
  assert.deepEqual(draft.routes, expected);
  assert.deepEqual(JSON.parse(circuitSettings(draft).routes), expected);
});

test('旧版允许空状态目录，保存时只写入规则和熔断参数', () => {
  const { routes } = importCircuitRoutes(JSON.stringify({ stateDir: null, routes: [route] }));
  const config = circuitSettings({ ...readCircuitDraft({ config: {}, configFields: fields }), routes });
  assert.ok(!Object.hasOwn(config, 'stateDir'));
  assert.deepEqual(readCircuitDraft({ config, configFields: fields }).routes, routes);
});

test('旧配置和已保存的规则按字段名匹配大小写，保留模型名原文', () => {
  const rules = [{
    Model: 'Chat', Primary: ['Fast'], FALLBACK: ['Base'], NativeRetries: true,
    Lanes: [{ APIKeyID: 12, PrimaryChannelID: 8, FallbackChannelId: 16 }],
  }];
  const expected = [{ model: 'Chat', primary: ['Fast'], fallback: ['Base'], nativeRetries: true, lanes: [lane] }];
  assert.deepEqual(importCircuitRoutes(JSON.stringify({ StateDir: '/example', Routes: rules })).routes, expected);
  const draft = readCircuitDraft({ config: { routes: JSON.stringify(rules) }, configFields: fields });
  assert.deepEqual(draft.routes, expected);
  assert.deepEqual(JSON.parse(circuitSettings(draft).routes), expected);
});

test('拒绝未知字段、密钥原文、重复模型、交叉渠道和不匹配的模式', () => {
  for (const value of [{ routes: [] }, { routes: [{ ...route, key: 'example' }] },
    { stateDir: 1, routes: [route] }, { routes: [{ ...route, Model: 'other' }] },
    { routes: [{ ...route, lanes: [{ ...lane, apiKeyId: 'example' }] }] }]) {
    assert.throws(() => importCircuitRoutes(JSON.stringify(value)));
  }
  const rule = { ...route, fallback: [], nativeRetries: false };
  assert.equal(checkRoutes([rule, rule]), 'duplicateModels');
  assert.equal(checkRoutes([{ ...rule, fallback: ['a'] }]), 'duplicateModels');
  assert.equal(checkRoutes([{ ...rule, lanes: [lane, { ...lane, primaryChannelId: 7 }] }]), 'duplicateChannels');
  assert.equal(checkRoutes([{ ...rule, nativeRetries: true }]), 'onePrimary');
  const same = { ...rule, primary: ['a'], lanes: [{ ...lane, fallbackChannelId: 8 }] };
  assert.equal(checkRoutes([same]), 'separateChannels');
  assert.equal(checkRoutes([{ ...same, nativeRetries: true }]), undefined);
});
