import { createContext, useContext, type ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { currencyFractionDigits } from '@/utils/currency-display';
import { useCurrencyDisplayDecimals } from '@/hooks/use-currency-display';
import { useGeneralSettings } from '@/features/system/data/system';
import { BudgetTime } from './budget-table';
import { useBudget, useBudgetSummaries, type BudgetTarget } from './data';

const BudgetSummariesContext = createContext<ReturnType<typeof useBudgetSummaries> | null>(null);

export function BudgetSummariesProvider({ ownerIDs, children }: { ownerIDs: number[]; children: ReactNode }) {
  const summaries = useBudgetSummaries(ownerIDs, true);
  return <BudgetSummariesContext.Provider value={summaries}>{children}</BudgetSummariesContext.Provider>;
}

export function BudgetSummary({ target }: { target: BudgetTarget }) {
  const { t, i18n } = useTranslation();
  const currencyDisplayDecimals = useCurrencyDisplayDecimals();
  const summaries = useContext(BudgetSummariesContext);
  const groupID = target.kind === 'key' ? target.groupID : undefined;
  const own = useBudget(target, !summaries);
  const group = useBudget({ kind: 'group', ownerID: groupID ?? 0, name: '' }, !summaries && !!groupID);
  const { data: settings } = useGeneralSettings();
  if (summaries ? summaries.isPending : own.isPending || (groupID && group.isPending)) return <span>{t('budgets.loading')}</span>;
  if (summaries ? summaries.error : own.error || group.error) return <span className='text-destructive'>{t('budgets.reload')}</span>;
  const views = summaries
    ? (summaries.data ?? []).filter(
        (view) =>
          (view.ownerKind === target.kind && view.ownerID === target.ownerID) ||
          (groupID !== undefined && view.ownerKind === 'group' && view.ownerID === groupID)
      )
    : [own.data, group.data].filter((v) => v !== undefined);
  const expired = views.find((v) => v.expired);
  const unlimited = views.some((v) => v.unlimited);
  const limited = views.filter((v) => v.spendable != null).sort((a, b) => Number(a.spendable) - Number(b.spendable));
  const nearest = views.filter((v) => v.expiresAt).sort((a, b) => Date.parse(a.expiresAt!) - Date.parse(b.expiresAt!))[0];
  const first = unlimited ? undefined : limited[0];
  let label = t('budgets.notConfigured');
  if (expired) label = (expired.ownerKind === 'group' ? t('budgets.groupBudget') + ' · ' : '') + t('budgets.expired');
  else if (unlimited) label = t('budgets.noLimit');
  else if (first) {
    const period =
      first.fixedAvailable == null ? first.windows.find((w) => Number(w.limit) > 0 && w.available === first.spendable)?.period : null;
    const prefix =
      [first.ownerKind === 'group' && t('budgets.groupBudget'), period && t('budgets.periods.' + period)].filter(Boolean).join(' · ') + ' ';
    label =
      prefix +
      (Number(first.spendable) <= 0
        ? t('budgets.exhausted')
        : t('budgets.available') +
          ' ' +
          t('currencies.format', {
            val: Number(first.spendable),
            currency: settings?.currencyCode || 'USD',
            locale: i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US',
            ...currencyFractionDigits(currencyDisplayDecimals, 6, 8),
          }));
  }
  return (
    <span className='block max-w-56 text-center'>
      <span className={expired || (first && Number(first.spendable) <= 0) ? 'text-destructive block truncate' : 'block truncate'}>
        {label} ›
      </span>
      <span className='text-muted-foreground block text-xs'>
        {nearest ? (
          <>
            <BudgetTime value={nearest.expiresAt} timezone={nearest.timezone} /> {t('budgets.expiresAt')}
          </>
        ) : (
          t('budgets.neverExpires')
        )}
      </span>
    </span>
  );
}
