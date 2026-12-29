import { useState } from 'react';
import { usePermissions } from '@/hooks/usePermissions';
import { extractNumberIDAsNumber } from '@/lib/utils';
import { ChannelRateDialog } from './channel-rate-dialog';
import { ChevronDown, MoreHorizontal, Percent, Trash2, Wallet } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { currencyFractionDigits } from '@/utils/currency-display';
import { useCurrencyDisplayDecimals } from '@/hooks/use-currency-display';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu';
import { TableCell, TableRow } from '@/components/ui/table';
import { BudgetTime } from '@/features/budgets/budget-table';
import type { BudgetView } from '@/features/budgets/data';
import { canManageApiKey } from '@/features/apikeys/data/permissions';
import { useGeneralSettings } from '@/features/system/data/system';
import { Credential } from './credential';
import type { Member } from './data';
import { periods } from './editors';
import { keyQuickTarget } from './key-settings-dialog';
import { QuickEdit, QuickToggle } from './quick-edit';

export function MemberRow({
  member,
  budget,
  selecting,
  selected,
  onSelect,
  onEdit,
  onDelete,
  onProfile,
  onBudget,
  onDeferred,
  writable,
}: {
  member: Member;
  budget: { data?: BudgetView; isError: boolean; refetch: () => Promise<unknown> };
  selecting: boolean;
  selected: boolean;
  onSelect: (checked: boolean) => void;
  onEdit: () => void;
  onDelete: () => void;
  onProfile: () => void;
  onBudget: () => void;
  onDeferred: () => void;
  writable: boolean;
}) {
  const { t, i18n } = useTranslation();
  const [showRates, setShowRates] = useState(false);
  const { apiKeyPermissions, user } = usePermissions();
  const canManage = canManageApiKey(member, user, writable);
  const currencyDisplayDecimals = useCurrencyDisplayDecimals();
  const { data: settings } = useGeneralSettings();
  const target = { ...keyQuickTarget(member, canManage), budget: budget.data };
  const currency = (value: string) =>
    t('currencies.format', {
      val: Number(value),
      currency: settings?.currencyCode ?? 'USD',
      locale: i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US',
      ...currencyFractionDigits(currencyDisplayDecimals, 2, 8),
    });
  return (
    <TableRow>
      {selecting && (
        <TableCell>
          <Checkbox
            aria-label={member.name}
            checked={canManage && selected}
            disabled={!canManage}
            onCheckedChange={(value) => onSelect(!!value)}
          />
        </TableCell>
      )}
      <TableCell className='max-w-40 font-medium'>
        <div className='flex flex-col items-start'>
          <QuickEdit target={target} kind='name' disabled={!canManage} onDeferred={onDeferred}>
            <span className='truncate' title={member.name}>
              {member.name}
            </span>
          </QuickEdit>
          {budget.data && (!!member.groupRef || budget.data.unlimited) && (
            <QuickEdit target={target} kind='mode' disabled={!canManage} onDeferred={onDeferred}>
              <span className='text-muted-foreground text-xs'>{t(budget.data.unlimited ? 'budgets.noLimit' : 'budgets.inherit')}</span>
              {canManage && <ChevronDown className='size-3' />}
            </QuickEdit>
          )}
        </div>
      </TableCell>
      <TableCell>
        <Credential id={member.id} />
      </TableCell>
      <TableCell>
        {canManage && member.type !== 'service_account' ? (
          <Button variant='link' size='sm' onClick={onProfile}>
            {member.profiles?.activeProfile || t('kg.defaultProfile')}
          </Button>
        ) : (
          <span className='text-muted-foreground text-sm'>{member.profiles?.activeProfile || t('kg.defaultProfile')}</span>
        )}
      </TableCell>
      <TableCell>
        {budget.isError ? (
          <Button variant='ghost' size='sm' onClick={() => void budget.refetch()}>
            {t('kg.reload')}
          </Button>
        ) : !budget.data ? (
          '…'
        ) : (
          <QuickEdit target={target} kind='expiry' disabled={!canManage} onDeferred={onDeferred}>
            {budget.data.expiresAt ? (
              <BudgetTime value={budget.data.expiresAt} timezone={budget.data.timezone} />
            ) : (
              t('budgets.neverExpires')
            )}
          </QuickEdit>
        )}
      </TableCell>
      {periods.map((period) => {
        const window = budget.data?.windows.find((window) => window.period === period);
        return (
          <TableCell key={period} className='min-w-20 text-xs tabular-nums'>
            <QuickEdit target={target} kind={period} disabled={!canManage || !budget.data || budget.data.unlimited} onDeferred={onDeferred}>
              {!budget.data || budget.data.unlimited ? (
                '—'
              ) : window && Number(window.limit) > 0 ? (
                <span>
                  {currency(window.available)}
                  <span className='text-muted-foreground block'>/ {currency(window.limit)}</span>
                </span>
              ) : (
                t('budgets.notConfigured')
              )}
            </QuickEdit>
          </TableCell>
        );
      })}
      <TableCell>
        <QuickToggle target={target} enabled={member.status === 'enabled'} disabled={!canManage || member.status === 'archived'} />
      </TableCell>
      <TableCell>
        <div className='flex items-center gap-1'>
          <Button size='sm' variant='outline' disabled={!canManage} onClick={onEdit}>
            {t('kg.settings')}
          </Button>
          <DropdownMenu modal={false}>
            <DropdownMenuTrigger asChild>
              <Button variant='ghost' size='icon' aria-label={t('kg.quick.advanced') + ' ' + member.name}>
                <MoreHorizontal />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align='end'>
              <DropdownMenuGroup>
                {canManage && apiKeyPermissions.canEditChannelRates && (
                  <DropdownMenuItem onSelect={() => setShowRates(true)}>
                    <Percent aria-hidden='true' />
                    {t('kg.rate.menu')}
                  </DropdownMenuItem>
                )}
                <DropdownMenuItem onSelect={onBudget}>
                  <Wallet aria-hidden='true' />
                  {t('kg.quick.advanced')}
                </DropdownMenuItem>
              </DropdownMenuGroup>
            </DropdownMenuContent>
          </DropdownMenu>
          {showRates && canManage && apiKeyPermissions.canEditChannelRates && (
            <ChannelRateDialog target={{ keyID: extractNumberIDAsNumber(member.id), name: member.name }} onClose={() => setShowRates(false)} />
          )}
          {canManage && (
            <Button size='sm' variant='outline' className='text-destructive' onClick={onDelete}>
              <Trash2 className='size-4' />
              {t('common.buttons.delete')}
            </Button>
          )}
        </div>
      </TableCell>
    </TableRow>
  );
}
