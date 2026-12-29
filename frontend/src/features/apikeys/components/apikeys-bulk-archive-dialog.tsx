'use client';

import { IconAlertTriangle } from '@tabler/icons-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { usePermissions } from '@/hooks/usePermissions';
import { ConfirmDialog } from '@/components/confirm-dialog';
import { useApiKeysContext } from '../context/apikeys-context';
import { useBulkArchiveApiKeys } from '../data/apikeys';
import { areBulkTargetsManageable } from '../data/permissions';

export function ApiKeysBulkArchiveDialog() {
  const { t } = useTranslation();
  const { user, apiKeyPermissions } = usePermissions();
  const { isDialogOpen, closeDialog, bulkActionTargets, liveApiKeys, resetRowSelection } = useApiKeysContext();
  const bulkArchiveApiKeys = useBulkArchiveApiKeys();

  if (!isDialogOpen.bulkArchive || bulkActionTargets.length === 0) return null;

  const handleBulkArchive = async () => {
    if (!areBulkTargetsManageable(bulkActionTargets, liveApiKeys, user, apiKeyPermissions.canWrite)) {
      resetRowSelection();
      closeDialog('bulkArchive');
      toast.error(t('apikeys.delete.errors.selectionChanged'));
      return;
    }
    try {
      const ids = bulkActionTargets.map((apiKey) => apiKey.id);
      await bulkArchiveApiKeys.mutateAsync(ids);
      resetRowSelection();
      closeDialog('bulkArchive');
    } catch {
      // Mutation error is surfaced by the hook/global handler.
    }
  };

  return (
    <ConfirmDialog
      open={isDialogOpen.bulkArchive}
      onOpenChange={(open) => {
        if (!open && !bulkArchiveApiKeys.isPending) closeDialog('bulkArchive');
      }}
      handleConfirm={handleBulkArchive}
      disabled={bulkArchiveApiKeys.isPending}
      isLoading={bulkArchiveApiKeys.isPending}
      title={
        <span className='text-destructive'>
          <IconAlertTriangle className='stroke-destructive mr-1 inline-block' size={18} />
          {t('apikeys.dialogs.bulkArchive.title')}
        </span>
      }
      desc={t('apikeys.dialogs.bulkArchive.description', { count: bulkActionTargets.length })}
      confirmText={t('common.buttons.archive')}
      cancelBtnText={t('common.buttons.cancel')}
    />
  );
}
