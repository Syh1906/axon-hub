import { useEffect, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { ChevronDown, ChevronUp } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { currencyFractionDigits } from '@/utils/currency-display';
import { Button } from '@/components/ui/button';
import { BudgetTable, BudgetTime } from '@/features/budgets/budget-table';
import { hasBudgetLimits, type BudgetView, type BudgetWindow } from '@/features/budgets/data';
import { budgetGrantRefresh } from '@/features/budgets/grant-refresh';
import { fetchBudgets, SelfUsageError, type SelfUsageMeta } from '../api';
import { PageError } from './page-error';

function remainingFraction(w: BudgetWindow) {
  return Number(w.available) / (Number(w.limit) + Number(w.temporaryAmount));
}

export function SelfUsageBudgets({
  keyValue,
  meta,
  onUnauthorized,
}: {
  keyValue: string;
  meta: SelfUsageMeta;
  onUnauthorized: () => void;
}) {
  const { t, i18n } = useTranslation();
  const [expanded, setExpanded] = useState(false);
  const query = useQuery<BudgetView[]>({
    queryKey: ['selfUsage', 'budgets', meta.groupName],
    queryFn: ({ signal }) => fetchBudgets(keyValue, signal),
    staleTime: 0,
    gcTime: 0,
    refetchInterval: ({ state }) => {
      const expiry = state.data && state.status === 'success' && budgetGrantRefresh(state.data, state.dataUpdatedAt);
      return Math.min(30_000, expiry || 30_000);
    },
  });
  useEffect(() => {
    if (query.error instanceof SelfUsageError && query.error.status === 401) onUnauthorized();
  }, [query.error, onUnauthorized]);
  if (query.error)
    return (
      <PageError
        error={query.error}
        retry={() => {
          void query.refetch();
        }}
      />
    );
  const views = query.data?.filter(hasBudgetLimits) ?? [];
  if (!views.length) return null;
  const unlimited = views.some((v) => v.unlimited);
  const group = views.find((v) => v.ownerKind === 'group');
  const hasCredit = group?.fixedAvailable != null;
  const details = views.filter((v) => !v.unlimited);
  return (
    <section className='bg-card rounded-lg border p-4' aria-label={t('budgets.title')}>
      <div className='flex flex-wrap items-center justify-between gap-3'>
        <div className='space-y-1'>
          <h2 className='font-semibold'>{t('budgets.title')}</h2>
          <p className='text-muted-foreground text-xs'>{t(unlimited ? 'budgets.noLimitHelp' : 'budgets.statsIndependent')}</p>
        </div>
        <div className='flex flex-wrap items-center gap-x-6 gap-y-2 text-sm'>
          {(unlimited || hasCredit) && <span>{t(unlimited ? 'budgets.keyUnlimited' : 'budgets.keyInherits')}</span>}
          {views.map((view) => {
            const tightest =
              !view.unlimited &&
              view.windows.filter((w) => Number(w.limit) > 0).sort((a, b) => remainingFraction(a) - remainingFraction(b))[0];
            if (!tightest && !view.expiresAt) return null;
            return (
              <div key={view.ownerKind} className='space-y-1'>
                {tightest && (
                  <div className='font-medium'>
                    {t(view.ownerKind === 'group' ? 'budgets.groupBudget' : 'budgets.keyBudget')} ·{' '}
                    {t('budgets.periods.' + tightest.period)}{' '}
                    {t('budgets.remainingPercent', { percent: Math.floor(remainingFraction(tightest) * 100) })}
                  </div>
                )}
                {view.expiresAt && (
                  <div className={view.expired ? 'text-destructive text-xs' : 'text-muted-foreground text-xs'}>
                    {t(view.expired ? 'budgets.expired' : 'budgets.expiresAt')}{' '}
                    <BudgetTime value={view.expiresAt} timezone={view.timezone} />
                  </div>
                )}
              </div>
            );
          })}
          {group?.fixedAvailable != null && (
            <span className='flex items-center gap-2'>
              {t('budgets.groupFixed')}
              <strong className='text-primary text-lg tabular-nums'>
                {t('currencies.format', {
                  val: Number(group.fixedAvailable),
                  currency: meta.currencyCode,
                  locale: i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US',
                  ...currencyFractionDigits(meta.currencyDisplayDecimals, 2, 8),
                })}
              </strong>
            </span>
          )}
        </div>
        {details.length > 0 && (
          <Button
            size='sm'
            variant='ghost'
            aria-expanded={expanded}
            aria-controls='self-budget-details'
            onClick={() => setExpanded(!expanded)}
          >
            {t(expanded ? 'budgets.collapse' : 'budgets.expand')}
            {expanded ? <ChevronUp className='size-4' /> : <ChevronDown className='size-4' />}
          </Button>
        )}
      </div>
      {expanded && details.length > 0 && (
        <div id='self-budget-details' className='mt-4 space-y-3 border-t pt-4'>
          <div className={details.length === 2 ? 'grid gap-4 xl:grid-cols-2' : 'grid gap-4'}>
            {details.map((view) => (
              <div key={view.ownerKind} className='rounded-lg border p-3'>
                <h3 className='mb-2 font-medium'>
                  {t(view.ownerKind === 'group' ? 'budgets.groupBudget' : 'budgets.keyBudget')}
                  {view.ownerKind === 'group' && meta.groupName ? ' · ' + meta.groupName : ''}
                </h3>
                <BudgetTable view={view} currency={meta.currencyCode} currencyDisplayDecimals={meta.currencyDisplayDecimals} onlyLimited />
                {view.fixedAvailable != null && !unlimited && (
                  <p className='text-muted-foreground mt-3 text-xs'>{t('budgets.fixedPriority')}</p>
                )}
              </div>
            ))}
          </div>
          <p className='text-muted-foreground text-xs'>{t('budgets.reservedHelp')}</p>
        </div>
      )}
    </section>
  );
}
