import { useId } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { useSetNewAPIManagementURL } from '../data/channel-accounts';
import { useRefreshChannelUpstreams } from '../data/channel-upstream';
import type { ChannelUpstreamState } from '../data/schema';

type Props = {
  state: ChannelUpstreamState;
  modelURL: string;
  canWrite: boolean;
  editing: boolean;
  setEditing: (editing: boolean) => void;
};

export function NewAPIManagementAddress({ state, modelURL, canWrite, editing, setEditing }: Props) {
  const { t } = useTranslation();
  const id = useId();
  const save = useSetNewAPIManagementURL(state.channelId);
  const refresh = useRefreshChannelUpstreams();
  const address = state.settings.newAPIManagementURL;
  const label = t('channels.accounts.managementURL');
  const invalid = save.error?.message === 'INVALID_MANAGEMENT_URL';
  if (!editing || !canWrite) {
    return (
      <div className='flex flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border px-3 py-2 text-sm'>
        <span className='font-medium'>{label}</span>
        <span className='text-muted-foreground min-w-0 flex-1 break-all'>
          {address || t('channels.accounts.managementURLDefault', { url: modelURL })}
        </span>
        {canWrite && (
          <Button
            type='button'
            variant='link'
            size='sm'
            onClick={() => {
              save.reset();
              setEditing(true);
            }}
          >
            {t('channels.accounts.editAddress')}
          </Button>
        )}
      </div>
    );
  }
  return (
    <form
      aria-labelledby={id + '-label'}
      className='grid gap-2 border-b pb-4'
      onSubmit={(event) => {
        event.preventDefault();
        const value = String(new FormData(event.currentTarget).get('address') ?? '').trim();
        save.mutate(value, {
          onSuccess: (updated) => {
            setEditing(false);
            if (updated.settings.enabled && updated.settings.newAPIManagementURL !== address) {
              refresh.mutate({ channelIds: [state.channelId], force: true, silent: true });
            }
          },
        });
      }}
    >
      <Label id={id + '-label'} htmlFor={id}>
        {label}
      </Label>
      <p id={id + '-hint'} className='text-muted-foreground text-xs'>
        {t('channels.accounts.managementURLHint')}
      </p>
      <Input
        id={id}
        name='address'
        type='url'
        autoFocus
        autoComplete='off'
        spellCheck={false}
        defaultValue={address}
        placeholder={modelURL}
        disabled={save.isPending}
        aria-invalid={invalid || undefined}
        aria-describedby={id + (invalid ? '-error' : '-hint')}
        onChange={() => {
          if (save.isError) save.reset();
        }}
      />
      {invalid && (
        <p id={id + '-error'} role='alert' className='text-destructive text-sm'>
          {t('channels.accounts.invalidManagementURL')}
        </p>
      )}
      <p className='text-muted-foreground text-xs break-all'>{t('channels.accounts.modelRequestURL', { url: modelURL })}</p>
      <div className='flex justify-end gap-2'>
        <Button type='button' variant='outline' disabled={save.isPending} onClick={() => setEditing(false)}>
          {t('common.buttons.cancel')}
        </Button>
        <Button type='submit' disabled={save.isPending}>
          {t('channels.accounts.saveAddress')}
        </Button>
      </div>
    </form>
  );
}
