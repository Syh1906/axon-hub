import { useState, type ReactNode } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Button } from '@/components/ui/button';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import { openGroupBridge } from '../data/group-bridge';
import type { PluginUIAction } from '../data/plugin-ui';
import { pluginSessionId, resolvePluginTitle } from '../plugin-ui';
import { PluginFrame } from './plugin-frame';

export type GroupSelection = {
  action: PluginUIAction;
  ids: number[];
  batch: boolean;
};

type GroupActionProps = {
  selection: GroupSelection;
  project: string;
  onClose: () => void;
  onSaved?: (ids: number[]) => void;
  onSaving?: (busy: boolean) => void;
};

function GroupActionContent({ selection, project, onClose, onSaved, onSaving }: GroupActionProps) {
  const { t, i18n } = useTranslation();
  const client = useQueryClient();
  const [instance] = useState(pluginSessionId);
  const { action, ids } = selection;
  const title = resolvePluginTitle(action.title, i18n.language, action.key);
  const bridge = useQuery({
    queryKey: ['plugin-group-dialog', instance],
    queryFn: ({ signal }) => openGroupBridge(project, action, ids, signal, (completed) => {
      if (selection.batch) onSaved?.(completed);
      void client.invalidateQueries({ queryKey: ['managedKeyGroups'], predicate: q => q.queryKey[2] === project });
      void client.invalidateQueries({ queryKey: ['consumption', 'ranked', 'leaderboard'], predicate: q => q.meta?.groupReport === true });
      void client.invalidateQueries({ queryKey: ['managedGroupUsage'], predicate: q => q.meta?.groupReport === true });
    }, onSaving && { onSaving }),
    gcTime: 0,
    staleTime: Infinity,
    retry: false,
  });
  if (bridge.isPending) return <p role='status'>{t('kg.loading')}</p>;
  if (bridge.isError) return (
    <div role='alert'>
      <p>{t('plugins.groups.loadFailed')}</p>
      <Button variant='outline' onClick={() => void bridge.refetch()}>{t('kg.reload')}</Button>
    </div>
  );
  return <PluginFrame pluginId={action.pluginID} actionKey={action.key} entry={action.effect.entry}
    title={title} groupBridge={bridge.data} onNavigate={onClose} />;
}

export function GroupActionDialog(props: GroupActionProps) {
  const { i18n } = useTranslation();
  const { action } = props.selection;
  return (
    <Dialog open onOpenChange={open => { if (!open) props.onClose(); }}>
      <DialogContent className='flex h-[min(80dvh,600px)] flex-col overflow-hidden sm:max-w-3xl' aria-describedby={undefined}>
        <DialogHeader className='shrink-0 pr-6'>
          <DialogTitle>{resolvePluginTitle(action.title, i18n.language, action.key)}</DialogTitle>
        </DialogHeader>
        <GroupActionContent {...props} />
      </DialogContent>
    </Dialog>
  );
}

export function GroupActionPopover({ action, project, group, children }: {
  action: PluginUIAction;
  project: string;
  group: { id: number; name: string };
  children: ReactNode;
}) {
  const { i18n } = useTranslation();
  const [open, setOpen] = useState(false);
  const [saving, setSaving] = useState(false);
  const label = resolvePluginTitle(action.title, i18n.language, action.key) + ' · ' + group.name;
  return (
    <Popover open={open} onOpenChange={next => { if (!saving) setOpen(next); }}>
      <PopoverTrigger asChild>
        <button type='button' aria-label={label}
          className='hover:bg-muted data-[state=open]:bg-primary/10 focus-visible:ring-ring inline-flex max-w-48 rounded px-2 py-1 outline-none focus-visible:ring-2'>
          {children}
        </button>
      </PopoverTrigger>
      {open && (
        <PopoverContent aria-label={label} sticky='always' collisionPadding={12}
          className='flex h-[min(352px,80dvh,var(--radix-popover-content-available-height))] w-[340px] max-w-[calc(100vw-24px)] flex-col overflow-hidden p-0'>
          <GroupActionContent selection={{ action, ids: [group.id], batch: false }} project={project}
            onClose={() => setOpen(false)} onSaving={setSaving} />
        </PopoverContent>
      )}
    </Popover>
  );
}
