import { useEffect, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { ArrowLeft } from 'lucide-react';
import { nanoid } from 'nanoid';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { classifyMutationOutcome, formatInlineError, notifyGraphQLError } from '@/lib/error-parser';
import { useSelectedProjectId } from '@/stores/projectStore';
import { cn } from '@/lib/utils';
import { currencyFractionDigits } from '@/utils/currency-display';
import { useCurrencyDisplayDecimals } from '@/hooks/use-currency-display';
import { usePermissions } from '@/hooks/usePermissions';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription } from '@/components/ui/dialog';
import { RadioGroup, RadioGroupItem } from '@/components/ui/radio-group';
import { useGeneralSettings } from '@/features/system/data/system';
import { BudgetTime } from './budget-table';
import {
  useBudget,
  useBudgetMutation,
  useBudgetResetPreview,
  type BudgetPeriod,
  type BudgetTarget,
  type BudgetView,
  type BudgetWindow,
  type ResetChoice,
} from './data';
import { alternativeAction, defaultReset, isSliding, resetInput, resetWindows } from './reset';

type ResetProps = {
  target: BudgetTarget;
  view: BudgetView;
  onClose: () => void;
};

export function useCanResetBudget() {
  const { apiKeyPermissions, hasProjectScope } = usePermissions();
  return apiKeyPermissions.canWrite && hasProjectScope('write_users') && hasProjectScope('write_roles');
}

export function BudgetResetDialog(props: ResetProps) {
  const { t } = useTranslation();
  const [busy, setBusy] = useState(false);
  return (
    <Dialog open onOpenChange={(open) => !open && !busy && props.onClose()}>
      <DialogContent className='flex max-h-[90dvh] flex-col overflow-hidden sm:max-w-xl' showCloseButton={!busy}>
        <DialogHeader>
          <DialogTitle>{t('budgets.reset')}</DialogTitle>
          <DialogDescription>
            {props.target.name} · {t('budgets.resetHelp')}
          </DialogDescription>
        </DialogHeader>
        <BudgetResetPanel {...props} onLock={setBusy} />
      </DialogContent>
    </Dialog>
  );
}

type PanelProps = ResetProps & {
  onLock: (busy: boolean) => void;
  single?: { period: BudgetPeriod; titleID: string; back: () => void };
};

