import { useTranslation } from 'react-i18next';
import { currencyFractionDigits } from '@/utils/currency-display';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import type { BudgetView, BudgetWindow } from './data';
import { isSliding } from './reset';

export function BudgetTime({ value, timezone }: { value: string | null; timezone: string }) {
  const { i18n } = useTranslation();
  return (
    <time dateTime={value ?? undefined} title={timezone}>
      {value
        ? new Intl.DateTimeFormat(i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US', {
            timeZone: timezone,
            month: '2-digit',
            day: '2-digit',
            hour: '2-digit',
            minute: '2-digit',
            hourCycle: 'h23',
          }).format(new Date(value))
        : '—'}
    </time>
  );
}
export function BudgetSchedule({ window }: { window: BudgetWindow }) {
  const { t } = useTranslation();
  const sliding = isSliding(window);
  const deadline = sliding ? window.nextReleaseAt : window.windowEnd;
  return (
    <div className='text-muted-foreground space-y-1 text-xs'>
      <div>
        {window.recurring
          ? t('budgets.interval.' + window.period)
          : t(
              `budgets.mode.${window.period === 'total' ? 'total' : window.mode === 'rolling' ? window.period + 'Rolling' : window.period + 'Fixed'}`
            )}
      </div>
      {window.effectiveSchedule && (
        <div>
          {t('budgets.restarted')}: {window.effectiveSchedule}
        </div>
      )}
      {deadline && (
        <div>
          {t(sliding ? 'budgets.nextRelease' : 'budgets.nextRefresh')} <BudgetTime value={deadline} timezone={window.timezone} />
        </div>
      )}
    </div>
  );
}
function FixedCreditDetails({
  view,
  currency,
  currencyDisplayDecimals,
}: {
  view: BudgetView;
  currency: string;
  currencyDisplayDecimals?: number | null;
}) {
  const { t, i18n } = useTranslation();
  if (view.fixedAvailable == null || view.fixedReserved == null) return null;
  const money = (value: string) =>
    t('currencies.format', {
      val: Number(value),
      currency,
      locale: i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US',
      ...currencyFractionDigits(currencyDisplayDecimals, 2, 8),
    });
  return (
    <div className='bg-muted flex flex-wrap items-center justify-between gap-3 rounded-lg px-4 py-3 text-sm tabular-nums'>
      <div>
        <h4 className='font-semibold'>{t('budgets.fixed')}</h4>
        <p className='text-muted-foreground text-xs'>{t('budgets.fixedShared')}</p>
      </div>
      <div className='flex flex-wrap items-center gap-x-8 gap-y-2'>
        <span className='flex items-center gap-2'>
          {t('budgets.reserved')} <span>{money(view.fixedReserved)}</span>
        </span>
        <span className='flex items-center gap-2'>
          {t('budgets.availableBalance')} <strong className='text-base'>{money(view.fixedAvailable)}</strong>
        </span>
      </div>
    </div>
  );
}

export function BudgetTable({
  view,
  currency,
  onlyLimited = false,
  currencyDisplayDecimals,
}: {
  view: BudgetView;
  currency: string;
  onlyLimited?: boolean;
  currencyDisplayDecimals?: number | null;
}) {
  const { t, i18n } = useTranslation();
  const amount = (value: string) =>
    t('currencies.format', {
      val: Number(value),
      currency,
      locale: i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US',
      ...currencyFractionDigits(currencyDisplayDecimals, 6, 8),
    });
  const windows = view.windows.filter((w) => !onlyLimited || Number(w.limit) > 0);
  return (
    <div className='flex flex-col gap-3'>
      {windows.length > 0 && (
        <div className='overflow-x-auto'>
          <Table className='table-fixed text-center tabular-nums'>
            <TableHeader>
              <TableRow>
                {['period', 'usedLimit', 'reserved', 'available'].map((key) => (
                  <TableHead key={key} className='text-center'>
                    {t('budgets.' + key)}
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody>
              {windows.map((w) => (
                <TableRow key={w.period}>
                  <TableCell className='space-y-1 text-center'>
                    <div className='font-medium'>{t('budgets.periods.' + w.period)}</div>
                    <BudgetSchedule window={w} />
                  </TableCell>
                  <TableCell className='text-center break-words'>
                    {amount(w.settled)}
                    <div className='text-muted-foreground text-xs'>/ {Number(w.limit) > 0 ? amount(w.limit) : t('budgets.unlimited')}</div>
                    {w.temporaryUntil && (
                      <div className='text-muted-foreground text-xs'>
                        {t('kg.quick.temporary')} +{amount(w.temporaryAmount)} · {t('kg.quick.until')}{' '}
                        <BudgetTime value={w.temporaryUntil} timezone={w.timezone} />
                      </div>
                    )}
                  </TableCell>
                  <TableCell className='text-center break-words'>{amount(w.reserved)}</TableCell>
                  <TableCell className='text-center break-words'>{Number(w.limit) > 0 ? amount(w.available) : '—'}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}
      <FixedCreditDetails view={view} currency={currency} currencyDisplayDecimals={currencyDisplayDecimals} />
    </div>
  );
}
