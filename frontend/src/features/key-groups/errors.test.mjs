import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import test from 'node:test';
import ts from 'typescript';

const require = createRequire(import.meta.url);
const zodUrl = pathToFileURL(require.resolve('zod')).href;

function transpileDataUrl(absPath, replacements = [], isTsx = false) {
  let code = ts.transpileModule(readFileSync(absPath, 'utf8'), {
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

const loadErrorUrl = transpileDataUrl(join(import.meta.dirname, '../../lib/load-error.ts'));
const errorParserUrl = transpileDataUrl(join(import.meta.dirname, '../../lib/error-parser.ts'), [
  ["import { toast } from 'sonner';", 'const toast = { error() {}, warning() {} };'],
  ["'zod'", JSON.stringify(zodUrl)],
  ["import i18n from './i18n';", 'const i18n = { t: (k) => k };'],
  ["'./load-error'", JSON.stringify(loadErrorUrl)],
]);

const errorsUrl = transpileDataUrl(join(import.meta.dirname, './errors.ts'), [
  ["'@/lib/error-parser'", JSON.stringify(errorParserUrl)],
  ["import i18n from '@/lib/i18n';", 'const i18n = { t: (key, opts) => opts ? `${key}:${JSON.stringify(opts)}` : key };'],
]);

const { managementError, formatSafeManagementError } = await import(errorsUrl);
const { LocalValidationError } = await import(errorParserUrl);

const submissionUrl = transpileDataUrl(join(import.meta.dirname, './submission.tsx'), [
  ['import { jsx as _jsx, jsxs as _jsxs, Fragment as _Fragment } from "react/jsx-runtime";', 'const _jsx = () => null, _jsxs = () => null, _Fragment = null;'],
  ['import { jsx as _jsx, jsxs as _jsxs } from "react/jsx-runtime";', 'const _jsx = () => null, _jsxs = () => null;'],
  ["import { useEffect, useRef, useState } from 'react';", 'const useEffect = () => {}, useRef = null, useState = null;'],
  ["import { nanoid } from 'nanoid';", 'const nanoid = () => "id";'],
  ["import { useTranslation } from 'react-i18next';", 'const useTranslation = () => ({ t: (k) => k });'],
  ["import { toast } from 'sonner';", 'const toast = { error() {}, success() {} };'],
  ["'@/lib/error-parser'", JSON.stringify(errorParserUrl)],
  ["import { useSelectedProjectId } from '@/stores/projectStore';", 'const useSelectedProjectId = () => "1";'],
  ["import { extractNumberID } from '@/lib/utils';", 'const extractNumberID = (s) => s;'],
  ["import { usePermissions } from '@/hooks/usePermissions';", 'const usePermissions = () => ({});'],
  ["import { Button } from '@/components/ui/button';", 'const Button = null;'],
  ["import { Checkbox } from '@/components/ui/checkbox';", 'const Checkbox = null;'],
  ["import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription } from '@/components/ui/dialog';", 'const Dialog = null, DialogContent = null, DialogHeader = null, DialogTitle = null, DialogDescription = null;'],
  ["import { useKeyGroups } from '@/features/apikeys/data/groups';", 'const useKeyGroups = () => ({});'],
  ["import { useManagementAPI, type ManagementRow, type Result } from './data';", 'const useManagementAPI = () => ({});'],
  ["import { useManagementAPI } from './data';", 'const useManagementAPI = () => ({});'],
  ["import { csvCell } from './drafts';", 'const csvCell = (v) => v;'],
  ["'./errors'", JSON.stringify(errorsUrl)],
  ["import { notifyPendingRecovery, notifyPendingSettled, pendingKey, readPending, savePending, subscribePendingSettled } from './pending';", 'const notifyPendingRecovery = () => {}, notifyPendingSettled = () => {}, pendingKey = () => "", readPending = () => null, savePending = () => {}, subscribePendingSettled = () => () => {};'],
], true);

const { shouldReleasePendingOnTopLevelError } = await import(submissionUrl);

const dataSource = readFileSync(join(import.meta.dirname, './data.ts'), 'utf8');
const normalizeMatch = dataSource.match(/export const normalizeAllowedIps = [^;]+;/);
const normalizeUrl = `data:text/javascript;base64,${Buffer.from(
  ts.transpileModule(normalizeMatch[0], { compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2023 } }).outputText
).toString('base64')}`;
const { normalizeAllowedIps } = await import(normalizeUrl);

test('normalizeAllowedIps converts null and undefined to empty array and preserves non-empty list', () => {
  assert.deepEqual(normalizeAllowedIps(null), []);
  assert.deepEqual(normalizeAllowedIps(undefined), []);
  assert.deepEqual(normalizeAllowedIps([]), []);
  assert.deepEqual(normalizeAllowedIps(['10.0.0.1/32']), ['10.0.0.1/32']);
});

test('managementError maps Plan 1A, noauth, budget, CIDR, template, and interpolates duplicate key name', () => {
  assert.equal(managementError('personal API key can only be modified by its creator or a system owner'), 'kg.error.personalOwnerOnly');
  assert.equal(managementError('system key cannot be managed here'), 'kg.error.systemKeyProtected');
  assert.equal(managementError('budget settings changed; reload before saving'), 'kg.error.stale');
  assert.equal(managementError('operation row already committed with different input'), 'kg.error.operationConflict');
  assert.equal(managementError('only project owner or admin can create user API keys'), 'kg.error.userKeyAdminOnly');
  assert.equal(managementError('permission denied: project API keys require project admin permissions'), 'kg.error.userKeyAdminOnly');
  assert.equal(managementError('insufficient permissions to grant requested scopes'), 'kg.error.scopesInsufficient');
  assert.equal(managementError('insufficient permissions to grant the requested API key scopes'), 'kg.error.scopesInsufficient');
  assert.equal(managementError('template does not belong to current project'), 'kg.error.templateInvalid');
  assert.equal(managementError('template and API key must belong to the same project'), 'kg.error.templateInvalid');
  assert.equal(managementError('template has no profile'), 'kg.error.templateInvalid');
  assert.equal(managementError('invalid CIDR entry: 999.1.1.1'), 'kg.error.invalidIP');
  assert.equal(managementError('duplicate key name in group: alpha-key'), 'kg.error.duplicateKey:{"name":"alpha-key"}');
  assert.equal(
    managementError("cannot move group members to ungrouped: API Key with name 'beta' already exists"),
    'kg.error.deleteConflict:{"name":"beta"}'
  );
  // Non-conflict error under cannot move group members to ungrouped must NOT misreport as duplicate conflict
  assert.equal(
    managementError('cannot move group members to ungrouped: database deadlock'),
    'kg.error.rowFailed'
  );
  // Unknown backend error must not leak raw SQL/internal message
  assert.equal(managementError('pq: duplicate key value violates unique constraint "idx_secret"'), 'kg.error.rowFailed');
});

test('formatSafeManagementError distinguishes local, auth, rejected with resource/requestId, and uncertain', () => {
  assert.equal(formatSafeManagementError(new LocalValidationError('local hint')), 'local hint');
  assert.equal(formatSafeManagementError({ name: 'GraphQLRequestError', status: 401, isAuthError: true }), '');
  assert.equal(
    formatSafeManagementError({
      name: 'GraphQLRequestError',
      extensions: { code: 'FORBIDDEN', resource: 'api_key_personal_owner' },
      requestId: 'req-1',
    }),
    'kg.error.personalOwnerOnly (common.loadFailure.requestId:{"id":"req-1"})'
  );
  // HTTP 500 even with FORBIDDEN extensions stays uncertain fallback + requestId
  assert.equal(
    formatSafeManagementError({
      name: 'GraphQLRequestError',
      status: 500,
      extensions: { code: 'FORBIDDEN' },
      requestId: 'req-500',
    }, 'kg.error.uncertain'),
    'kg.error.uncertain (common.loadFailure.requestId:{"id":"req-500"})'
  );
});

test('shouldReleasePendingOnTopLevelError releases ONLY initial pre-execution rejections and never recover/5xx/uncertain', () => {
  const forbidden200 = { name: 'GraphQLRequestError', extensions: { code: 'FORBIDDEN' } };
  const invalidInput = { name: 'GraphQLRequestError', extensions: { code: 'INVALID_INPUT' } };
  const http500WithForbidden = { name: 'GraphQLRequestError', status: 500, extensions: { code: 'FORBIDDEN' } };
  const timeout = { name: 'GraphQLRequestError', extensions: { code: 'REQUEST_TIMEOUT' } };
  const network = new TypeError('Failed to fetch');
  const unknown403 = { name: 'GraphQLRequestError', status: 403, message: 'Forbidden' };

  assert.equal(shouldReleasePendingOnTopLevelError(false, forbidden200), true);
  assert.equal(shouldReleasePendingOnTopLevelError(false, invalidInput), true);
  // Recover attempt must NEVER drop pending even if currently forbidden
  assert.equal(shouldReleasePendingOnTopLevelError(true, forbidden200), false);
  // Uncertain / 5xx / timeout / network / unknown WAF 403 must keep pending
  assert.equal(shouldReleasePendingOnTopLevelError(false, http500WithForbidden), false);
  assert.equal(shouldReleasePendingOnTopLevelError(false, timeout), false);
  assert.equal(shouldReleasePendingOnTopLevelError(false, network), false);
  assert.equal(shouldReleasePendingOnTopLevelError(false, unknown403), false);
});
