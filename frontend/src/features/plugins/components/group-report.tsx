import { useTranslation } from 'react-i18next';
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
        <dl className='grid gap-4 [grid-template-columns:repeat(auto-fit,minmax(150px,1fr))]'>
          {block.fields.map((field, i) => (
            <div className='min-w-0' key={field.key}>
              <dt className='text-muted-foreground text-sm'>{resolvePluginTitle(field.title, i18n.language, field.key)}</dt>
              <dd className='mt-1 text-xl font-semibold tabular-nums'>
                <GroupValue value={block.rows?.[0]?.[i]} type={field.type} currency={report.currency!} decimals={decimals} />
              </dd>
            </div>
          ))}
        </dl>
      </section>
    ))}
  </>;
}
