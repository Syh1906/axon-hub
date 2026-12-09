import { SystemTime } from '@/components/system-time';
import { useCallback, useMemo, useState, memo } from 'react';
import { DotsHorizontalIcon } from '@radix-ui/react-icons';
import { ColumnDef, Row, Table } from '@tanstack/react-table';
import { IconPlayerPlay, IconChevronDown, IconChevronRight, IconAlertTriangle, IconEdit, IconArchive, IconTrash, IconCheck, IconTransform, IconNetwork, IconAdjustments, IconRoute, IconCopy, IconCoin, IconKey, IconKeyOff, IconGauge, IconHistory, IconPlugConnected, IconClockPlay } from '@tabler/icons-react';
import { HeartPulse } from 'lucide-react';
import { Google } from '@lobehub/icons';
import { useTranslation } from 'react-i18next';
import { cn, extractNumberID } from '@/lib/utils';
import { usePermissions } from '@/hooks/usePermissions';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu';
import { HoverCard, HoverCardContent, HoverCardTrigger } from '@/components/ui/hover-card';
import { Switch } from '@/components/ui/switch';
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip';
import { DataTableColumnHeader } from '@/components/data-table-column-header';
import { useChannels } from '../context/channels-context';
import { useChannelControlData } from '../context/channel-controls-context';
import { useTestChannel } from '../data/channels';
import { CHANNEL_CONFIGS, getProvider } from '../data/config_channels';
import { Channel } from '../data/schema';
import { channelDisplayPriority } from '../utils/channel-priority';
import { parseQuotaLimits } from '../../system/data/quotas';
import type { QuotaRoutingMode } from '../../system/data/system';
import { getChannelQuotaRoutingIndicator } from '../utils/quota-routing-status';
import { ChannelHealthCell } from './channel-health-cell';
import { ChannelLimiterCell } from './channel-limiter-cell';
import { ChannelPriorityCell } from './channel-priority-cell';
import { ChannelRoutingValueCell } from './channel-routing-value-cell';
import { ChannelUpstreamBalanceCell, ChannelUpstreamMultiplierCell } from './channel-upstream-cell';
import { ChannelTodayUsageCell } from './channel-today-usage-cell';
import { ChannelsStatusDialog } from './channels-status-dialog';
import { ChatProtocolIcon, MessagesProtocolIcon, ResponsesProtocolIcon } from './endpoint-protocol-icons';
import { RELAY_PROTOCOLS, RELAY_PROTOCOL_LABEL_KEYS, getChannelRelayProtocols, type RelayProtocol } from '../data/relay-protocols';

const QUOTA_VISIBLE_LIMIT = 5;

const QUOTA_WINDOW_LABEL_KEYS: Record<string, string> = {
  gemini_5h: 'quota.window.gemini_5h',
  gemini_7d: 'quota.window.gemini_7d',
  claude_gpt_5h: 'quota.window.claude_gpt_5h',
  claude_gpt_7d: 'quota.window.claude_gpt_7d',
  '5h': 'quota.window.5h',
  '7d': 'quota.window.7d',
  '30d': 'quota.window.30d',
  daily: 'quota.window.daily',
  weekly: 'quota.window.weekly',
  monthly: 'quota.window.monthly',
  pay_as_you_go: 'quota.label.token_usage',
  credits: 'quota.label.credits_remaining',
  cycle: 'quota.window.cycle',
  overage: 'quota.label.overage_window',
  search_hourly: 'quota.window.search_hourly',
};

function getQuotaLimits(channel: Channel) {
  return channel.providerQuotaStatus ? parseQuotaLimits(channel.providerQuotaStatus.quotaData) : [];
}

// A channel that draws from several accounts reports one limit per account, so
// the cell keeps a single row per window (the worst account of that window) and
// lets the tooltip list every account. Channels without account labels keep
// their limits untouched.
function collapseQuotaLimitsByWindow(limits: ReturnType<typeof getQuotaLimits>) {
  if (!limits.some((limit) => limit.account)) return limits;

  const worstByWindow = new Map<string, (typeof limits)[number]>();
  for (const limit of limits) {
    const window = limit.window ?? '';
    const current = worstByWindow.get(window);
    if (!current || limit.usageRatio > current.usageRatio) {
      worstByWindow.set(window, limit);
    }
  }

  return [...worstByWindow.values()];
}

function quotaWindowLabel(window: string | undefined, t: ReturnType<typeof useTranslation>['t']): string {
  if (!window) return '';
  const translationKey = QUOTA_WINDOW_LABEL_KEYS[window];
  if (translationKey) return t(translationKey);
  return window === 'primary' || window === 'secondary' ? t('quota.label.token_usage') : window;
}

const quotaColor = (remaining: number) => {
  if (remaining <= 20) return 'text-red-500';
  if (remaining <= 50) return 'text-yellow-500';
  return 'text-green-600 dark:text-green-500';
};

