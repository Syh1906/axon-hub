import { useTranslation } from 'react-i18next';
import { cn } from '@/lib/utils';
import { currencyFractionDigits } from '@/utils/currency-display';
import { Badge } from '@/components/ui/badge';
import { resolvePluginTitle } from '../plugin-ui';
import type { GroupReport } from '../data/group-report';

export function GroupValue({ value, currency, type, decimals }: {
  value?: string | number | null;
  currency: string;
  type: string;
  decimals?: number | null;
}) {
  const { t, i18n } = useTranslation();
  if (value == null) return <>—</>;
  if (typeof value === 'string') return <span className='block truncate' title={value}>{value}</span>;
  const locale = i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US';
  return <>{type === 'money'
    ? t('currencies.format', { val: value, currency, locale, ...currencyFractionDigits(decimals, 2, 8) })
    : value.toLocaleString(locale, { maximumFractionDigits: 8 })}</>;
}

export function GroupSummary({ report, decimals, timezone }: { report: GroupReport; decimals?: number | null; timezone: string }) {
  const { t, i18n } = useTranslation();
  return <>
    {report.unavailable && <p role='alert'>{t('plugins.groups.unavailable')}</p>}
    {report.blocks.map(block => !block.unavailable && (
      <section className='rounded-lg border p-4' key={block.pluginID}>
        <div className='mb-4 flex flex-wrap items-center gap-2'>
          <h2 className='font-semibold'>{resolvePluginTitle(block.title, i18n.language, block.pluginID)}</h2>
          <Badge variant='secondary'>{t('plugins.groups.badge')}</Badge>
          {!!report.unpriced && <Badge variant='outline'>{t('plugins.groups.unpriced', { count: report.unpriced })}</Badge>}
          <span className='text-muted-foreground ml-auto text-xs'>{report.month} · {report.currency}
            {report.asOf && <> · {t('plugins.groups.asOf', { time: new Date(report.asOf).toLocaleString(i18n.language, { timeZone: timezone }) })}</>}
          </span>
        </div>
        <dl className={cn('grid gap-4', block.fields.some(field => field.summaryDetailOf)
          ? '[grid-template-columns:repeat(auto-fit,minmax(min(100%,140px),1fr))]'
          : '[grid-template-columns:repeat(auto-fit,minmax(150px,1fr))]')}>
          {block.fields.map((field, i) => {
            if (field.summaryDetailOf) return null;
            const value = block.rows?.[0]?.[i];
            const highlight = field.highlightPositive && typeof value === 'number' && value > 0;
            return (
              <div className='min-w-0' key={field.key}>
                <dt className='text-muted-foreground text-sm'>{resolvePluginTitle(field.title, i18n.language, field.key)}</dt>
                <dd className={cn('mt-1 text-xl font-semibold tabular-nums [overflow-wrap:anywhere]', highlight && 'text-primary')}>
                  <GroupValue value={value} type={field.type} currency={report.currency!} decimals={decimals} />
                </dd>
                {block.fields.map((detail, j) => detail.summaryDetailOf === field.key && (
                  <dd key={detail.key} className='text-muted-foreground mt-1 mr-3 inline-block max-w-full align-top text-xs tabular-nums [overflow-wrap:anywhere]'>
                    {resolvePluginTitle(detail.title, i18n.language, detail.key)}{' '}
                    <GroupValue value={block.rows?.[0]?.[j]} type={detail.type} currency={report.currency!} decimals={decimals} />
                  </dd>
                ))}
              </div>
            );
          })}
        </dl>
      </section>
    ))}
  </>;
}
