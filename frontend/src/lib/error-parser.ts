/**
 * GraphQL Error Parser
 * 
 * Parses GraphQL errors and extracts structured information from extensions.code
 * for client-side error handling and i18n translation.
 */

import { toast } from 'sonner';
import { ZodError } from 'zod';
import i18n from './i18n';
import { loadErrorKey, loadErrorRequestId, readFailureToastId } from './load-error';

export type GraphQLErrorCode =
  | 'INVALID_INPUT'
  | 'VALIDATION_FAILED'
  | 'DUPLICATE_NAME'
  | 'ALREADY_EXISTS'
  | 'CONFLICT'
  | 'NOT_FOUND'
  | 'UNAUTHENTICATED'
  | 'FORBIDDEN'
  | 'INTERNAL_SERVER_ERROR'
  | string;

export const DETERMINISTIC_REJECTION_CODES: Record<string, true> = {
  FORBIDDEN: true,
  INVALID_INPUT: true,
  VALIDATION_FAILED: true,
  DUPLICATE_NAME: true,
  ALREADY_EXISTS: true,
  NOT_FOUND: true,
  CONFLICT: true,
};

export class LocalValidationError extends Error {
  readonly isLocalValidation = true;
  constructor(message: string) {
    super(message);
    this.name = 'LocalValidationError';
  }
}

export type MutationOutcomeClassification =
  | { kind: 'local'; message: string }
  | { kind: 'auth'; requestId?: string }
  | {
      kind: 'rejected';
      code: string;
      resource?: string;
      message: string;
      requestId?: string;
    }
  | { kind: 'uncertain'; requestId?: string };

/**
 * Classifies mutation errors with a strict conservative precedence:
 * 1. Local unsent validation error -> 'local'
 * 2. Auth failure already handled by 401 redirect -> 'auth'
 * 3. Transport/timeout/HTTP >= 500/non-JSON -> 'uncertain' (never overridden)
 * 4. Trusted non-5xx GraphQL error whose extensions.code is in the rejection
 *    whitelist -> 'rejected'
 * 5. Everything else -> 'uncertain'
 */
export function classifyMutationOutcome(error: unknown): MutationOutcomeClassification {
  if (
    error instanceof LocalValidationError ||
    (typeof error === 'object' && error !== null && 'isLocalValidation' in error && error.isLocalValidation === true)
  ) {
    return { kind: 'local', message: error instanceof Error ? error.message : String(error) };
  }

  if (typeof error === 'object' && error !== null) {
    const err = error as {
      name?: string;
      message?: string;
      status?: number;
      isAuthError?: boolean;
      extensions?: Record<string, unknown>;
      requestId?: string;
    };
    const requestId = typeof err.requestId === 'string' ? err.requestId : undefined;

    if (err.isAuthError || err.status === 401) {
      return { kind: 'auth', requestId };
    }

    // Any HTTP 5xx or HTTP 408 Request Timeout (even if body contains extensions) stays uncertain.
    if (typeof err.status === 'number' && (err.status >= 500 || err.status === 408)) {
      return { kind: 'uncertain', requestId };
    }

    const code = typeof err.extensions?.code === 'string' ? err.extensions.code : undefined;
    if (code === 'REQUEST_TIMEOUT' || code === 'INTERNAL_SERVER_ERROR') {
      return { kind: 'uncertain', requestId };
    }

    // Trusted GraphQLRequestError: HTTP 200 GraphQL error (status === undefined or 200)
    // or parsed HTTP 403/4xx carrying a whitelisted deterministic code.
    if (
      err.name === 'GraphQLRequestError' &&
      code &&
      DETERMINISTIC_REJECTION_CODES[code] === true &&
      (err.status === undefined || err.status === 200 || (err.status >= 400 && err.status < 500))
    ) {
      const resource = typeof err.extensions?.resource === 'string' ? err.extensions.resource : undefined;
      return {
        kind: 'rejected',
        code,
        resource,
        message: typeof err.message === 'string' ? err.message : '',
        requestId,
      };
    }

    return { kind: 'uncertain', requestId };
  }

  return { kind: 'uncertain' };
}

export interface ParsedGraphQLError {
  /** Machine-readable error code from extensions.code */
  code: GraphQLErrorCode;
  /** Human-readable error message */
  message: string;
  /** Additional data from extensions (e.g., resource, field, value) */
  extensions: Record<string, unknown>;
  /** Original error object */
  originalError: unknown;
}

/**
 * Check if an array element from GraphQL response.errors has a string message.
 */
function isGraphQLErrorEntry(error: unknown): error is {
  message: string;
  extensions?: Record<string, unknown>;
} {
  return (
    typeof error === 'object' &&
    error !== null &&
    'message' in error &&
    typeof (error as { message: string }).message === 'string'
  );
}

