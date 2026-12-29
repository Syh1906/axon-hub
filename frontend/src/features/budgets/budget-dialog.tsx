import { useEffect, useState } from 'react';
import { nanoid } from 'nanoid';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { classifyMutationOutcome, formatInlineError } from '@/lib/error-parser';
import { usePermissions } from '@/hooks/usePermissions';
import { useCurrencyDisplayDecimals } from '@/hooks/use-currency-display';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription, DialogFooter } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Switch } from '@/components/ui/switch';
import { useGeneralSettings } from '@/features/system/data/system';
import { BudgetResetDialog, useCanResetBudget } from './budget-reset';
import { BudgetSummary } from './budget-summary';
import { BudgetTable, BudgetTime } from './budget-table';
import { useBudget, useBudgetMutation, type BudgetRule, type BudgetTarget, type BudgetView } from './data';
import { extendBudgetExpiry } from './expiry';

const minuteText = (minute: number) => String(Math.floor(minute / 60)).padStart(2, '0') + ':' + String(minute % 60).padStart(2, '0');
function localDate(value: string | null) {
  if (!value) return '';
  const d = new Date(value);
  return new Date(d.getTime() - d.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
}
export function BudgetButton({ target, summary = false }: { target: BudgetTarget; summary?: boolean }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  return (
    <>
      <Button
        type='button'
        variant={summary ? 'ghost' : 'outline'}
        className={summary ? 'h-auto min-h-10 py-1.5' : undefined}
        size='sm'
        aria-label={t('budgets.title')}
        onClick={() => setOpen(true)}
      >
        {summary ? <BudgetSummary target={target} /> : t('budgets.title')}
      </Button>
      {open && <BudgetDialog target={target} onClose={() => setOpen(false)} />}
    </>
  );
}
export function BudgetDialog({
  target,
  onClose,
  initialView = 'settings',
}: {
  target: BudgetTarget;
  onClose: () => void;
  initialView?: 'settings' | 'usage' | 'reset';
}) {
  const { t } = useTranslation();
  const query = useBudget(target);
  const { apiKeyPermissions } = usePermissions();
  const canSave = target.kind === 'group' ? apiKeyPermissions.canWrite : target.canManage;
  const canReset = useCanResetBudget() && canSave;
  // 锁定当前表单版本与未决恢复会话，避免后台刷新 revision 变化在提交中或未知态卸载表单。
  const [reset, setReset] = useState(false);
  const [busy, setBusy] = useState(false);
  const [locked, setLocked] = useState(false);
  const [pinnedView, setPinnedView] = useState<BudgetView | null>(null);
  useEffect(() => {
    if (!query.data) return;
    if (!locked) {
      setPinnedView(query.data);
    }
  }, [query.data, locked]);
  const activeView = pinnedView ?? query.data;
  if (initialView === 'reset' && canReset && activeView) {
    return <BudgetResetDialog target={target} view={activeView} onClose={onClose} />;
  }
  return (
    <Dialog open onOpenChange={(open) => !open && !busy && onClose()}>
      <DialogContent className='flex max-h-[90vh] flex-col gap-0 overflow-hidden p-0 sm:max-w-[800px]' showCloseButton={!busy}>
        <DialogHeader className='shrink-0 border-b px-6 py-5'>
          <DialogTitle>{t('budgets.title')}</DialogTitle>
          <DialogDescription>{target.name}</DialogDescription>
        </DialogHeader>
        {query.isPending && (
          <p className='p-6' role='status'>
            {t('budgets.loading')}
          </p>
        )}
        {query.error && !activeView && (
          <div className='space-y-3 p-6' role='alert'>
            <p>{formatInlineError(query.error, 'common.errors.loadFailed')}</p>
            <Button onClick={() => query.refetch()}>{t('budgets.reload')}</Button>
          </div>
        )}
        {activeView && (
          <BudgetForm
            key={target.kind + ':' + target.ownerID + ':' + activeView.revision}
            target={target}
            view={activeView}
            canSave={canSave}
            canReset={canReset}
            onBusyChange={setBusy}
            onLockChange={setLocked}
            onReload={async () => {
              const result = await query.refetch();
              if (!result.isError && result.data) {
                setPinnedView(result.data);
                return { data: result.data };
              }
              return { error: result.error };
            }}
            onClose={onClose}
            onReset={() => setReset(true)}
            initialView={initialView}
          />
        )}
        {reset && canReset && query.data && (
          <BudgetResetDialog target={target} view={query.data} onClose={() => setReset(false)} />
        )}
      </DialogContent>
    </Dialog>
  );
}
type FrozenBudgetPayload = {
  rules: BudgetRule[];
  timezone: string;
  expiresAt: string | null;
  revision: number;
  operationID: string;
};

function BudgetForm({
  target,
  view,
  canSave,
  canReset,
  onBusyChange,
  onLockChange,
  onReload,
  onClose,
  onReset,
  initialView,
}: {
  target: BudgetTarget;
  view: BudgetView;
  canSave: boolean;
  canReset: boolean;
  onBusyChange: (busy: boolean) => void;
  onLockChange: (locked: boolean) => void;
  onReload: () => Promise<{ data?: BudgetView; error?: unknown }>;
  onClose: () => void;
  onReset: () => void;
  initialView: 'settings' | 'usage' | 'reset';
}) {
  const { t } = useTranslation();
  const [rules, setRules] = useState<BudgetRule[]>(() =>
    view.windows.map((w) => ({
      period: w.period,
      mode: w.pendingRule?.mode ?? w.mode,
      limit: w.limit,
      minute: w.pendingRule?.minute ?? w.minute,
    }))
  );
  const [enabled, setEnabled] = useState(() => view.windows.map((w) => Number(w.limit) > 0));
  const [timezone, setTimezone] = useState(view.timezone);
  const [expiry, setExpiry] = useState(localDate(view.expiresAt));
  const [details, setDetails] = useState(initialView === 'usage');
  const [operationID, setOperationID] = useState(() => nanoid());
  // Freeze submitted payload + operationID on uncertain outcomes so a subsequent
  // edit cannot silently replay the first committed operation as a false success.
  const [frozenPayload, setFrozenPayload] = useState<FrozenBudgetPayload | null>(null);
  const [reloading, setReloading] = useState(false);
  const [reloadError, setReloadError] = useState('');
  const [saveError, setSaveError] = useState<{ message: string; stale: boolean; uncertain: boolean; requestId?: string } | null>(null);
  const mutation = useBudgetMutation(target);
  const busy = mutation.isPending || reloading;
  const sessionLocked = busy || !!frozenPayload;
  useEffect(() => {
    onBusyChange(busy);
    return () => onBusyChange(false);
  }, [busy, onBusyChange]);
  useEffect(() => {
    onLockChange(sessionLocked);
    return () => onLockChange(false);
  }, [sessionLocked, onLockChange]);
  const writable = canSave && !frozenPayload && !busy;
  const patch = (index: number, change: Partial<BudgetRule>) =>
    setRules((values) => values.map((value, i) => (i === index ? { ...value, ...change } : value)));
  const { data: settings } = useGeneralSettings();
  const currency = settings?.currencyCode || 'USD';
  const currencyDisplayDecimals = useCurrencyDisplayDecimals();
  async function save() {
    let payload: FrozenBudgetPayload;
    if (frozenPayload) {
      payload = frozenPayload;
    } else {
      try {
        new Intl.DateTimeFormat('en', { timeZone: timezone });
      } catch {
        setSaveError({ message: t('common.errors.validationError'), stale: false, uncertain: false });
        return;
      }
      if (rules.some((r, i) => enabled[i] && (!/^\d+(\.\d{1,8})?$/.test(r.limit) || Number(r.limit) <= 0))) {
        setSaveError({ message: t('budgets.invalidAmount'), stale: false, uncertain: false });
        return;
      }
      payload = {
        rules: rules.map((r, i) => ({ ...r, limit: enabled[i] ? r.limit : '0' })),
        timezone,
        expiresAt: expiry ? new Date(expiry).toISOString() : null,
        revision: view.revision,
        operationID,
      };
    }
    setReloadError('');
    setSaveError(null);
    try {
      await mutation.mutateAsync(payload);
      setFrozenPayload(null);
      toast.success(t('budgets.saved'));
      onClose();
    } catch (error) {
      const outcome = classifyMutationOutcome(error);
      if (outcome.kind === 'auth') return;
      if (outcome.kind === 'local') {
        setFrozenPayload(null);
        setSaveError({ message: outcome.message, stale: false, uncertain: false });
        return;
      }
      if (outcome.kind === 'rejected') {
        setFrozenPayload(null);
        setOperationID(nanoid());
        if (outcome.code === 'CONFLICT') {
          setSaveError({ message: t('kg.error.stale'), stale: true, uncertain: false, requestId: outcome.requestId });
        } else if (outcome.code === 'NOT_FOUND') {
          setSaveError({
            message: t('apikeys.delete.errors.notFoundOrChanged'),
            stale: true,
            uncertain: false,
            requestId: outcome.requestId,
          });
        } else if (outcome.code === 'FORBIDDEN') {
          setSaveError({
            message:
              outcome.resource === 'api_key_personal_owner'
                ? t('kg.error.personalOwnerOnly')
                : outcome.resource === 'api_key_noauth'
                  ? t('kg.error.systemKeyProtected')
                  : t('common.errors.forbidden'),
            stale: false,
            uncertain: false,
            requestId: outcome.requestId,
          });
        } else {
          setSaveError({
            message: t('common.errors.validationError'),
            stale: false,
            uncertain: false,
            requestId: outcome.requestId,
          });
        }
        return;
      }
      // Outcome uncertain: freeze submitted payload and operationID until reconciled.
      setFrozenPayload(payload);
      setSaveError({
        message: t('budgets.saveUncertain'),
        stale: false,
        uncertain: true,
        requestId: outcome.kind === 'uncertain' ? outcome.requestId : undefined,
      });
    }
  }
  return (
    <>
      <div className='min-h-0 space-y-5 overflow-y-auto px-6 py-5'>
        <p className='bg-muted rounded-md p-3 text-sm'>{t(view.unlimited ? 'budgets.noLimitSettings' : target.kind === 'group' ? 'budgets.groupHelp' : 'budgets.keyHelp')}</p>
        {!view.accountingStartedAt && <p className='text-muted-foreground text-xs'>{t('budgets.firstActivation')}</p>}
        <div className='flex flex-wrap items-center justify-between gap-3'>
          <h3 className='font-semibold'>{t('budgets.amountLimits')}</h3>
          <span className='text-muted-foreground text-sm'>{currency}</span>
        </div>
        <div className='overflow-x-auto rounded-lg border'>
          <div className='min-w-[580px]'>
            <div className='bg-muted grid grid-cols-[64px_80px_minmax(140px,1fr)_minmax(210px,1.4fr)] items-center gap-3 px-3 py-2 text-center text-sm'>
              {['enabled', 'period', 'limit', 'refreshMode'].map((k) => (
                <span key={k}>{t('budgets.' + k)}</span>
              ))}
            </div>
            {rules.map((r, index) => (
              <div
                key={r.period}
                className='grid grid-cols-[64px_80px_minmax(140px,1fr)_minmax(210px,1.4fr)] items-center gap-3 border-t px-3 py-3 text-center text-sm'
              >
                <Switch
                  className='mx-auto'
                  checked={enabled[index]}
                  disabled={!writable || mutation.isPending}
                  aria-label={t('budgets.enablePeriod', { period: t('budgets.periods.' + r.period) })}
                  onCheckedChange={(value) => setEnabled((values) => values.map((old, i) => (i === index ? value : old)))}
                />
                <span className='font-medium'>{t('budgets.periods.' + r.period)}</span>
                <Input
                  className='text-center tabular-nums'
                  inputMode='decimal'
                  aria-label={t('budgets.limitPeriod', { period: t('budgets.periods.' + r.period) })}
                  value={r.limit}
                  disabled={!enabled[index] || !writable || mutation.isPending}
                  onChange={(e) => patch(index, { limit: e.target.value })}
                />
                <div className='space-y-1'>
                  {r.period === 'total' ? (
                    <span className='text-muted-foreground'>{t('budgets.mode.total')}</span>
                  ) : r.period === 'weekly' || r.period === 'monthly' ? (
                    <div
                      className='grid grid-cols-2 rounded-md border p-0.5'
                      role='group'
                      aria-label={t('budgets.periods.' + r.period) + ' ' + t('budgets.refreshMode')}
                    >
                      {(['fixed', 'rolling'] as const).map((mode) => (
                        <Button
                          key={mode}
                          variant={r.mode === mode ? 'default' : 'ghost'}
                          size='sm'
                          className='px-2'
                          aria-pressed={r.mode === mode}
                          disabled={!writable || mutation.isPending}
                          onClick={() => patch(index, { mode })}
                        >
                          {t('budgets.mode.' + r.period + (mode === 'fixed' ? 'Fixed' : 'Rolling'))}
                        </Button>
                      ))}
                    </div>
                  ) : (
                    <div className='flex items-center justify-center gap-2'>
                      <Select
                        value={r.mode}
                        disabled={!writable || mutation.isPending}
                        onValueChange={(value) => patch(index, { mode: value as BudgetRule['mode'] })}
                      >
                        <SelectTrigger className='justify-center gap-2'>
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {(['fixed', 'rolling'] as const).map((mode) => (
                            <SelectItem key={mode} value={mode}>
                              {t('budgets.mode.' + r.period + (mode === 'fixed' ? 'Fixed' : 'Rolling'))}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                      {r.period === 'daily' && r.mode === 'fixed' && (
                        <Input
                          type='time'
                          className='w-28 shrink-0 text-center'
                          aria-label={t('budgets.refreshTime')}
                          disabled={!writable}
                          value={minuteText(r.minute)}
                          onChange={(e) => {
                            const [h, m] = e.target.value.split(':').map(Number);
                            patch(index, { minute: h * 60 + m });
                          }}
                        />
                      )}
                    </div>
                  )}
                  {view.windows[index].recurring && (
                    <div className='text-muted-foreground text-xs'>
                      {t('budgets.interval.' + r.period)}
                      {!view.windows[index].pendingAt && r.mode === 'rolling' && (
                        <Button
                          variant='link'
                          size='sm'
                          disabled={!writable}
                          onClick={() => patch(index, { restoreCalendar: !r.restoreCalendar })}
                        >
                          {t(r.restoreCalendar ? 'budgets.restoreSlidingSelected' : 'budgets.restoreSliding')}
                        </Button>
                      )}
                    </div>
                  )}
                  {view.windows[index].effectiveSchedule && (
                    <div className='text-muted-foreground text-xs'>
                      {t('budgets.restarted')}: {view.windows[index].effectiveSchedule}
                      <Button variant='link' size='sm' disabled={!writable} onClick={() => patch(index, { restoreCalendar: true })}>
                        {t(r.restoreCalendar ? 'budgets.restoreSelected' : 'budgets.restoreCalendar')}
                      </Button>
                    </div>
                  )}
                  {view.windows[index].pendingAt && (
                    <p className='text-muted-foreground text-xs'>
                      {t('budgets.pending')} <BudgetTime value={view.windows[index].pendingAt} timezone={view.windows[index].timezone} />
                    </p>
                  )}
                </div>
              </div>
            ))}
          </div>
        </div>
        <p className='text-muted-foreground text-xs'>{t('budgets.windowHelp')}</p>
        <div className='grid gap-2'>
          <Label htmlFor='budget-timezone'>{t('budgets.timezone')}</Label>
          <Input id='budget-timezone' disabled={!writable} value={timezone} onChange={(e) => setTimezone(e.target.value)} />
        </div>
        <section className='space-y-3 border-t pt-4'>
          <h3 className='font-semibold'>{t('budgets.expiry')}</h3>
          <div className='flex flex-wrap items-center gap-3'>
            <Input
              className='w-auto'
              type='datetime-local'
              aria-label={t('budgets.expiry')}
              disabled={!writable}
              value={expiry}
              onChange={(e) => setExpiry(e.target.value)}
            />
            <span className='text-muted-foreground text-xs'>{Intl.DateTimeFormat().resolvedOptions().timeZone}</span>
            <label className='flex items-center gap-2 text-sm'>
              <Checkbox
                checked={!expiry}
                disabled={!writable}
                onCheckedChange={(value) => setExpiry(value ? '' : localDate(new Date(Date.now() + 30 * 86400000).toISOString()))}
              />
              {t('budgets.neverExpires')}
            </label>
          </div>
          <div className='flex flex-wrap gap-2'>
            {[7, 30, 90].map((days) => (
              <Button
                key={days}
                size='sm'
                variant='outline'
                disabled={!writable}
                onClick={() =>
                  setExpiry(
                    localDate(new Date(Math.max(Date.now(), expiry ? new Date(expiry).getTime() : 0) + days * 86400000).toISOString())
                  )
                }
              >
                {t('budgets.extendDays', { days })}
              </Button>
            ))}
            {[1, 3, 12].map((months) => (
              <Button
                key={'months-' + months}
                size='sm'
                variant='outline'
                disabled={!writable}
                onClick={() => setExpiry(localDate(extendBudgetExpiry(expiry, months).toISOString()))}
              >
                {t(months === 12 ? 'budgets.extendYear' : 'budgets.extendMonths', { months })}
              </Button>
            ))}
          </div>
        </section>
        <div className='flex items-center justify-between gap-3 border-t pt-4'>
          <Button variant='ghost' size='sm' aria-expanded={details} onClick={() => setDetails(!details)}>
            {t(details ? 'budgets.hideUsage' : 'budgets.showUsage')}
          </Button>
          <Button
            variant='outline'
            size='sm'
            disabled={!canReset || !!frozenPayload || busy || (!view.hasLimits && !view.accountingStartedAt)}
            onClick={onReset}
          >
            {t('budgets.reset')}
          </Button>
        </div>
        {saveError && (
          <div
            role='alert'
            className='bg-destructive/10 text-destructive border-destructive/30 flex flex-wrap items-center gap-2 rounded-md border px-3 py-2 text-sm'
          >
            <span className='min-w-0 flex-1 break-words'>
              {saveError.message}
              {saveError.requestId ? ` (${t('common.loadFailure.requestId', { id: saveError.requestId })})` : ''}
              {reloadError ? ` · ${reloadError}` : ''}
            </span>
            {(saveError.stale || saveError.uncertain) && (
              <Button
                variant='link'
                size='sm'
                type='button'
                disabled={busy}
                onClick={async () => {
                  setReloading(true);
                  setReloadError('');
                  try {
                    const res = await onReload();
                    if (res.data) {
                      setRules(
                        res.data.windows.map((w) => ({
                          period: w.period,
                          mode: w.pendingRule?.mode ?? w.mode,
                          limit: w.limit,
                          minute: w.pendingRule?.minute ?? w.minute,
                        }))
                      );
                      setEnabled(res.data.windows.map((w) => Number(w.limit) > 0));
                      setTimezone(res.data.timezone);
                      setExpiry(localDate(res.data.expiresAt));
                      setFrozenPayload(null);
                      setSaveError(null);
                      setOperationID(nanoid());
                    } else if (res.error) {
                      setReloadError(formatInlineError(res.error, 'common.errors.loadFailed'));
                    }
                  } finally {
                    setReloading(false);
                  }
                }}
              >
                {t('budgets.reload')}
              </Button>
            )}
          </div>
        )}
        {details && (
          <>
            <BudgetTable view={view} currency={currency} currencyDisplayDecimals={currencyDisplayDecimals} />
            <p className='text-muted-foreground text-xs'>{t('budgets.reservedHelp')}</p>
          </>
        )}
      </div>
      <DialogFooter className='shrink-0 items-center border-t px-6 py-4'>
        <span className='text-muted-foreground mr-auto text-xs'>{t('budgets.saveHelp')}</span>
        <Button variant='outline' onClick={onClose} disabled={busy}>
          {t('common.buttons.cancel')}
        </Button>
        {canSave && (
          <Button onClick={save} disabled={busy || !!saveError?.stale}>
            {t(frozenPayload ? 'budgets.retrySave' : 'common.buttons.save')}
          </Button>
        )}
      </DialogFooter>
    </>
  );
}
