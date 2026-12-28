import assert from 'node:assert/strict';
import test from 'node:test';
import { parseGroupPageSize, readDefaultGroupPageSize, saveDefaultGroupPageSize } from './page-size.ts';

function mockStorage(t, storage) {
  const original = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
  Object.defineProperty(globalThis, 'localStorage', { value: storage, configurable: true });
  t.after(() => {
    if (original) Object.defineProperty(globalThis, 'localStorage', original);
    else delete globalThis.localStorage;
  });
}

test('密钥分组默认每页 50，能回读自定义数量和两个边界值', (t) => {
  const values = new Map();
  mockStorage(t, {
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => values.set(key, value),
  });

  assert.equal(readDefaultGroupPageSize(), 50);
  for (const size of [37, 1, 100, 50]) {
    assert.equal(parseGroupPageSize(String(size)), size);
    saveDefaultGroupPageSize(size);
    assert.equal(readDefaultGroupPageSize(), size);
  }
});

test('拒绝无效输入，已损坏的分页偏好不影响进入列表', (t) => {
  const storage = { getItem: () => storage.value };
  mockStorage(t, storage);
  for (const value of ['', '0', '-1', '101', '1.5', '2e1', '20x']) {
    storage.value = value;
    assert.equal(parseGroupPageSize(value), undefined);
    assert.equal(readDefaultGroupPageSize(), 50);
  }
});

test('浏览器禁用存储时可按 50 浏览，保存失败会通知调用方', (t) => {
  const unavailable = () => {
    throw new Error('storage unavailable');
  };
  mockStorage(t, { getItem: unavailable, setItem: unavailable });
  assert.equal(readDefaultGroupPageSize(), 50);
  assert.throws(() => saveDefaultGroupPageSize(37), /storage unavailable/);
});