/**
 * Check if a top-level thrown error actually carries GraphQL error metadata
 * rather than being a generic Error, AbortError, ZodError, or LocalValidationError.
 */
function isTopLevelGraphQLError(error: unknown): error is {
  message: string;
  extensions?: Record<string, unknown>;
} {
  if (!isGraphQLErrorEntry(error)) return false;
  if (error instanceof ZodError || error instanceof LocalValidationError || isAbortLikeError(error)) {
    return false;
  }
  if ('isLocalValidation' in error && error.isLocalValidation === true) {
    return false;
  }
  const hasExtensions =
    'extensions' in error && typeof error.extensions === 'object' && error.extensions !== null;
  const isNamedGraphQLError = 'name' in error && error.name === 'GraphQLRequestError';
  return hasExtensions || isNamedGraphQLError;
}

/**
 * Extract extensions from error
 * Handles both direct extensions and nested in GraphQLRequestError
 */
function getErrorExtensions(error: unknown): Record<string, unknown> | undefined {
  if (!isGraphQLErrorEntry(error)) {
    return undefined;
  }

  // Direct extensions property
  if (error.extensions) {
    return error.extensions as Record<string, unknown>;
  }

  return undefined;
}

/**
 * Parse a single GraphQL error
 */
function parseSingleError(error: unknown): ParsedGraphQLError | null {
  if (!isGraphQLErrorEntry(error)) {
    return null;
  }

  const extensions = getErrorExtensions(error) || {};
  const code: GraphQLErrorCode =
    typeof extensions.code === 'string' && extensions.code.length > 0 ? extensions.code : 'INTERNAL_SERVER_ERROR';

  return {
    code,
    message: error.message,
    extensions,
    originalError: error,
  };
}

/**
 * Parse GraphQL errors from various error formats
 *
 * Supported formats:
 * 1. { errors: [{ message, extensions }] }
 * 2. { response: { errors: [...] } }
 * 3. Raw error with message and extensions (e.g., GraphQLRequestError)
 * 4. Array of errors
 */
export function parseGraphQLErrors(error: unknown): ParsedGraphQLError[] {
  if (!error) {
    return [];
  }

  // Format 1: { errors: [...] }
  if (typeof error === 'object' && error !== null && 'errors' in error) {
    const errors = (error as { errors: unknown[] }).errors;
    if (Array.isArray(errors)) {
      return errors.map(parseSingleError).filter((e): e is ParsedGraphQLError => e !== null);
    }
  }

  // Format 2: { response: { errors: [...] } }
  if (typeof error === 'object' && error !== null && 'response' in error) {
    const response = (error as { response: unknown }).response;
    if (typeof response === 'object' && response !== null && 'errors' in response) {
      const errors = (response as { errors: unknown[] }).errors;
      if (Array.isArray(errors)) {
        return errors.map(parseSingleError).filter((e): e is ParsedGraphQLError => e !== null);
      }
    }
  }

  // Format 3: Array of errors
  if (Array.isArray(error)) {
    return error.map(parseSingleError).filter((e): e is ParsedGraphQLError => e !== null);
  }

  // Format 4: Single error with GraphQL extensions or GraphQLRequestError identity
  if (isTopLevelGraphQLError(error)) {
    const extensions = getErrorExtensions(error) || {};
    const code: GraphQLErrorCode =
      typeof extensions.code === 'string' && extensions.code.length > 0 ? extensions.code : 'INTERNAL_SERVER_ERROR';
    return [{
      code,
      message: error.message,
      extensions,
      originalError: error,
    }];
  }

  return [];
}

/**
 * Get the first error code from a GraphQL error
 */
export function getErrorCode(error: unknown): GraphQLErrorCode | null {
  const errors = parseGraphQLErrors(error);
  return errors.length > 0 ? errors[0].code : null;
}

/**
 * Check if error is a specific code
 */
export function isErrorCode(error: unknown, code: GraphQLErrorCode): boolean {
  return getErrorCode(error) === code;
}

/**
 * Check if error is a duplicate error
 */
export function isDuplicateError(error: unknown): boolean {
  const code = getErrorCode(error);
  return code === 'DUPLICATE_NAME' || code === 'ALREADY_EXISTS';
}

/**
 * Get duplicate error info
 */
export function getDuplicateErrorInfo(error: unknown): { 
  resource?: string; 
  field?: string; 
  value?: string;
} | null {
  const errors = parseGraphQLErrors(error);
  if (errors.length === 0) return null;
  
  const err = errors[0];
  if (err.code !== 'DUPLICATE_NAME' && err.code !== 'ALREADY_EXISTS') {
    return null;
  }

  return {
    resource: err.extensions.resource as string | undefined,
    field: err.extensions.field as string | undefined,
    value: err.extensions.value as string | undefined,
  };
}

/**
 * Get i18n key for error code
 */