// Status Switch Cell Component to handle status toggle with confirmation dialog
const StatusSwitchCell = memo(({ row }: { row: Row<Channel> }) => {
  const channel = useChannelControlData(row.original, ['status']);
  const [dialogOpen, setDialogOpen] = useState(false);
  const { channelPermissions } = usePermissions();

  const isEnabled = channel.status === 'enabled';
  const isArchived = channel.status === 'archived';

  const handleSwitchClick = useCallback(() => {
    if (!isArchived) {
      setDialogOpen(true);
    }
  }, [isArchived]);

  if (!channelPermissions.canWrite) {
    return <Badge variant='outline'>{channel.status}</Badge>;
  }

  return (
    <div className='flex justify-center'>
      <Switch checked={isEnabled} onCheckedChange={handleSwitchClick} disabled={isArchived} data-testid='channel-status-switch' />
      {dialogOpen && <ChannelsStatusDialog open={dialogOpen} onOpenChange={setDialogOpen} currentRow={channel} />}
    </div>
  );
});

StatusSwitchCell.displayName = 'StatusSwitchCell';

// Action Cell Component to handle hooks properly
const ActionCell = memo(({ row }: { row: Row<Channel> }) => {
  const { t } = useTranslation();
  const channel = useChannelControlData(row.original, ['status', 'errorMessage', 'disabledAPIKeys']);
  const { setOpen, setCurrentRow } = useChannels();
  const { channelPermissions } = usePermissions();
  const testChannel = useTestChannel();
  const isArchived = channel.status === 'archived';
  const hasError = channel.errorMessage != null;
  const hasDisabledAPIKeys = channelPermissions.canWrite && (channel.disabledAPIKeys?.length ?? 0) > 0;

  const handleDefaultTest = () => {
    testChannel.mutate({
      channelID: channel.id,
      modelID: channel.defaultTestModel || undefined,
    });
  };

  const handleOpenTestDialog = useCallback(() => {
    setCurrentRow(channel);
    setOpen('test');
  }, [channel, setCurrentRow, setOpen]);

  const handleEdit = useCallback(() => {
    setCurrentRow(channel);
    setOpen('edit');
  }, [channel, setCurrentRow, setOpen]);

  return (
    <div className='flex items-center justify-center gap-1'>
      <Button size='sm' variant='outline' className='h-8 w-8 p-0' onClick={handleEdit}>
        <IconEdit className='h-3 w-3' />
      </Button>
      <Button size='sm' variant='outline' className='h-8 px-3' onClick={handleDefaultTest} disabled={testChannel.isPending}>
        <IconPlayerPlay className='mr-1 h-3 w-3' />
      </Button>
      <DropdownMenu modal={false}>
        <DropdownMenuTrigger asChild>
          <Button size='sm' variant='outline' className='h-8 w-8 p-0' data-testid='row-actions'>
            <DotsHorizontalIcon className='h-3 w-3' />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align='end' className='w-[160px]'>
          <DropdownMenuItem onClick={handleOpenTestDialog}>
            <IconPlayerPlay size={16} className='mr-2' />
            {t('channels.actions.test')}
          </DropdownMenuItem>
          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('testHistory');
            }}
          >
            <IconHistory size={16} className='mr-2' />
            {t('channels.actions.testHistory')}
          </DropdownMenuItem>
          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('healthGate');
            }}
          >
            <IconGauge size={16} className='mr-2' />
            {t('channels.healthGate.title')}
          </DropdownMenuItem>
          <DropdownMenuSeparator />

          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('duplicate');
            }}
          >
            <IconCopy size={16} className='mr-2' />
            {t('common.actions.duplicate')}
          </DropdownMenuItem>
          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('modelMapping');
            }}
          >
            <IconRoute size={16} className='mr-2' />
            {t('channels.dialogs.settings.modelMapping.title')}
          </DropdownMenuItem>
          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('price');
            }}
          >
            <IconCoin size={16} className='mr-2' />
            {t('channels.actions.modelPrice')}
          </DropdownMenuItem>
          <DropdownMenuItem onClick={() => { setCurrentRow(channel); setOpen('modelContext'); }}>
            <IconAdjustments size={16} className='mr-2' />
            {t('modelContext.channelTitle')}
          </DropdownMenuItem>
          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('overrides');
            }}
          >
            <IconAdjustments size={16} className='mr-2' />
            {t('channels.dialogs.settings.overrides.action')}
          </DropdownMenuItem>

          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('proxy');
            }}
          >
            <IconNetwork size={16} className='mr-2' />
            {t('channels.dialogs.proxy.action')}
          </DropdownMenuItem>
          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('transformOptions');
            }}
          >
            <IconTransform size={16} className='mr-2' />
            {t('channels.dialogs.transformOptions.action')}
          </DropdownMenuItem>
          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('requestSettings');
            }}
          >
            <IconClockPlay size={16} className='mr-2' />
            {t('channels.requestSettings.title')}
          </DropdownMenuItem>

          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('rateLimit');
            }}
          >
            <IconGauge size={16} className='mr-2' />
            {t('channels.dialogs.rateLimit.action')}
          </DropdownMenuItem>
          {channel.type !== 'xai_subscription' && (
            <DropdownMenuItem
              onClick={() => {
                setCurrentRow(channel);
                setOpen('endpoints');
              }}
            >
              <IconPlugConnected size={16} className='mr-2' />
              {t('channels.endpoints.title')}
            </DropdownMenuItem>
          )}
          {channelPermissions.canWrite && (
            <DropdownMenuItem
              onClick={() => {
                setCurrentRow(channel);
                setOpen('keyManagement');
              }}
            >
              <IconKey size={16} className='mr-2' />
              {t('channels.actions.keyManagement')}
            </DropdownMenuItem>
          )}
          {channelPermissions.canWrite && (
            <DropdownMenuItem
              onClick={() => {
                setCurrentRow(channel);
                setOpen('availability');
              }}
            >
              <IconClockPlay size={16} className='mr-2' />
              {t('channels.dialogs.availability.action')}
            </DropdownMenuItem>
          )}
          {channelPermissions.canWrite && (
            <DropdownMenuItem onClick={()=>{setCurrentRow(channel);setOpen('replyRules')}}>
              <IconClockPlay size={16} className='mr-2' />{t('replyRules.title')}
            </DropdownMenuItem>
          )}
          {hasDisabledAPIKeys && (
            <DropdownMenuItem
              onClick={() => {
                setCurrentRow(channel);
                setOpen('disabledAPIKeys');
              }}
              className='text-orange-500!'
            >
              <IconKeyOff size={16} className='mr-2' />
              {t('channels.actions.disabledAPIKeys', { count: channel.disabledAPIKeys?.length ?? 0 })}
            </DropdownMenuItem>
          )}
          {hasError && (
            <DropdownMenuItem
              onClick={() => {
                setCurrentRow(channel);
                setOpen('errorResolved');
              }}
              className='text-green-600!'
            >
              <IconCheck size={16} className='mr-2' />
              {t('channels.actions.markErrorResolved')}
            </DropdownMenuItem>
          )}
          <DropdownMenuSeparator />
          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('archive');
            }}
            className={isArchived ? 'text-green-600!' : 'text-orange-500!'}
          >
            {isArchived ? <IconCheck size={16} className='mr-2' /> : <IconArchive size={16} className='mr-2' />}
            {t(isArchived ? 'common.buttons.restore' : 'common.buttons.archive')}
          </DropdownMenuItem>
          <DropdownMenuItem
            onClick={() => {
              setCurrentRow(channel);
              setOpen('delete');
            }}
            className='text-red-500!'
          >
            <IconTrash size={16} className='mr-2' />
            {t('common.buttons.delete')}
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  );
});

