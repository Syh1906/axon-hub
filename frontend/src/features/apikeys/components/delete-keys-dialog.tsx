import { Trash2 } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { classifyMutationOutcome } from '@/lib/error-parser';
import { extractNumberID } from '@/lib/utils';
import { Alert, AlertDescription } from '@/components/ui/alert';
import { ConfirmDialog } from '@/components/confirm-dialog';
import { useDeleteApiKeys } from '../data/apikeys';

export type DeleteKeyTarget = { id: string; name: string; displayName?: string };

export function resolveDeleteErrorMessage(
  error: unknown,
  t: (key: string, opts?: Record<string, unknown>) => string
): { message: string; requestId?: string } | null {
  const outcome = classifyMutationOutcome(error);
  if (outcome.kind === 'auth') return null;
  if (outcome.kind === 'local') return { message: outcome.message };
  if (outcome.kind === 'rejected') {
    let message: string;
    switch (outcome.code) {
      case 'FORBIDDEN':
        if (outcome.resource === 'api_key_personal_owner') {
          message = t('apikeys.delete.errors.personalOwnerOnly');
        } else if (outcome.resource === 'api_key_noauth') {
          message = t('apikeys.delete.errors.systemKeyProtected');
        } else {
          message = t('apikeys.delete.errors.permissionDenied');
        }
        break;
      case 'NOT_FOUND':
      case 'CONFLICT':
        message = t('apikeys.delete.errors.notFoundOrChanged');
        break;
      case 'INVALID_INPUT':
      case 'VALIDATION_FAILED':
        message = t('apikeys.delete.errors.invalidSelection');
        break;
      default:
        message = t('apikeys.delete.failed');
    }
    return { message, requestId: outcome.requestId };
  }
  return { message: t('apikeys.delete.failed'), requestId: outcome.requestId };
}

export function DeleteKeysDialog({
  keys,
  open,
  onOpenChange,
  onDeleted,
  onBeforeConfirm,
}: {
  keys: DeleteKeyTarget[];
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onDeleted: () => void;
  onBeforeConfirm?: () => boolean;
}) {
  const { t } = useTranslation();
  const deletion = useDeleteApiKeys({ onBeforeCacheSync: onDeleted });
  const errorFeedback = deletion.isError ? resolveDeleteErrorMessage(deletion.error, t) : null;
  return (
    <ConfirmDialog
      open={open}
      onOpenChange={(next) => {
        if (!deletion.isPending) onOpenChange(next);
      }}
      title={
        <span className='flex items-center gap-2'>
          <Trash2 className='text-destructive size-5' />
          {t('apikeys.delete.title', { count: keys.length })}
        </span>
      }
      desc={
        <div className='flex flex-col gap-3'>
          <p>{t('apikeys.delete.description')}</p>
          <p className='text-muted-foreground text-xs'>{t('apikeys.delete.inFlight')}</p>
          {errorFeedback && (
            <Alert variant='destructive'>
              <AlertDescription className='flex flex-col gap-1'>
                <span>{errorFeedback.message}</span>
                {errorFeedback.requestId && (
                  <span className='text-xs opacity-80'>{t('common.loadFailure.requestId', { id: errorFeedback.requestId })}</span>
                )}
              </AlertDescription>
            </Alert>
          )}
        </div>
      }
      cancelBtnText={t('common.buttons.cancel')}
      confirmText={t('apikeys.delete.confirm')}
      destructive
      disabled={!keys.length || deletion.isSuccess}
      isLoading={deletion.isPending}
      handleConfirm={async () => {
        if (onBeforeConfirm && !onBeforeConfirm()) return;
        try {
          await deletion.mutateAsync(keys.map((key) => key.id));
        } catch {
          // Keep the selection and dialog visible; never retry an uncertain delete.
        }
      }}
    >
      <ul className='bg-muted/30 max-h-48 overflow-y-auto rounded-md border p-3 text-sm'>
        {keys.map((key) => (
          <li key={key.id} className='flex items-start justify-between gap-3 py-1'>
            <span className='min-w-0 break-words'>{key.displayName || key.name}</span>
            <span className='text-muted-foreground shrink-0'>#{extractNumberID(key.id)}</span>
          </li>
        ))}
      </ul>
    </ConfirmDialog>
  );
}