const ERROR_CODE_I18N_MAP: Record<string, string> = {
  DUPLICATE_NAME: 'common.errors.duplicateName',
  ALREADY_EXISTS: 'common.errors.duplicateKey',
  CONFLICT: 'common.errors.conflict',
  NOT_FOUND: 'common.errors.notFound',
  INVALID_INPUT: 'common.errors.validationError',
  VALIDATION_FAILED: 'common.errors.validationError',
  UNAUTHENTICATED: 'common.errors.sessionExpired',
  FORBIDDEN: 'common.errors.forbidden',
  INTERNAL_SERVER_ERROR: 'common.errors.internalServerError',
};

const SAFE_DISPLAYABLE_CODES: Record<string, true> = {
  DUPLICATE_NAME: true,
  ALREADY_EXISTS: true,
  CONFLICT: true,
  NOT_FOUND: true,
  INVALID_INPUT: true,
  VALIDATION_FAILED: true,
  FORBIDDEN: true,
};

export function getErrorI18nKey(code: GraphQLErrorCode | null): string {
  return code && ERROR_CODE_I18N_MAP[code] ? ERROR_CODE_I18N_MAP[code] : 'common.errors.internalServerError';
}

/**
 * Get i18n parameters for error
 */
export function getErrorI18nParams(error: ParsedGraphQLError): Record<string, string> {
  const params: Record<string, string> = {};

  // Add common extensions as params
  if (error.extensions.resource) {
    params.resource = String(error.extensions.resource);
  }
  if (error.extensions.field) {
    params.field = String(error.extensions.field);
  }
  if (error.extensions.value) {
    params.value = String(error.extensions.value);
    params.name = String(error.extensions.value); // alias for convenience
  }

  return params;
}

export interface FormattedSafeError {
  kind: 'canceled' | 'auth' | 'local' | 'validation' | 'read' | 'graphql' | 'unknown';
  message: string;
  description?: string;
  code?: string;
  requestId?: string;
  toastId?: string;
}

function isAbortLikeError(error: unknown): boolean {
  if (typeof DOMException !== 'undefined' && error instanceof DOMException && error.name === 'AbortError') {
    return true;
  }
  return typeof error === 'object' && error !== null && 'name' in error && error.name === 'AbortError';
}

function extractHttpStatus(error: unknown): number | undefined {
  if (typeof Response !== 'undefined' && error instanceof Response) {
    return error.status;
  }
  if (typeof error === 'object' && error !== null && 'status' in error && typeof error.status === 'number') {
    return error.status;
  }
  return undefined;
}

function extractRequestId(error: unknown): string | undefined {
  const fromLoad = loadErrorRequestId(error);
  if (fromLoad) return fromLoad;
  if (typeof error === 'object' && error !== null && 'requestId' in error && typeof error.requestId === 'string' && error.requestId) {
    return error.requestId;
  }
  return undefined;
}

/**
 * Single pure source of truth for translating any client/GraphQL/HTTP failure
 * into a safe, localized user-facing message without leaking raw SQL, stack
 * traces, or internal backend error strings.
 */