ActionCell.displayName = 'ActionCell';

const ExpandCell = ({ row }: { row: any }) => (
  <div className='flex justify-center'>
    <Button
      variant='ghost'
      size='sm'
      className='h-6 w-6 p-0'
      onClick={(e) => {
        e.stopPropagation();
        row.toggleExpanded();
      }}
    >
      {row.getIsExpanded() ? <IconChevronDown className='h-4 w-4' /> : <IconChevronRight className='h-4 w-4' />}
    </Button>
  </div>
);

// ExpandCell.displayName = 'ExpandCell'; // Removed since it's not memoized now, but can keep if desired

function getChannelWebsiteURL(websiteURL?: string | null): string | null {
  if (!websiteURL) return null;
  try {
    const url = new URL(websiteURL);
    return ['http:', 'https:'].includes(url.protocol) && !url.username && !url.password ? url.href : null;
  } catch {
    return null;
  }
}

function getProxyURLSummary(proxyURL: string): { label: string; detail?: string } {
  try {
    const url = new URL(proxyURL);
    const pathname = url.pathname === '/' ? '' : url.pathname;
    return {
      label: url.host || proxyURL,
      detail: `${url.protocol}//${url.host}${pathname}`,
    };
  } catch {
    return { label: proxyURL };
  }
}

