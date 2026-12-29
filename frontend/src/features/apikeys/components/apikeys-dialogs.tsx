import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { usePermissions } from '@/hooks/usePermissions';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { useApiKeysContext } from '../context/apikeys-context';
import { useApiKey, useUpdateApiKeyProfiles } from '../data/apikeys';
import { areBulkTargetsManageable } from '../data/permissions';
import { type ApiKey, type UpdateApiKeyProfilesInput } from '../data/schema';
import { ApiKeysArchiveDialog } from './apikeys-archive-dialog';
import { ApiKeysBulkArchiveDialog } from './apikeys-bulk-archive-dialog';
import { ApiKeysBulkDisableDialog } from './apikeys-bulk-disable-dialog';
import { ApiKeysBulkEnableDialog } from './apikeys-bulk-enable-dialog';
import { ApiKeysCreateDialog } from './apikeys-create-dialog';
import { ApiKeysEditDialog } from './apikeys-edit-dialog';
import { ApiKeysProfileTemplatesDialog } from './apikeys-profile-templates-dialog';
import { ApiKeyProfilesDialog } from './apikeys-profiles-dialog';
import { ApiKeysRotateDialog } from './apikeys-rotate-dialog';
import { ApiKeysStatusDialog } from './apikeys-status-dialog';
import { ApiKeysViewDialog } from './apikeys-view-dialog';
import { DeleteKeysDialog } from './delete-keys-dialog';

export function ApiKeysDialogs() {
  return (
    <>
      <ApiKeysCreateDialog />
      <ApiKeysEditDialog />
      <ApiKeysDeleteDialog />
      <ApiKeysStatusDialog />
      <ApiKeysViewDialog />
      <ApiKeysArchiveDialog />
      <ApiKeysProfilesDialogWrapper />
      <ApiKeysProfileTemplatesDialogWrapper />
      <ApiKeysBulkDisableDialog />
      <ApiKeysBulkArchiveDialog />
      <ApiKeysBulkEnableDialog />
      <ApiKeysBulkDeleteDialog />
      <ApiKeysRotateDialog />
    </>
  );
}

function ApiKeysDeleteDialog() {
  const { isDialogOpen, closeDialog, selectedApiKey, resetRowSelection } = useApiKeysContext();
  if (!isDialogOpen.delete || !selectedApiKey) return null;
  return (
    <DeleteKeysDialog
      keys={[selectedApiKey]}
      open
      onOpenChange={(open) => !open && closeDialog('delete')}
      onDeleted={() => {
        closeDialog('delete');
        resetRowSelection();
      }}
    />
  );
}

function ApiKeysBulkDeleteDialog() {
  const { t } = useTranslation();
  const { user, apiKeyPermissions } = usePermissions();
  const { isDialogOpen, closeDialog, bulkActionTargets, liveApiKeys, resetRowSelection } = useApiKeysContext();
  if (!isDialogOpen.bulkDelete || !bulkActionTargets.length) return null;
  return (
    <DeleteKeysDialog
      keys={bulkActionTargets}
      open
      onOpenChange={(open) => !open && closeDialog('bulkDelete')}
      onBeforeConfirm={() => {
        if (!areBulkTargetsManageable(bulkActionTargets, liveApiKeys, user, apiKeyPermissions.canWrite)) {
          resetRowSelection();
          closeDialog('bulkDelete');
          toast.error(t('apikeys.delete.errors.selectionChanged'));
          return false;
        }
        return true;
      }}
      onDeleted={() => {
        closeDialog('bulkDelete');
        resetRowSelection();
      }}
    />
  );
}

function ApiKeysProfilesDialogWrapper() {
  const { t } = useTranslation();
  const { isDialogOpen, closeDialog, selectedApiKey } = useApiKeysContext();
  const updateProfilesMutation = useUpdateApiKeyProfiles();
  const activeKeyId = isDialogOpen.profiles ? selectedApiKey?.id || '' : '';
  const { data: apiKeyDetail, isPending, isFetching, fetchStatus, isError, refetch } = useApiKey(activeKeyId);
  // Pin the freshly loaded detail for the open dialog session so:
  // 1) a stale-cache refetch (including offline fetchStatus === 'paused') finishes before mounting, and
  // 2) a later background refetch failure never tears down an in-progress draft.
  const [sessionDetail, setSessionDetail] = useState<{ id: string; data: ApiKey } | null>(null);

  useEffect(() => {
    if (!activeKeyId) {
      setSessionDetail(null);
      return;
    }
    setSessionDetail((prev) => (prev?.id === activeKeyId ? prev : null));
  }, [activeKeyId]);

  useEffect(() => {
    if (!activeKeyId || isPending || isFetching || fetchStatus === 'paused' || isError || !apiKeyDetail) return;
    setSessionDetail((prev) => (prev?.id === activeKeyId ? prev : { id: activeKeyId, data: apiKeyDetail }));
  }, [activeKeyId, isPending, isFetching, fetchStatus, isError, apiKeyDetail]);

  if (!isDialogOpen.profiles || !selectedApiKey) {
    return null;
  }

  const readyDetail = sessionDetail?.id === selectedApiKey.id ? sessionDetail.data : null;

  if (!readyDetail && (isPending || isFetching || fetchStatus === 'paused' || !isError)) {
    return (
      <Dialog open onOpenChange={(open) => !open && closeDialog('profiles')}>
        <DialogContent className='sm:max-w-md'>
          <DialogHeader>
            <DialogTitle>{t('apikeys.profiles.title')}</DialogTitle>
            <DialogDescription>{t('common.loading')}</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant='outline' onClick={() => closeDialog('profiles')}>
              {t('common.buttons.cancel')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    );
  }

  if (!readyDetail) {
    return (
      <Dialog open onOpenChange={(open) => !open && closeDialog('profiles')}>
        <DialogContent className='sm:max-w-md'>
          <DialogHeader>
            <DialogTitle>{t('apikeys.profiles.title')}</DialogTitle>
            <DialogDescription>{t('common.errors.loadFailed')}</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant='outline' onClick={() => closeDialog('profiles')}>
              {t('common.buttons.close')}
            </Button>
            <Button onClick={() => void refetch()}>{t('common.buttons.retry')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    );
  }

  const handleSubmit = (data: UpdateApiKeyProfilesInput) => {
    if (!selectedApiKey?.id) return;

    updateProfilesMutation.mutate(
      { id: selectedApiKey.id, input: data },
      {
        onSuccess: () => {
          closeDialog('profiles');
        },
      }
    );
  };

  return (
    <ApiKeyProfilesDialog
      open={isDialogOpen.profiles}
      onOpenChange={(open) => !open && closeDialog('profiles')}
      onSubmit={handleSubmit}
      loading={updateProfilesMutation.isPending}
      apiKeyName={readyDetail.displayName || readyDetail.name}
      initialData={
        readyDetail.profiles
          ? {
              activeProfile: readyDetail.profiles.activeProfile || readyDetail.profiles.profiles?.[0]?.name || 'Default',
              profiles: readyDetail.profiles.profiles || [],
            }
          : undefined
      }
    />
  );
}

function ApiKeysProfileTemplatesDialogWrapper() {
  const { isDialogOpen, closeDialog } = useApiKeysContext();

  return (
    <ApiKeysProfileTemplatesDialog open={isDialogOpen.profileTemplates} onOpenChange={(open) => !open && closeDialog('profileTemplates')} />
  );
}
