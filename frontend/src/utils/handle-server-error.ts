import { notifyGraphQLError } from '@/lib/error-parser';

export function handleServerError(error: unknown) {
  notifyGraphQLError(error);
}
