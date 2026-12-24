import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Button } from '@/components/ui/button';
import { openGroupBridge } from '../data/group-bridge';
import type { PluginUIAction } from '../data/plugin-ui';
import { pluginSessionId, resolvePluginTitle } from '../plugin-ui';
import { PluginFrame } from './plugin-frame';

export type GroupSelection = {
  action: PluginUIAction;
  ids: number[];
  batch: boolean;
};

export function GroupActionDialog({ selection, project, onClose, onSaved }: {
  selection: GroupSelection;
  project: string;
  onClose: () => void;
  onSaved: (ids: number[]) => void;
}) {
  const { t, i18n } = useTranslation();
  const client = useQueryClient();
  const [instance] = useState(pluginSessionId);
  const { action, ids } = selection;
  const title = resolvePluginTitle(action.title, i18n.language, action.key);
  const bridge = useQuery({
    queryKey: ['plugin-group-dialog', instance],
    queryFn: ({ signal }) => openGroupBridge(project, action, ids, signal, (completed) => {
      if (selection.batch) onSaved(completed);
      void client.invalidateQueries({ queryKey: ['consumption', 'ranked', 'leaderboard'], predicate: q => q.meta?.groupReport === true });
      void client.invalidateQueries({ queryKey: ['managedGroupUsage'], predicate: q => q.meta?.groupReport === true });
    }),
    gcTime: 0,
    staleTime: Infinity,
    retry: false,
  });
  return (
    <Dialog open onOpenChange={open => { if (!open) onClose(); }}>
      <DialogContent className='flex h-[min(80dvh,600px)] flex-col overflow-hidden sm:max-w-3xl' aria-describedby={undefined}>
        <DialogHeader className='shrink-0 pr-6'><DialogTitle>{title}</DialogTitle></DialogHeader>
        {bridge.isPending && <p role='status'>{t('kg.loading')}</p>}
        {bridge.isError && <div role='alert'>
          <p>{t('plugins.groups.loadFailed')}</p>
          <Button variant='outline' onClick={() => void bridge.refetch()}>{t('kg.reload')}</Button>
        </div>}
        {bridge.data && (
          <div className='flex min-h-0 flex-1 flex-col'>
            <PluginFrame pluginId={action.pluginID} actionKey={action.key} entry={action.effect.entry}
              title={title} groupBridge={bridge.data} onNavigate={onClose} />
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}