// Memoized cell components to avoid recreating on every render
const NameCell = memo(({ row, globalDefaultMode }: { row: Row<Channel>; globalDefaultMode?: QuotaRoutingMode }) => {
  const { t } = useTranslation();
  const channel = useChannelControlData(row.original, ['healthGate', 'errorMessage', 'disabledAPIKeys', 'providerQuotaStatus']);
  const { setOpen, setCurrentRow } = useChannels();
  const gate = channel.healthGate;
  const hasError = channel.errorMessage != null;
  const disabledKeysCount = channel.disabledAPIKeys?.length ?? 0;
  const hasDisabledKeys = disabledKeysCount > 0;
  const websiteURL = getChannelWebsiteURL(channel.websiteURL);
  const openHealthGate = () => {
    setCurrentRow(channel);
    setOpen('healthGate');
  };
  const quotaRoutingIndicator = getChannelQuotaRoutingIndicator(channel, globalDefaultMode);

  const nameElement = websiteURL ? (
    <a
      href={websiteURL}
      target='_blank'
      rel='noopener noreferrer'
      className={cn('truncate font-medium hover:underline', hasError ? 'text-destructive' : '')}
      onClick={(e) => e.stopPropagation()}
    >
      {row.getValue('name')}
    </a>
  ) : (
    <div className={cn('truncate font-medium', hasError && 'text-destructive')}>{row.getValue('name')}</div>
  );

  const content = (
    <div className='flex min-w-0 justify-start'>
      <div className='flex min-w-0 max-w-56 items-center gap-2'>
        {nameElement}
        <span className='text-muted-foreground shrink-0 text-xs tabular-nums'>#{extractNumberID(channel.id)}</span>
        {hasError && <IconAlertTriangle className='text-destructive h-4 w-4 shrink-0' />}
        {hasDisabledKeys && <IconKeyOff className='h-4 w-4 shrink-0 text-amber-500' />}
        {quotaRoutingIndicator === 'exhausted' && (
          <>
            <IconCoin className='h-4 w-4 shrink-0 text-destructive' aria-hidden='true' />
            <span className='sr-only'>{t('quota.status.exhausted')}</span>
          </>
        )}
        {quotaRoutingIndicator === 'backpressure' && (
          <>
            <IconGauge className='h-4 w-4 shrink-0 text-amber-500' aria-hidden='true' />
            <span className='sr-only'>{t('quota.status.backpressure')}</span>
          </>
        )}
      </div>
    </div>
  );

  const gateBadges =
    gate && (gate.openCount > 0 || gate.unstableCount > 0) ? (
      <div className='flex justify-center gap-1'>
        {gate.openCount > 0 && (
          <Badge variant='destructive' asChild>
            <button type='button' onClick={openHealthGate}>
              {t('channels.healthGate.openBadge', { count: gate.openCount })}
            </button>
          </Badge>
        )}
        {gate.unstableCount > 0 && (
          <Badge variant='outline' className='border-amber-500 text-amber-600' asChild>
            <button type='button' onClick={openHealthGate}>
              {t('channels.healthGate.unstableBadge', { count: gate.unstableCount })}
            </button>
          </Badge>
        )}
      </div>
    ) : (
      <div className='flex justify-center'>
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              type='button'
              size='icon'
              variant='ghost'
              className='text-muted-foreground h-6 w-6'
              onClick={openHealthGate}
              aria-label={t('channels.healthGate.view')}
            >
              <HeartPulse className='h-4 w-4' />
            </Button>
          </TooltipTrigger>
          <TooltipContent>{t('channels.healthGate.view')}</TooltipContent>
        </Tooltip>
      </div>
    );

  if (!hasError && !hasDisabledKeys && !quotaRoutingIndicator) {
    return (
      <div className='space-y-1'>
        {content}
        {gateBadges}
      </div>
    );
  }

  return (
    <div className='space-y-1'>
      <Tooltip>
        <TooltipTrigger asChild>{content}</TooltipTrigger>
        <TooltipContent>
          <div className='space-y-1'>
            {hasError && (
              <p className='text-destructive text-sm'>
                {t(`channels.messages.${channel.errorMessage}`, {
                  defaultValue: channel.errorMessage,
                })}
              </p>
            )}
            {hasDisabledKeys && (
              <p className='text-sm text-amber-500'>{t('channels.actions.disabledAPIKeys', { count: disabledKeysCount })}</p>
            )}
            {quotaRoutingIndicator === 'exhausted' && <p className='text-destructive text-sm'>{t('quota.status.exhausted')}</p>}
            {quotaRoutingIndicator === 'backpressure' && <p className='text-sm text-amber-500'>{t('quota.status.backpressure')}</p>}
          </div>
        </TooltipContent>
      </Tooltip>
      {gateBadges}
    </div>
  );
});

NameCell.displayName = 'NameCell';

const ProviderCell = memo(({ row }: { row: Row<Channel> }) => {
  const { t } = useTranslation();
  const type = row.original.type;
  const config = CHANNEL_CONFIGS[type];
  const provider = getProvider(type);
  const IconComponent = config.icon;
  return (
    <div className='flex justify-center'>
      <Badge variant='outline' className={cn('capitalize', config.color)}>
        <div className='flex items-center gap-2'>
          <IconComponent size={16} className='shrink-0' />
          <span>
            {t(`channels.providers.${provider}`)}
            {row.original.settings?.primaryApiFormat === 'openai/image_generation' ? ` · ${t('channels.tabs.imageSuffix')}` : ''}
          </span>
        </div>
      </Badge>
    </div>
  );
});

ProviderCell.displayName = 'ProviderCell';

