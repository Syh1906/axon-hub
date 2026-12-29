'use client';

import { IconAlertTriangle } from '@tabler/icons-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { usePermissions } from '@/hooks/usePermissions';
import { ConfirmDialog } from '@/components/confirm-dialog';
import { useApiKeysContext } from '../context/apikeys-context';
import { useBulkDisableApiKeys } from '../data/apikeys';
import { areBulkTargetsManageable } from '../data/permissions';

export function ApiKeysBulkDisableDialog() {
  const { t } = useTranslation();
  const { user, apiKeyPermissions } = usePermissions();
  const { isDialogOpen, closeDialog, bulkActionTargets, liveApiKeys, resetRowSelection } = useApiKeysContext();
  const bulkDisableApiKeys = useBulkDisableApiKeys();

  if (!isDialogOpen.bulkDisable || bulkActionTargets.length === 0) return null;

  const handleBulkDisable = async () => {
    if (!areBulkTargetsManageable(bulkActionTargets, liveApiKeys, user, apiKeyPermissions.canWrite)) {
      resetRowSelection();
      closeDialog('bulkDisable');
      toast.error(t('apikeys.delete.errors.selectionChanged'));
      return;
    }
    try {
      const ids = bulkActionTargets.map((apiKey) => apiKey.id);
      await bulkDisableApiKeys.mutateAsync(ids);
      resetRowSelection();
      closeDialog('bulkDisable');
    } catch {
      // Mutation error is surfaced by the hook/global handler.
    }
  };

  return (
    <ConfirmDialog
      open={isDialogOpen.bulkDisable}
      onOpenChange={(open) => {
        if (!open && !bulkDisableApiKeys.isPending) closeDialog('bulkDisable');
      }}
      handleConfirm={handleBulkDisable}
      disabled={bulkDisableApiKeys.isPending}
      isLoading={bulkDisableApiKeys.isPending}
      title={
        <span className='text-destructive'>
          <IconAlertTriangle className='stroke-destructive mr-1 inline-block' size={18} />
          {t('apikeys.dialogs.bulkDisable.title')}
        </span>
      }
      desc={t('apikeys.dialogs.bulkDisable.description', { count: bulkActionTargets.length })}
      confirmText={t('common.buttons.disable')}
      cancelBtnText={t('common.buttons.cancel')}
    />
  );
}
