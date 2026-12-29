import { useCallback } from 'react';
import {
  formatSafeGraphQLError,
  getDuplicateErrorInfo,
  isDuplicateError,
  notifyGraphQLError,
  parseGraphQLErrors,
  type ParsedGraphQLError,
} from '@/lib/error-parser';

export interface ErrorHandlerOptions {
  /** Context/operation name for the error (e.g., "Create API Key") */
  context?: string;
  /** Optional i18n fallback key when the error cannot be safely classified */
  fallbackKey?: string;
  /** Specific error code to handle differently */
  onDuplicate?: (info: { resource?: string; field?: string; value?: string }) => void;
  /** Callback for specific error codes */
  onErrorCode?: (code: string, error: ParsedGraphQLError) => boolean | void;
  /** Whether to show toast notification */
  showToast?: boolean;
}

export function useErrorHandler() {
  const handleError = useCallback((error: unknown, options?: string | ErrorHandlerOptions) => {
    const opts: ErrorHandlerOptions = typeof options === 'string' ? { context: options } : options || {};
    const { fallbackKey, onDuplicate, onErrorCode, showToast = true } = opts;
    const formatOpts = fallbackKey ? { fallbackKey } : undefined;

    const graphqlErrors = parseGraphQLErrors(error);
    if (graphqlErrors.length > 0) {
      const firstError = graphqlErrors[0];
      const { code, extensions } = firstError;

      if (onErrorCode) {
        const handled = onErrorCode(code, firstError);
        if (handled === true) return { type: code, handled: true };
      }

      if ((code === 'DUPLICATE_NAME' || code === 'ALREADY_EXISTS') && onDuplicate) {
        const info = getDuplicateErrorInfo(error);
        if (info) {
          onDuplicate(info);
          return { type: 'duplicate', ...info };
        }
      }

      const formatted = showToast ? notifyGraphQLError(error, formatOpts) : formatSafeGraphQLError(error, formatOpts);
      if (formatted.kind === 'canceled' || formatted.kind === 'auth') {
        return { type: formatted.kind, message: '' };
      }
      return {
        type: code.toLowerCase(),
        code,
        message: formatted.message,
        extensions,
      };
    }

    const formatted = showToast ? notifyGraphQLError(error, formatOpts) : formatSafeGraphQLError(error, formatOpts);
    return { type: formatted.kind, message: formatted.message };
  }, []);

  /**
   * Check if an error is a duplicate error
   */
  const checkIsDuplicateError = useCallback((error: unknown) => {
    return isDuplicateError(error);
  }, []);

  /**
   * Get duplicate error info
   */
  const getDuplicateInfo = useCallback((error: unknown) => {
    return getDuplicateErrorInfo(error);
  }, []);

  return { 
    handleError, 
    isDuplicateError: checkIsDuplicateError,
    getDuplicateInfo 
  };
}