const QuotaCell = memo(({ row }: { row: Row<Channel> }) => {
  const { t } = useTranslation();
  const [isExpanded, setIsExpanded] = useState(false);
  const channel = useChannelControlData(row.original, ['providerQuotaStatus']);

  if (!channel.providerQuotaStatus) {
    return (
      <div className='flex justify-center'>
        <span className='text-muted-foreground text-xs'>{t('quota.label.unavailable')}</span>
      </div>
    );
  }

  const allLimits = getQuotaLimits(channel);
  if (allLimits.length === 0) {
    return (
      <div className='flex justify-center'>
        <span className='text-muted-foreground text-xs'>{t('quota.label.unavailable')}</span>
      </div>
    );
  }

  // Multi-key channels report one limit per account, which would print a row
  // per key; the cell keeps the worst account per window while the tooltip
  // still lists every account.
  const limits = collapseQuotaLimitsByWindow(allLimits);
  const visibleLimits = isExpanded ? limits : limits.slice(0, QUOTA_VISIBLE_LIMIT);
  const hiddenCount = limits.length - QUOTA_VISIBLE_LIMIT;
  const content = (
    <div className='flex w-28 flex-col items-stretch gap-1.5 text-[11px]'>
      {visibleLimits.map((limit, index) => {
        const usageRatio = limit.usageRatio;
        const remaining = Math.round(Math.max(0, Math.min(100, 100 - usageRatio * 100)));
        const label = quotaWindowLabel(limit.window, t) || t('quota.label.quota');
        // Multi-key channels report one limit per account, so the bar has to
        // say which key it belongs to.
        const accountLabel = limit.account ? ` · ${limit.account}` : '';
        return (
          <div key={`${label}-${index}`} className='flex flex-col gap-1'>
            <div className='flex items-center justify-between gap-2'>
              <span className='text-muted-foreground truncate text-left'>{`${label}${accountLabel}`}</span>
              <span className={`shrink-0 text-right font-medium ${quotaColor(remaining)}`}>{remaining}%</span>
            </div>
            <div className='bg-muted h-1.5 w-full overflow-hidden rounded-full'>
              <div
                className={`h-full ${remaining <= 20 ? 'bg-red-500' : remaining <= 50 ? 'bg-yellow-500' : 'bg-green-500'}`}
                style={{ width: `${remaining}%` }}
              />
            </div>
          </div>
        );
      })}
      {hiddenCount > 0 && (
        <button
          type='button'
          className='text-primary hover:text-primary/80 mt-0.5 self-end text-xs font-medium hover:underline'
          aria-expanded={isExpanded}
          onClick={(event) => {
            event.stopPropagation();
            setIsExpanded((expanded) => !expanded);
          }}
        >
          {isExpanded ? t('channels.quota.collapse') : t('channels.quota.expand', { count: hiddenCount })}
        </button>
      )}
    </div>
  );

  return (
    <Tooltip>
      <TooltipTrigger asChild>{content}</TooltipTrigger>
      <TooltipContent className='space-y-1'>
        <div className='font-medium'>{t(`quota.status.${channel.providerQuotaStatus.status}`)}</div>
        {allLimits.map((limit, index) => {
          const usageRatio = limit.usageRatio;
          const remaining = Math.round(Math.max(0, Math.min(100, 100 - usageRatio * 100)));
          return (
            <div key={`${limit.window}-${index}`} className='text-xs'>
              {quotaWindowLabel(limit.window, t) || t('quota.label.quota')}
              {limit.account ? ` · ${limit.account}` : ''}: {remaining}%
            </div>
          );
        })}
      </TooltipContent>
    </Tooltip>
  );
});

QuotaCell.displayName = 'QuotaCell';

const TagsCell = memo(({ row }: { row: Row<Channel> }) => {
  const tags = (row.getValue('tags') as string[]) || [];
  if (tags.length === 0) {
    return (
      <div className='flex justify-center'>
        <span className='text-muted-foreground text-xs'>-</span>
      </div>
    );
  }
  return (
    <div className='flex max-h-14 max-w-36 flex-wrap justify-center gap-1 overflow-hidden' title={tags.join(', ')}>
      {tags.slice(0, 2).map((tag, index) => (
        <Badge key={index} variant='outline' className='block max-w-32 truncate text-xs'>
          {tag}
        </Badge>
      ))}
      {tags.length > 2 && (
        <Badge variant='outline' className='text-xs'>
          +{tags.length - 2}
        </Badge>
      )}
    </div>
  );
});

TagsCell.displayName = 'TagsCell';

const ProxyCell = memo(({ row }: { row: Row<Channel> }) => {
  const { t } = useTranslation();
  const proxy = row.original.settings?.proxy;

  if (!proxy || proxy.type === 'disabled') {
    return (
      <div className='flex justify-center'>
        <span className='text-muted-foreground text-xs'>-</span>
      </div>
    );
  }

  if (proxy.type === 'environment') {
    return (
      <div className='flex justify-center'>
        <span className='text-muted-foreground text-xs'>{t('channels.dialogs.proxy.types.environment')}</span>
      </div>
    );
  }

  const proxyURL = proxy.url?.trim();
  if (!proxyURL) {
    return (
      <div className='flex justify-center'>
        <span className='text-muted-foreground text-xs'>-</span>
      </div>
    );
  }

  const { label, detail } = getProxyURLSummary(proxyURL);
  const content = (
    <div className='flex justify-center'>
      <span className='max-w-40 truncate font-mono text-xs'>{label}</span>
    </div>
  );

  if (detail && detail !== label) {
    return (
      <Tooltip>
        <TooltipTrigger asChild>{content}</TooltipTrigger>
        <TooltipContent>{detail}</TooltipContent>
      </Tooltip>
    );
  }

  return content;
});