export function formatSafeGraphQLError(
  error: unknown,
  options?: { fallbackKey?: string }
): FormattedSafeError {
  if (isAbortLikeError(error)) {
    return { kind: 'canceled', message: '' };
  }

  const requestId = extractRequestId(error);
  const status = extractHttpStatus(error);
  const transportHandledAuth =
    typeof error === 'object' && error !== null && 'isAuthError' in error && error.isAuthError === true;
  if (transportHandledAuth) {
    // Transport already ran token-guarded logout + toast + redirect; suppress duplicate toast.
    return { kind: 'auth', message: '', requestId };
  }
  if (status === 401) {
    // Unhandled 401 (e.g. REST ApiError without transport logout/redirect): still surface safe session-expired copy.
    return { kind: 'auth', message: i18n.t('common.errors.sessionExpired'), requestId };
  }

  if (
    error instanceof LocalValidationError ||
    (typeof error === 'object' && error !== null && 'isLocalValidation' in error && error.isLocalValidation === true)
  ) {
    return {
      kind: 'local',
      message: error instanceof Error ? error.message : String(error),
    };
  }

  if (status === 304) {
    return { kind: 'graphql', message: i18n.t('common.errors.contentNotModified'), requestId };
  }
  if (status === 204) {
    return { kind: 'graphql', message: i18n.t('common.errors.contentNotFound'), requestId };
  }

  const pathname = typeof window !== 'undefined' && window.location ? window.location.pathname : '';
  const readToastId = readFailureToastId(error, pathname);
  if (readToastId) {
    return {
      kind: 'read',
      message: i18n.t(loadErrorKey(error)),
      requestId,
      toastId: readToastId,
    };
  }

  if (error instanceof ZodError) {
    const details =
      error.issues
        ?.map((issue) => {
          const path = issue.path.join('.');
          return path ? `${path}: ${issue.message}` : issue.message;
        })
        .join(', ') || i18n.t('common.errors.validationError');
    return {
      kind: 'validation',
      message: i18n.t('common.errors.validationError'),
      description: i18n.t('common.errors.validationFailed', { details }),
    };
  }

  // Never override HTTP 5xx or timeout/internal server errors with raw messages.
  if (typeof status === 'number' && status >= 500) {
    return {
      kind: 'unknown',
      message: i18n.t(options?.fallbackKey ?? 'common.errors.internalServerError'),
      requestId,
    };
  }

  const graphqlErrors = parseGraphQLErrors(error);
  if (graphqlErrors.length > 0) {
    const first = graphqlErrors[0];
    const code = first.code;
    if (code === 'UNAUTHENTICATED') {
      return { kind: 'auth', message: i18n.t('common.errors.sessionExpired'), code, requestId };
    }
    if (
      code === 'REQUEST_TIMEOUT' ||
      code === 'CLIENT_READ_TIMEOUT' ||
      code === 'REQUEST_BODY_TIMEOUT' ||
      code === 'REQUEST_BODY_INCOMPLETE' ||
      code === 'REQUEST_BODY_READ_FAILED' ||
      code === 'STATISTICS_PENDING' ||
      code === 'STATISTICS_RANGE_CHANGED'
    ) {
      return {
        kind: 'graphql',
        code,
        message: i18n.t(loadErrorKey(error)),
        requestId,
      };
    }

    if (SAFE_DISPLAYABLE_CODES[code] === true) {
      const resource = typeof first.extensions?.resource === 'string' ? first.extensions.resource : undefined;
      if (code === 'FORBIDDEN') {
        if (resource === 'api_key_personal_owner') {
          return { kind: 'graphql', code, message: i18n.t('kg.error.personalOwnerOnly'), requestId };
        }
        if (resource === 'api_key_noauth') {
          return { kind: 'graphql', code, message: i18n.t('kg.error.systemKeyProtected'), requestId };
        }
        return { kind: 'graphql', code, message: i18n.t('common.errors.forbidden'), requestId };
      }

      const i18nKey = getErrorI18nKey(code);
      const params = getErrorI18nParams(first);
      if (i18nKey === 'common.errors.notFound' && !params.resource) {
        params.resource = i18n.t('common.errors.resourceFallback');
      }
      if (i18nKey === 'common.errors.duplicateName' && !params.value) {
        return { kind: 'graphql', code, message: i18n.t('common.errors.duplicateKey'), requestId };
      }
      if (code === 'INVALID_INPUT' || code === 'VALIDATION_FAILED') {
        // Always display localized generic validation copy instead of echoing
        // arbitrary server strings that may embed SQLSTATE/driver details.
        return { kind: 'graphql', code, message: i18n.t('common.errors.validationError'), requestId };
      }
      return {
        kind: 'graphql',
        code,
        message: i18n.t(i18nKey, params),
        requestId,
      };
    }

    if (status === 403 && !first.extensions?.code) {
      return {
        kind: 'graphql',
        code: 'FORBIDDEN',
        message: i18n.t('common.errors.forbidden'),
        requestId,
      };
    }

    return {
      kind: 'unknown',
      code,
      message: i18n.t(options?.fallbackKey ?? 'common.errors.somethingWentWrong'),
      requestId,
    };
  }

  if (status === 403) {
    return {
      kind: 'graphql',
      code: 'FORBIDDEN',
      message: i18n.t('common.errors.forbidden'),
      requestId,
    };
  }

  return {
    kind: 'unknown',
    message: i18n.t(options?.fallbackKey ?? 'common.errors.somethingWentWrong'),
    requestId,
  };
}

export function formatInlineError(error: unknown, fallbackKey?: string): string {
  const formatted = formatSafeGraphQLError(error, { fallbackKey });
  if (formatted.kind === 'canceled' || !formatted.message) {
    return '';
  }
  if (formatted.requestId) {
    return `${formatted.message} (${i18n.t('common.loadFailure.requestId', { id: formatted.requestId })})`;
  }
  return formatted.message;
}

export function notifyGraphQLError(error: unknown, options?: { fallbackKey?: string }): FormattedSafeError {
  const formatted = formatSafeGraphQLError(error, options);
  if (formatted.kind === 'canceled' || !formatted.message) {
    return formatted;
  }
  const description =
    formatted.description ??
    (formatted.requestId ? i18n.t('common.loadFailure.requestId', { id: formatted.requestId }) : undefined);
  toast.error(formatted.message, {
    ...(formatted.toastId ? { id: formatted.toastId } : {}),
    duration: 5000,
    ...(description ? { description } : {}),
  });
  return formatted;
}