export function BudgetResetPanel({ target, view, onClose, onLock, single }: PanelProps) {
  const { t } = useTranslation();
  const cache = useQueryClient();
  const project = useSelectedProjectId();
  const { user } = usePermissions();
  // 从密钥菜单直达重置时，外层弹窗刚读取过同一份详情。
  const detail = useBudget(target, true, undefined, single ? 0 : 1_000);
  const [snapshot, setSnapshot] = useState<BudgetView>();
  const [operationID, setOperationID] = useState(() => nanoid());
  const [choices, setChoices] = useState<Partial<Record<BudgetPeriod, ResetChoice>>>({});
  const [reloading, setReloading] = useState(false);
  const [reloadError, setReloadError] = useState('');
  const mutation = useBudgetMutation(target, true);
  const busy = mutation.isPending || reloading;
  const current = snapshot ?? view;
  const windows = resetWindows(current, single?.period);
  const input = resetInput(current, choices, operationID);
  const preview = useBudgetResetPreview(target, input, !!snapshot && !busy && !mutation.error);
  const readError = !mutation.error ? (preview.error ?? (!snapshot ? detail.error : null)) : null;
  const error = mutation.error ?? readError;
  const mutationOutcome = mutation.error ? classifyMutationOutcome(mutation.error) : null;
  const silentAuthError = mutationOutcome?.kind === 'auth';
  const stale = mutationOutcome?.kind === 'rejected' && mutationOutcome.code === 'CONFLICT';
  const notFound = mutationOutcome?.kind === 'rejected' && mutationOutcome.code === 'NOT_FOUND';
  const rejected = mutationOutcome?.kind === 'rejected' && mutationOutcome.code !== 'CONFLICT';
  const retry =
    mutation.error && !stale && !rejected && !silentAuthError && mutationOutcome?.kind !== 'local'
      ? mutation.variables
      : undefined;
  const visibleError = silentAuthError ? null : error;
  const errorText = mutation.error
    ? silentAuthError
      ? ''
      : mutationOutcome?.kind === 'local'
        ? mutationOutcome.message
        : stale
          ? t('budgets.staleReset')
          : notFound
            ? t('apikeys.delete.errors.notFoundOrChanged')
            : mutationOutcome?.kind === 'rejected'
              ? mutationOutcome.code === 'FORBIDDEN'
                ? mutationOutcome.resource === 'api_key_personal_owner'
                  ? t('kg.error.personalOwnerOnly')
                  : mutationOutcome.resource === 'api_key_noauth'
                    ? t('kg.error.systemKeyProtected')
                    : t('common.errors.forbidden')
                : t('common.errors.validationError')
              : mutationOutcome?.kind === 'uncertain'
                ? t('budgets.resetUncertain')
                : t('common.errors.internalServerError')
    : readError
      ? formatInlineError(readError, 'common.errors.loadFailed')
      : '';
  const errorRequestId =
    mutation.error && mutationOutcome && 'requestId' in mutationOutcome && mutationOutcome.requestId
      ? mutationOutcome.requestId
      : undefined;

  const period = single?.period;
  useEffect(() => {
    if (snapshot || !detail.data || detail.isFetching || detail.error) return;
    setSnapshot(detail.data);
    const selected = detail.data.windows.find((w) => w.period === period);
    if (selected && Number(selected.limit) > 0) setChoices({ [selected.period]: defaultReset(selected) });
  }, [snapshot, detail.data, detail.isFetching, detail.error, period]);
  useEffect(() => {
    onLock(busy);
  }, [busy, onLock]);

  async function reload() {
    if (reloading || mutation.isPending) return;
    setReloading(true);
    setReloadError('');
    try {
      // Preserve the pending operationID and retry payload until fresh state is
      // actually fetched; if refetch fails, the user can still retry safely.
      const res = await detail.refetch();
      if (!res.isError && res.data) {
        mutation.reset();
        setSnapshot(res.data);
        const selected = res.data.windows.find((w) => w.period === period);
        setChoices(selected && Number(selected.limit) > 0 ? { [selected.period]: defaultReset(selected) } : {});
        setOperationID(nanoid());
      } else if (res.isError) {
        setReloadError(formatInlineError(res.error, 'common.errors.loadFailed'));
      }
    } finally {
      setReloading(false);
    }
  }
  async function refreshLists() {
    const scope = [user?.id, project];
    await Promise.all([
      cache.invalidateQueries({ queryKey: ['keyBudgets', ...scope] }, { throwOnError: true }),
      cache.invalidateQueries({ queryKey: ['managedKeyGroups', ...scope] }, { throwOnError: true }),
    ]);
  }
  async function confirm() {
    setReloadError('');
    try {
      await mutation.mutateAsync(retry ?? input);
    } catch {
      // 结果未确认时保留原请求，重试沿用同一个操作编号。
      return;
    }
    onClose();
    toast.success(t('budgets.resetDone'));
    try {
      await refreshLists();
    } catch {
      toast.error(t('kg.quick.readFailed'), {
        action: {
          label: t('budgets.reload'),
          onClick: () => void refreshLists().catch((e: unknown) => notifyGraphQLError(e, { fallbackKey: 'kg.quick.readFailed' })),
        },
      });
    }
  }
  const allSelected = input.periods.length === windows.length;
  const unavailable = !windows.length;
  const canConfirm = !!snapshot && input.periods.length > 0 && !!preview.data && !preview.isFetching && !error;
  return (
    <div className='motion-safe:animate-in motion-safe:fade-in flex min-h-0 flex-col gap-2 text-sm duration-150'>
      {single && (
        <div className='flex items-center gap-2'>
          <Button
            variant='ghost'
            size='icon-sm'
            type='button'
            autoFocus
            disabled={busy}
            aria-label={t('budgets.back')}
            onClick={single.back}
          >
            <ArrowLeft />
          </Button>
          <h3 id={single.titleID} className='shrink-0 text-base font-semibold'>
            {single.period === 'total'
              ? t('budgets.resetTotal')
              : t('budgets.resetPeriod', { period: t('budgets.periods.' + single.period) })}
          </h3>
          <span className='text-muted-foreground ml-auto truncate text-xs' title={target.name}>
            {t('budgets.owner.' + target.kind)} · {target.name}
          </span>
        </div>
      )}
      <div className={cn('flex min-h-0 flex-col overflow-y-auto', single ? 'gap-2' : 'gap-3')}>
        {unavailable ? (
          <p>{t('budgets.notConfigured')}</p>
        ) : (
          <>
            {!single && (
              <label className='flex items-center gap-2'>
                <Checkbox
                  checked={allSelected || (input.periods.length ? 'indeterminate' : false)}
                  disabled={busy || !snapshot || !!mutation.error}
                  onCheckedChange={(checked) =>
                    setChoices(checked ? Object.fromEntries(windows.map((w) => [w.period, choices[w.period] ?? defaultReset(w)])) : {})
                  }
                />
                {t('budgets.allPeriods')}
              </label>
            )}
            {windows.map((w) => {
              const choice = choices[w.period];
              const before = preview.data?.beforeReset.find((previous) => previous.period === w.period);
              const disabled = busy || !snapshot || !!mutation.error;
              return (
                <section key={w.period} className={cn('flex flex-col gap-2', !single && 'rounded-lg border p-3')}>
                  {!single && (
                    <label className='flex cursor-pointer items-center gap-2'>
                      <Checkbox
                        checked={!!choice}
                        disabled={disabled}
                        onCheckedChange={(checked) => setChoices({ ...choices, [w.period]: checked ? defaultReset(w) : undefined })}
                      />
                      <span className='font-medium'>{t('budgets.periods.' + w.period)}</span>
                      {Number(w.limit) === 0 && <span className='text-muted-foreground text-xs'>{t('budgets.unlimited')}</span>}
                    </label>
                  )}
                  {(choice || single) && (
                    <ResetOptions
                      window={before ? { ...w, ...before } : w}
                      choice={choice ?? defaultReset(w)}
                      disabled={disabled}
                      now={preview.data?.serverTime ?? current.serverTime}
                      after={preview.data?.windows.find((next) => next.period === w.period)}
                      onChange={(next) => setChoices({ ...choices, [w.period]: next })}
                    />
                  )}
                </section>
              );
            })}
          </>
        )}
        {(!single || !windows[0]?.temporaryUntil) && <p className='text-muted-foreground text-xs'>{t('budgets.impact.' + target.kind)}</p>}
      </div>
      {visibleError && errorText && (
        <div role='alert' className='text-destructive flex shrink-0 items-center gap-2 text-sm'>
          <span className='max-h-20 min-w-0 overflow-y-auto break-words'>
            {errorText}
            {errorRequestId ? ` (${t('common.loadFailure.requestId', { id: errorRequestId })})` : ''}
            {reloadError ? ` · ${reloadError}` : ''}
          </span>
          <Button className='ml-auto' variant='link' size='sm' type='button' disabled={busy} onClick={reload}>
            {t('budgets.reload')}
          </Button>
        </div>
      )}
      <div className='flex shrink-0 items-center justify-end gap-2'>
        <Button variant='outline' type='button' disabled={busy} onClick={onClose}>
          {t('common.buttons.cancel')}
        </Button>
        <Button type='button' disabled={busy || (!retry && !canConfirm)} onClick={confirm}>
          {t(
            busy
              ? 'kg.working'
              : retry
                ? 'budgets.retryReset'
                : preview.isFetching && !preview.data
                  ? 'budgets.loadingPreview'
                  : 'budgets.confirmReset'
          )}
        </Button>
      </div>
    </div>
  );
}

