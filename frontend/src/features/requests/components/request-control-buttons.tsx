import { useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { graphqlRequest } from '@/gql/graphql';
import { Square, Unlink2 } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { extractNumberID } from '@/lib/utils';
import { Button } from '@/components/ui/button';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { ConfirmDialog } from '@/components/confirm-dialog';
import type { Request } from '../data/schema';

type Action = 'interrupt' | 'terminate';
type Target = { action: Action; requestID: string; projectID: string; sessionID: string; version: string };

const mutations = {
  interrupt: 'mutation InterruptRequest($id: ID!) { applied: interruptRequest(requestID: $id) }',
  terminate:
    'mutation TerminateRequestSession($id: ID!, $version: String!) { applied: terminateRequestSession(requestID: $id, bindingVersion: $version) }',
};

function ControlDialog({ target, close }: { target: Target; close: () => void }) {
  const { t } = useTranslation();
  const client = useQueryClient();
  const { action, requestID, projectID, sessionID, version } = target;
  const mutation = useMutation({
    mutationFn: () =>
      graphqlRequest<{ applied: boolean }>(mutations[action], action === 'interrupt' ? { id: requestID } : { id: requestID, version }, {
        'X-Project-ID': projectID,
      }),
    onSuccess: ({ applied }) => {
      if (applied) toast.success(t(`requests.control.${action}.done`));
      else toast.info(t(`requests.control.${action}.unavailable`));
      close();
    },
    onError: () => toast.error(t(`requests.control.${action}.failed`)),
    onSettled: () => {
      for (const key of ['requests', 'request-continuations', 'request', 'request-executions', 'request-log-status-counts']) {
        void client.invalidateQueries({ queryKey: [key] });
      }
    },
  });

  return (
    <ConfirmDialog
      open
      destructive
      isLoading={mutation.isPending}
      onOpenChange={(open) => {
        if (!open && !mutation.isPending) close();
      }}
      title={t(`requests.control.${action}.title`, { id: extractNumberID(requestID) })}
      desc={
        <>
          {action === 'terminate' && (
            <p className='mb-2 break-all'>
              {t('requests.session.id')} <code>{sessionID}</code>
            </p>
          )}
          {t(`requests.control.${action}.description`)}
        </>
      }
      cancelBtnText={t('common.buttons.cancel')}
      confirmText={t(`requests.control.${action}.label`)}
      handleConfirm={() => mutation.mutate()}
    />
  );
}

export function RequestControlButtons({ request, compact = false }: { request?: Request | null; compact?: boolean }) {
  const { t } = useTranslation();
  const [target, setTarget] = useState<Target | null>(null);
  const controls = request?.controls;
  const button = (action: Action) => {
    if (!request?.projectID || !controls) return null;
    const { projectID, id: requestID } = request;
    const label = t(`requests.control.${action}.label`);
    const Icon = action === 'interrupt' ? Square : Unlink2;
    const trigger = (
      <Button
        type='button'
        aria-label={label}
        variant={compact ? 'ghost' : 'outline'}
        size={compact ? 'icon-sm' : 'sm'}
        className={compact ? 'size-8 shrink-0' : 'h-7 shrink-0 gap-1 text-xs'}
        onClick={() => setTarget({ action, projectID, requestID, sessionID: controls.sessionID, version: controls.bindingVersion })}
      >
        <Icon className='size-3.5' />
        {!compact && label}
      </Button>
    );
    return compact ? (
      <Tooltip>
        <TooltipTrigger asChild>{trigger}</TooltipTrigger>
        <TooltipContent>{label}</TooltipContent>
      </Tooltip>
    ) : (
      trigger
    );
  };
  return (
    <>
      {controls?.canInterrupt && button('interrupt')}
      {controls?.sessionID && button('terminate')}
      {target && <ControlDialog target={target} close={() => setTarget(null)} />}
    </>
  );
}