ProxyCell.displayName = 'ProxyCell';

const SupportedModelsCell = memo(({ row }: { row: Row<Channel> }) => {
  const { t } = useTranslation();
  const channel = row.original;
  const models = row.getValue('supportedModels') as string[];
  const { setOpen, setCurrentRow } = useChannels();

  const handleOpenModelsDialog = useCallback(() => {
    setCurrentRow(channel);
    setOpen('viewModels');
  }, [channel, setCurrentRow, setOpen]);

  return (
    <HoverCard openDelay={250}>
      <HoverCardTrigger asChild>
        <button
          type='button'
          className='focus-visible:outline-ring flex h-14 w-40 flex-col items-center justify-center gap-1 rounded-md focus-visible:outline-2'
          onClick={handleOpenModelsDialog}
          aria-label={`${t('channels.actions.viewModels')} · ${channel.name}`}
        >
          {models.slice(0, 2).map((model, index) => (
            <span key={model} className='flex max-w-full items-center gap-1'>
              <Badge variant='secondary' className='block max-w-32 truncate text-xs'>
                {model}
              </Badge>
              {index === Math.min(models.length, 2) - 1 && models.length > 2 && (
                <Badge variant='outline' className='text-xs'>
                  +{models.length - 2}
                </Badge>
              )}
            </span>
          ))}
          {models.length === 0 && <span className='text-muted-foreground text-xs'>{t('channels.upstream.noModels')}</span>}
        </button>
      </HoverCardTrigger>
      <HoverCardContent className='w-80' align='start'>
        <div className='flex flex-col gap-3'>
          <p className='font-medium'>{t('channels.upstream.modelCount', { count: models.length })}</p>
          <div className='flex max-h-64 flex-col gap-1 overflow-y-auto'>
            {models.map((model) => (
              <span key={model} className='font-mono text-xs break-all'>
                {model}
              </span>
            ))}
          </div>
          <Button variant='outline' size='sm' onClick={handleOpenModelsDialog}>
            {t('channels.actions.viewModels')}
          </Button>
        </div>
      </HoverCardContent>
    </HoverCard>
  );
});

SupportedModelsCell.displayName = 'SupportedModelsCell';

const RELAY_PROTOCOL_ICONS: Record<RelayProtocol, React.ComponentType<{ size?: number | string; className?: string }>> = {
  'openai/chat_completions': ChatProtocolIcon,
  'openai/responses': ResponsesProtocolIcon,
  'anthropic/messages': MessagesProtocolIcon,
  'gemini/contents': Google,
};

const RELAY_PROTOCOL_ACTIVE_CLASSES: Record<RelayProtocol, string> = {
  'openai/chat_completions': 'border-sky-500/30 bg-sky-500/15 text-sky-600 dark:text-sky-400',
  'openai/responses': 'border-violet-500/30 bg-violet-500/15 text-violet-600 dark:text-violet-400',
  'anthropic/messages': 'border-amber-500/30 bg-amber-500/15 text-amber-600 dark:text-amber-400',
  'gemini/contents': 'border-emerald-500/30 bg-emerald-500/15 text-emerald-600 dark:text-emerald-400',
};

/**
 * Renders the relay protocols as icons. Configured protocols are colored,
 * the rest are dimmed, so a channel that speaks all of them is recognizable at a
 * glance.
 */
const EndpointProtocolsCell = memo(({ channel }: { channel: Channel }) => {
  const { t } = useTranslation();
  const protocols = useMemo(
    () => getChannelRelayProtocols(channel.defaultEndpoints, channel.endpoints, channel.settings?.disabledEndpoints),
    [channel.defaultEndpoints, channel.endpoints, channel.settings?.disabledEndpoints]
  );

  return (
    <div className='flex items-center justify-center gap-1.5'>
      {RELAY_PROTOCOLS.map((protocol) => {
        const active = protocols.has(protocol);
        const Icon = RELAY_PROTOCOL_ICONS[protocol];
        const label = t(RELAY_PROTOCOL_LABEL_KEYS[protocol]);

        return (
          <Tooltip key={protocol}>
            <TooltipTrigger asChild>
              <span
                className={cn(
                  'flex size-6 items-center justify-center rounded-md border transition-colors',
                  active ? RELAY_PROTOCOL_ACTIVE_CLASSES[protocol] : 'border-border/60 bg-muted/40 text-muted-foreground/35'
                )}
                role='img'
                aria-label={label}
                data-testid={`endpoint-protocol-${protocol}`}
              >
                <Icon size={14} />
              </span>
            </TooltipTrigger>
            <TooltipContent>
              <span className='font-medium'>{label}</span>
              <span className='text-muted-foreground'>
                {' \u00b7 '}
                {t(active ? 'channels.endpoints.detect.configured' : 'channels.endpoints.detect.notConfigured')}
              </span>
            </TooltipContent>
          </Tooltip>
        );
      })}
    </div>
  );
});