function ResetOptions({
  window: w,
  after,
  choice,
  disabled,
  now,
  onChange,
}: {
  window: BudgetWindow;
  after?: BudgetWindow;
  choice: ResetChoice;
  disabled: boolean;
  now: string;
  onChange: (next: ResetChoice) => void;
}) {
  const { t, i18n } = useTranslation();
  const { data: settings } = useGeneralSettings();
  const decimals = useCurrencyDisplayDecimals();
  const money = (value: string) =>
    t('currencies.format', {
      val: Number(value),
      currency: settings?.currencyCode || 'USD',
      locale: i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US',
      ...currencyFractionDigits(decimals, 2, 8),
    });
  const alternative = alternativeAction(w);
  function time(at: string | null) {
    return <BudgetTime value={at} timezone={w.timezone} />;
  }
  function deadline(at: string | null) {
    if (!at) return null;
    const minutes = Math.ceil((Date.parse(at) - Date.parse(now)) / 60000);
    return (
      <>
        {time(at)} {t('budgets.refresh')}
        {minutes > 0 &&
          minutes <= 2880 &&
          (minutes >= 60 ? t('budgets.inHours', { hours: Number((minutes / 60).toFixed(1)) }) : t('budgets.inMinutes', { minutes }))}
      </>
    );
  }
  const changed = choice.action !== 'clear' ? after : undefined;
  const otherEnd = changed?.windowEnd ?? (alternative === 'skip' ? w.followingEnd : null);
  const originalTime = isSliding(w) ? (
    t('budgets.sliding.' + w.period)
  ) : w.windowEnd ? (
    <>
      {t('budgets.unchanged')}
      {deadline(w.windowEnd)}
    </>
  ) : (
    t('budgets.waitForCharge')
  );
  const amounts: ('settled' | 'available')[] = Number(w.limit) > 0 ? ['settled', 'available'] : ['settled'];
  return (
    <>
      <div aria-live='polite' className='bg-muted flex flex-col gap-1 rounded-lg px-3 py-2 tabular-nums'>
        {amounts.map((key) => (
          <div key={key} className='flex flex-wrap items-baseline justify-between gap-x-2'>
            <span>{t(key === 'available' ? 'budgets.availableAmount' : 'budgets.settled')}</span>
            <span className='ml-auto break-all'>
              {money(w[key])} → <strong>{after ? money(after[key]) : '…'}</strong>
            </span>
          </div>
        ))}
        {Number(w.reserved) > 0 && <p className='text-muted-foreground text-xs'>{t('budgets.hold', { amount: money(w.reserved) })}</p>}
      </div>
      {alternative && (
        <RadioGroup
          value={choice.action}
          disabled={disabled}
          aria-label={t('budgets.periods.' + w.period)}
          onValueChange={(value) => onChange({ ...choice, action: value === 'clear' ? 'clear' : alternative })}
          className='gap-1.5'
        >
          {(['clear', alternative] as const).map((action) => (
            <label
              key={action}
              className={cn(
                'flex cursor-pointer items-center gap-3 rounded-lg border px-3 py-2 transition-colors',
                choice.action === action ? 'border-primary/70 bg-primary/5' : 'hover:bg-muted/50'
              )}
            >
              <RadioGroupItem value={action} />
              <span className='flex min-w-0 flex-col gap-0.5'>
                <span className='font-medium'>{t('budgets.action.' + action)}</span>
                <span className='text-muted-foreground text-xs leading-normal tabular-nums'>
                  {action === 'clear' ? (
                    originalTime
                  ) : action === 'skip' ? (
                    <>
                      {otherEnd && (
                        <>
                          {deadline(otherEnd)}
                          <br />
                        </>
                      )}
                      {t(w.pendingAt ? 'budgets.skipToPending' : 'budgets.keepCalendar')}
                    </>
                  ) : (
                    <>
                      {w.mode === 'fixed'
                        ? t('budgets.restartFive')
                        : t('budgets.fromNow', { schedule: t('budgets.interval.' + w.period) })}
                      {otherEnd && (
                        <span className='grid grid-cols-[max-content_1fr] gap-x-3'>
                          <span>{t('budgets.nextRefresh')}</span>
                          {time(otherEnd)}
                          {changed?.followingEnd && (
                            <>
                              <span>{t('budgets.following')}</span>
                              {time(changed.followingEnd)}
                            </>
                          )}
                        </span>
                      )}
                    </>
                  )}
                </span>
              </span>
            </label>
          ))}
        </RadioGroup>
      )}
      {w.temporaryUntil && (
        <label className='flex cursor-pointer items-start gap-2 pt-1'>
          <Checkbox
            disabled={disabled}
            checked={choice.keepTemporary}
            onCheckedChange={(value) => onChange({ ...choice, keepTemporary: value === true })}
          />
          <span className='flex flex-col gap-1'>
            {t('budgets.keepTemporary', { amount: money(w.temporaryAmount) })}
            <span className='text-muted-foreground text-xs'>
              {choice.keepTemporary ? (
                <>
                  {t('budgets.grantUntil')} {time(w.temporaryUntil)}
                </>
              ) : (
                t('budgets.clearTemporary')
              )}
            </span>
          </span>
        </label>
      )}
      {after?.pendingAt && (
        <p className='text-muted-foreground text-xs'>
          {t('budgets.pending')} {time(after.pendingAt)}
        </p>
      )}
    </>
  );
}