EndpointProtocolsCell.displayName = 'EndpointProtocolsCell';



const CreatedAtCell = memo(({ row }: { row: Row<Channel> }) => {
  const raw = row.getValue('createdAt') as unknown;
  const date = raw instanceof Date ? raw : new Date(raw as string);

  if (Number.isNaN(date.getTime())) {
    return (
      <div className='flex justify-center'>
        <span className='text-muted-foreground text-xs'>-</span>
      </div>
    );
  }

  return (
    <div className='flex justify-center'>
      <Tooltip>
        <TooltipTrigger asChild>
          <div className='text-muted-foreground cursor-help text-sm'>{<SystemTime value={date} pattern="yyyy-MM-dd" />}</div>
        </TooltipTrigger>
        <TooltipContent>{<SystemTime value={date} pattern="yyyy-MM-dd HH:mm:ss" />}</TooltipContent>
      </Tooltip>
    </div>
  );
});

CreatedAtCell.displayName = 'CreatedAtCell';

export const createColumns = (
  t: ReturnType<typeof useTranslation>['t'],
  canWrite: boolean = true,
  tag: string = '',
  globalDefaultMode?: QuotaRoutingMode
): ColumnDef<Channel>[] => {
  return [
    {
      id: 'expand',
      header: () => null,
      meta: {
        className: 'w-8 min-w-8 text-center',
      },
      cell: ExpandCell,
      enableSorting: false,
      enableHiding: false,
    },
    ...(canWrite
      ? [
          {
            id: 'select',
            header: ({ table }: { table: Table<Channel> }) => (
              <div className='flex justify-center'>
                <Checkbox
                  checked={table.getIsAllPageRowsSelected() || (table.getIsSomePageRowsSelected() && 'indeterminate')}
                  onCheckedChange={(value) => table.toggleAllPageRowsSelected(!!value)}
                  aria-label={t('common.columns.selectAll')}
                  className='translate-y-[2px]'
                />
              </div>
            ),
            cell: ({ row }: { row: Row<Channel> }) => (
              <div className='flex justify-center'>
                <Checkbox
                  checked={row.getIsSelected()}
                  onCheckedChange={(value) => row.toggleSelected(!!value)}
                  aria-label={t('common.columns.selectRow')}
                  className='translate-y-[2px]'
                />
              </div>
            ),
            meta: {
              className: 'w-10 text-center',
            },
            enableSorting: false,
            enableHiding: false,
          },
        ]
      : []),
    {
      accessorKey: 'name',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('common.columns.name')} />,
      cell: ({ row }: { row: Row<Channel> }) => <NameCell row={row} globalDefaultMode={globalDefaultMode} />,
      meta: {
        className: 'md:table-cell min-w-40 text-center',
      },
      enableHiding: false,
      enableSorting: true,
    },
    {
      id: 'provider',
      accessorKey: 'type',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('channels.columns.provider')} className='justify-center' />,
      cell: ProviderCell,
      meta: {
        className: 'w-[19%] min-w-28 text-center',
      },
      filterFn: (row, _id, value) => {
        return value.includes(row.original.type);
      },
      enableSorting: true,
      enableHiding: false,
    },
    {
      accessorKey: 'status',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('common.columns.status')} className='justify-center' />,
      cell: StatusSwitchCell,
      meta: {
        className: 'w-[15%] min-w-20 text-center',
      },
      enableSorting: true,
      enableHiding: false,
    },
    {
      id: 'quota',
      accessorFn: (row) => row.providerQuotaStatus?.status ?? '',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('channels.columns.quota')} className='justify-center' />,
      cell: QuotaCell,
      meta: {
        className: 'w-36 min-w-36 text-center',
      },
      enableSorting: false,
      enableHiding: true,
    },

    {
      accessorKey: 'tags',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('channels.columns.tags')} className='justify-center' />,
      cell: TagsCell,
      meta: {
        className: 'w-[10%] min-w-28 text-center',
      },
      filterFn: (row, id, value) => {
        const tags = (row.getValue(id) as string[]) || [];
        // Single select: value is a string, not an array
        return tags.includes(value as string);
      },
      enableSorting: false,
      enableHiding: true,
    },
    {
      id: 'model',
      accessorFn: () => '', // Virtual column for filtering only
      header: () => null,
      cell: () => null,
      filterFn: () => true, // Server-side filtering, always return true
      enableSorting: false,
      enableHiding: true,
      enableColumnFilter: false,
      enableGlobalFilter: false,
    },
    {
      accessorKey: 'supportedModels',
      header: ({ column }) => (
        <DataTableColumnHeader fitContent column={column} title={t('channels.columns.supportedModels')} className='justify-center' />
      ),
      cell: SupportedModelsCell,
      meta: {
        className: 'w-48 max-w-48 text-center',
      },
      enableSorting: false,
    },
    {
      id: 'endpointProtocols',
      accessorFn: (row) => Array.from(getChannelRelayProtocols(row.defaultEndpoints, row.endpoints, row.settings?.disabledEndpoints)).join(','),
      header: ({ column }) => (
        <DataTableColumnHeader fitContent column={column} title={t('channels.columns.endpointProtocols')} className='justify-center' />
      ),
      cell: ({ row }: { row: Row<Channel> }) => <EndpointProtocolsCell channel={row.original} />,
      meta: {
        className: 'w-32 min-w-32 text-center',
      },
      enableSorting: false,
      enableHiding: true,
    },
    {
      id: 'proxy',
      accessorFn: (row) => row.settings?.proxy?.url ?? row.settings?.proxy?.type ?? '',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('channels.columns.proxy')} className='justify-center' />,
      cell: ProxyCell,
      meta: {
        className: 'w-[13%] min-w-28 text-center',
      },
      enableSorting: false,
      enableHiding: true,
    },
    {
      id: 'health',
      accessorKey: 'health',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('channels.columns.health')} className='justify-center' />,
      cell: ({ row }: { row: Row<Channel> }) => <ChannelHealthCell channel={row.original} />,
      meta: {
        className: 'w-32 min-w-32 text-center',
      },
      enableSorting: false,
      enableHiding: true,
    },
    {
      id: 'load',
      accessorKey: 'liveUsage',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('channels.columns.load')} className='justify-center' />,
      cell: ({ row }) => <ChannelLimiterCell channel={row.original} />,
      meta: { className: 'w-36 min-w-36 text-center' },
      enableSorting: false,
      enableHiding: true,
    },
    {
      id: 'priority',
      accessorFn: (channel) => channelDisplayPriority(channel, tag).priority,
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('channels.columns.priority')} className='justify-center' />,
      cell: ({ row }) => <ChannelPriorityCell channel={row.original} tag={tag} canWrite={canWrite} />,
      meta: { className: 'w-24 min-w-24 text-center' },
      enableSorting: true,
      enableHiding: true,
    },
    {
      accessorKey: 'orderingWeight',
      header: ({ column }) => (
        <DataTableColumnHeader fitContent column={column} title={t('channels.columns.orderingWeight')} className='justify-center' />
      ),
      cell: ({ row }) => <ChannelRoutingValueCell channel={row.original} field='orderingWeight' canWrite={canWrite} />,
      meta: {
        className: 'w-28 min-w-28 text-center',
      },
      sortingFn: 'alphanumeric',
      enableSorting: true,
      enableHiding: true,
    },
    {
      id: 'upstreamBalance',
      accessorFn: (channel) => channel.upstreamState?.provider ?? '',
      header: ({ column }) => (
        <DataTableColumnHeader fitContent column={column} title={t('channels.columns.upstreamBalance')} className='justify-center' />
      ),
      cell: ({ row }) => <ChannelUpstreamBalanceCell channel={row.original} />,
      meta: { className: 'w-48 min-w-48 text-center' },
      enableSorting: false,
      enableHiding: true,
    },
    {
      id: 'todayUsage',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('channels.columns.todayUsage')} className='justify-center' />,
      cell: ({ row }) => <ChannelTodayUsageCell channel={row.original} />,
      meta: { className: 'w-32 min-w-32 text-center' },
      enableSorting: false,
      enableHiding: true,
    },
    {
      id: 'costMultiplier',
      accessorFn: (channel) => channel.settings?.modelPriceMultiplier ?? '1',
      header: ({ column }) => (
        <span title={t('channels.upstream.sortHint')}>
          <DataTableColumnHeader fitContent column={column} title={t('channels.columns.costMultiplier')} className='justify-center' />
        </span>
      ),
      cell: ({ row }) => <ChannelUpstreamMultiplierCell channel={row.original} canWrite={canWrite} />,
      meta: { className: 'w-40 min-w-40 text-center' },
      enableSorting: true,
      enableHiding: true,
    },
    {
      accessorKey: 'createdAt',
      header: ({ column }) => <DataTableColumnHeader fitContent column={column} title={t('common.columns.createdAt')} className='justify-center' />,
      cell: CreatedAtCell,
      meta: {
        className: 'w-28 min-w-28 text-center',
      },
      enableSorting: true,
      enableHiding: true,
    },
    ...(canWrite
      ? [
          {
            id: 'action',
            header: ({ column }: { column: any }) => (
              <DataTableColumnHeader fitContent column={column} title={t('common.columns.actions')} className='justify-center' />
            ),
            cell: ActionCell,
            meta: {
              className: 'w-44 min-w-44 text-center',
            },
            enableSorting: false,
            enableHiding: false,
          },
        ]
      : []),
  ];
};
