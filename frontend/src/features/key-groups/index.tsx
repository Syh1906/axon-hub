import { Fragment, useEffect, useState } from 'react';
import { Link } from '@tanstack/react-router';
import { BarChart3, ChevronDown, ChevronRight, MoreHorizontal, Percent, Plus, Puzzle, RefreshCw, Settings2, Trash2, Wallet } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { formatInlineError } from '@/lib/error-parser';
import { useSelectedProjectId } from '@/stores/projectStore';
import { currencyFractionDigits } from '@/utils/currency-display';
import { useCurrencyDisplayDecimals } from '@/hooks/use-currency-display';
import { useDebounce } from '@/hooks/use-debounce';
import { usePermissions } from '@/hooks/usePermissions';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { DropdownMenu, DropdownMenuContent, DropdownMenuTrigger, DropdownMenuItem, DropdownMenuGroup } from '@/components/ui/dropdown-menu';
import { Input } from '@/components/ui/input';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { ExpandableTableRow } from '@/components/expandable-table-row';
import { Header } from '@/components/layout/header';
import { Main } from '@/components/layout/main';
import { ApiKeysDialogs } from '@/features/apikeys/components/apikeys-dialogs';
import { DeleteKeysDialog, type DeleteKeyTarget } from '@/features/apikeys/components/delete-keys-dialog';
import { ApiKeysProvider, useApiKeysContext } from '@/features/apikeys/context/apikeys-context';
import { canManageApiKey } from '@/features/apikeys/data/permissions';
import type { ApiKey } from '@/features/apikeys/data/schema';
import { ChannelRateDialog } from './channel-rate-dialog';
import { BudgetDialog } from '@/features/budgets/budget-dialog';
import { useGeneralSettings } from '@/features/system/data/system';
import { usePluginUIEntries } from '@/features/plugins/data/plugin-ui';
import { GroupActionDialog, GroupActionPopover, type GroupSelection } from '@/features/plugins/components/group-action-dialog';
import { GroupValue } from '@/features/plugins/components/group-report';
import { resolvePluginTitle } from '@/features/plugins/plugin-ui';
import { CreateDialog } from './create-dialog';
import { useManagedGroups, useManagementAPI, type Group, type Member } from './data';
import { DefaultPageSize } from './default-page-size';
import { Choice, periods } from './editors';
import { ManageDialog, type Selection } from './manage-dialog';
import { Members } from './members';
import { MoveDialog } from './move-dialog';
import { GROUP_PAGE_SIZES, readDefaultGroupPageSize } from './page-size';
import { subscribePendingRecovery } from './pending';
import { GroupQuickEdit, GroupToggle } from './quick-edit';
import { PendingRecovery } from './submission';

function GroupPage() {
  const project = useSelectedProjectId();
  const { t, i18n } = useTranslation();
  const { openDialog } = useApiKeysContext();
  const currencyDisplayDecimals = useCurrencyDisplayDecimals();
  const [rateGroup,setRateGroup]=useState<Group|null>(null);
  const { apiKeyPermissions, user } = usePermissions();
  const writable = apiKeyPermissions.canWrite;
  const { data: settings } = useGeneralSettings();
  const api = useManagementAPI();
  const [search, setSearch] = useState('');
  const debounced = useDebounce(search, 300);
  const [status, setStatus] = useState('all');
  const [descending, setDescending] = useState(true);
  const [offset, setOffset] = useState(0);
  const [defaultLimit, setDefaultLimit] = useState(readDefaultGroupPageSize);
  const [limit, setLimit] = useState(defaultLimit);
  const pageSizes = [...new Set([...GROUP_PAGE_SIZES, defaultLimit])].sort((a, b) => a - b);
  function changePageSize(size: number) {
    setLimit(size);
    setOffset(0);
  }
  const query = useManagedGroups(debounced, status, offset, limit, descending);
  useEffect(() => {
    // Removing the last matching key can also remove its group from a search.
    if (!query.isFetching && !query.isPlaceholderData && query.data && offset > 0 && offset >= query.data.total) {
      setOffset(Math.max(0, Math.ceil(query.data.total / limit) - 1) * limit);
    }
  }, [query.data?.total, query.isFetching, query.isPlaceholderData, offset, limit]);
  const [expanded, setExpanded] = useState<Set<number>>(new Set());
  const [mode, setMode] = useState('normal');
  const [selectedGroups, setSelectedGroups] = useState<Map<number, Group>>(new Map());
  const catalog = usePluginUIEntries(writable);
  const actions = writable && !catalog.isError ? catalog.data?.pluginUIEntries.actions.filter(a => a.slot === 'key-group.actions') ?? [] : [];
  const report = query.data?.pluginColumns;
  const columns = report?.blocks.flatMap(block => block.fields.map((field, index) => ({
    key: block.pluginID + ':' + field.key,
    field, block, index,
    action: actions.find(a => a.pluginID === block.pluginID && a.key === field.key && a.effect.type === 'popover'),
  }))) ?? [];
  const menuActions = actions.filter(action => !columns.some(column => column.action === action));
  const [pluginSelection, setPluginSelection] = useState<GroupSelection | null>(null);
  const active = pluginSelection && actions.some(a => a.pluginID === pluginSelection.action.pluginID &&
    a.key === pluginSelection.action.key && a.revision === pluginSelection.action.revision);
  useEffect(() => {
    if (pluginSelection && !active) setPluginSelection(null);
  }, [pluginSelection, active]);
  const [selectedKeys, setSelectedKeys] = useState<Map<string, Member>>(new Map());
  const [create, setCreate] = useState<{ kind: 'group' | 'groups' | 'key' | 'keys'; ids?: number[] } | null>(null);
  const [edit, setEdit] = useState<Selection | null>(null);
  const [budget, setBudget] = useState<Group | null>(null);
  const [move, setMove] = useState<Group | null>(null);
  const [deleting, setDeleting] = useState<(DeleteKeyTarget & Pick<Member, 'type' | 'userID'>)[] | null>(null);
  const [recoveryVersion, setRecoveryVersion] = useState(0);
  const deferRecovery = () => setRecoveryVersion((value) => value + 1);
  useEffect(() => subscribePendingRecovery(() => setRecoveryVersion((value) => value + 1)), []);
  const groups = query.data?.items ?? [];
  const allGroupsCollapsed = !expanded.has(0) && groups.every((g) => !expanded.has(g.id));
  const selectedCount = mode === 'group' ? selectedGroups.size : selectedKeys.size;
  function changeMode(next: string) {
    setMode(next);
    setSelectedGroups(new Map());
    setSelectedKeys(new Map());
  }
  function toggle(id: number) {
    setExpanded((old) => {
      const next = new Set(old);
      next.has(id) ? next.delete(id) : next.add(id);
      return next;
    });
  }
  function selectGroups(items: Group[], checked: boolean) {
    setSelectedGroups((old) => {
      const next = new Map(old);
      items.forEach((g) => (checked ? next.set(g.id, g) : next.delete(g.id)));
      return next;
    });
  }
  function selectKeys(items: Member[], checked: boolean) {
    setSelectedKeys((old) => {
      const next = new Map(old);
      items.forEach((k) => {
        if (checked) {
          if (canManageApiKey(k, user, writable)) next.set(k.id, k);
        } else {
          next.delete(k.id);
        }
      });
      return next;
    });
  }
  useEffect(() => {
    setSelectedKeys((old) => {
      if (old.size === 0) return old;
      const anyInvalid = [...old.values()].some((k) => !canManageApiKey(k, user, writable));
      return anyInvalid ? new Map() : old;
    });
  }, [user, writable]);
  useEffect(() => {
    let invalidated = false;
    if (deleting && !deleting.every((k) => canManageApiKey(k, user, writable))) {
      setDeleting(null);
      invalidated = true;
    }
    if (edit && edit.kind === 'key' && !edit.items.every((k) => canManageApiKey(k, user, writable))) {
      setEdit(null);
      invalidated = true;
    }
    if (invalidated) {
      toast.error(t('apikeys.delete.errors.selectionChanged'));
    }
  }, [deleting, edit, user, writable, t]);
  function requireManageableKeys(): Member[] | null {
    const items = [...selectedKeys.values()];
    if (items.length === 0) return null;
    if (!items.every((k) => canManageApiKey(k, user, writable))) {
      setSelectedKeys(new Map());
      toast.error(t('apikeys.delete.errors.selectionChanged'));
      return null;
    }
    return items;
  }
  const currency = (value: string) =>
    t('currencies.format', {
      val: Number(value),
      currency: settings?.currencyCode || 'USD',
      locale: i18n.language.startsWith('zh') ? 'zh-CN' : 'en-US',
      ...currencyFractionDigits(currencyDisplayDecimals, 2, 8),
    });
  const child = (id: number) => (
    <Members
      key={id}
      groupRef={id}
      selecting={mode === 'key'}
      selected={selectedKeys}
      onSelect={selectKeys}
      writable={writable}
      onAdd={() => setCreate({ kind: 'key', ids: [id] })}
      onDeferred={deferRecovery}
      onProfile={(member) =>
        openDialog('profiles', {
          id: member.id,
          name: member.name,
          displayName: id > 0 ? `${groups.find((group) => group.id === id)?.name ?? ''} · ${member.name}` : member.name,
        } as ApiKey)
      }
      onDelete={(member) =>
        setDeleting([
          { ...member, displayName: id > 0 ? `${groups.find((group) => group.id === id)?.name ?? ''} · ${member.name}` : member.name },
        ])
      }
      onMove={
        id > 0
          ? () => {
              const group = groups.find((g) => g.id === id);
              if (group) setMove(group);
            }
          : undefined
      }
    />
  );
  return (
    <>
      <Header className='h-auto min-h-16 shrink-0'>
        <div className='flex min-w-0 flex-1 flex-wrap items-center justify-between gap-3'>
          <div>
            <h2 className='text-xl font-bold tracking-tight'>{t('kg.title')}</h2>
            <p className='text-muted-foreground text-sm'>{t('kg.description')}</p>
          </div>
          {writable && (
            <div className='flex flex-wrap gap-2'>
              <Button size='sm' variant='outline' onClick={() => setCreate({ kind: 'keys' })}>
                {t('kg.batchKeys')}
              </Button>
              <Button size='sm' variant='outline' onClick={() => setCreate({ kind: 'groups' })}>
                {t('kg.batchGroups')}
              </Button>
              <Button size='sm' onClick={() => setCreate({ kind: 'group' })}>
                <Plus />
                {t('kg.createGroup')}
              </Button>
            </div>
          )}
        </div>
      </Header>
      <Main fixed>
        <div className='flex min-h-0 flex-1 flex-col gap-3'>
          {!create && !edit && !move && <PendingRecovery key={recoveryVersion} initiallyClosed={recoveryVersion > 0} />}
          <div className='flex flex-wrap items-center gap-2'>
            <Input
              className='w-full sm:max-w-sm'
              placeholder={t('kg.search')}
              aria-label={t('kg.search')}
              value={search}
              onChange={(e) => {
                setSearch(e.target.value);
                setOffset(0);
              }}
            />
            <div className='w-40'>
              <Choice
                label={t('kg.status')}
                value={status}
                onChange={(v) => {
                  setStatus(v);
                  setOffset(0);
                }}
                options={['all', 'enabled', 'disabled', 'expired', 'exhausted'].map((s) => ({ value: s, label: t('kg.' + s) }))}
              />
            </div>
            <Button
              variant='outline'
              size='sm'
              onClick={() => {
                setDescending((v) => !v);
                setOffset(0);
              }}
            >
              {t('kg.createdAt')} {descending ? '↓' : '↑'}
            </Button>
            {writable && mode === 'normal' && (
              <Button size='sm' variant='outline' onClick={() => changeMode('group')}>
                {t('kg.batchManage')}
              </Button>
            )}
            <div className='ml-auto flex flex-wrap gap-2'>
              <DefaultPageSize
                onApply={(size) => {
                  setDefaultLimit(size);
                  changePageSize(size);
                }}
              />
              <Button
                variant='outline'
                size='sm'
                onClick={() => setExpanded(allGroupsCollapsed ? new Set([0, ...groups.map((g) => g.id)]) : new Set())}
              >
                {t(allGroupsCollapsed ? 'kg.expand' : 'kg.collapse')}
              </Button>
              <Button variant='outline' size='icon' aria-label={t('kg.reload')} onClick={() => api.refresh()}>
                <RefreshCw className='size-4' />
              </Button>
            </div>
          </div>
          {writable && mode !== 'normal' && (
            <div className='bg-muted/20 flex flex-wrap items-center gap-3 rounded-lg border px-3 py-2'>
              <span className='text-sm'>{t('kg.manageObject')}</span>
              <Tabs value={mode} onValueChange={changeMode}>
                <TabsList>
                  <TabsTrigger value='group'>{t('kg.groups')}</TabsTrigger>
                  <TabsTrigger value='key'>{t('kg.keys')}</TabsTrigger>
                </TabsList>
              </Tabs>
              <span className='text-sm'>{t('kg.selected', { count: selectedCount })}</span>
              <Button
                size='sm'
                variant='outline'
                disabled={!selectedCount}
                onClick={() => {
                  if (mode === 'group') {
                    setEdit({ kind: 'group', items: [...selectedGroups.values()] });
                    return;
                  }
                  const items = requireManageableKeys();
                  if (items) setEdit({ kind: 'key', items });
                }}
              >
                <Settings2 className='size-4' />
                {t('kg.editSettings')}
              </Button>
              {mode === 'group' && (
                <Button
                  size='sm'
                  variant='outline'
                  disabled={!selectedGroups.size}
                  onClick={() => setCreate({ kind: 'keys', ids: [...selectedGroups.keys()] })}
                >
                  {t('kg.addKey')}
                </Button>
              )}
              {mode === 'group' && actions.filter(a => a.supportsBatch).map(action => (
                <Button key={action.pluginID + ':' + action.key} size='sm' variant='outline'
                  disabled={!selectedGroups.size || !query.data}
                  onClick={() => setPluginSelection({ action, ids: [...selectedGroups.keys()], batch: true })}>
                  <Puzzle className='size-4' />
                  {resolvePluginTitle(action.title, i18n.language, action.key)}
                </Button>
              ))}
              {mode === 'key' && (
                <Button
                  size='sm'
                  variant='outline'
                  className='text-destructive'
                  disabled={!selectedKeys.size}
                  onClick={() => {
                    const items = requireManageableKeys();
                    if (!items) return;
                    setDeleting(
                      items.map((member) => {
                        const group = groups.find((item) => item.id === member.groupRef);
                        return { ...member, displayName: group ? `${group.name} · ${member.name}` : member.name };
                      })
                    );
                  }}
                >
                  <Trash2 className='size-4' />
                  {t('apikeys.delete.selected')}
                </Button>
              )}
              <Button
                size='sm'
                variant='ghost'
                onClick={() => {
                  setSelectedGroups(new Map());
                  setSelectedKeys(new Map());
                }}
              >
                {t('kg.clearSelection')}
              </Button>
              <Button className='ml-auto' size='sm' variant='outline' onClick={() => changeMode('normal')}>
                {t('kg.exitBatch')}
              </Button>
            </div>
          )}
          {query.error && (
            <div role='alert' className='text-destructive'>
              {formatInlineError(query.error, 'common.errors.loadFailed')}
              <Button variant='outline' onClick={() => query.refetch()}>
                {t('kg.reload')}
              </Button>
            </div>
          )}
          {report?.unavailable && <p role='alert'>{t('plugins.groups.unavailable')}</p>}
          <div className='min-h-0 flex-1 overflow-auto rounded-xl border'>
            <Table className='min-w-[1216px]'>
              <TableHeader>
                <TableRow className='bg-muted/50'>
                  <TableHead className='w-10'>
                    {mode === 'group' && (
                      <Checkbox
                        aria-label={t('kg.selectPage')}
                        checked={groups.length > 0 && groups.every((g) => selectedGroups.has(g.id))}
                        onCheckedChange={(v) => selectGroups(groups, !!v)}
                      />
                    )}
                  </TableHead>
                  <TableHead className='w-56'>{t('kg.groupNote')}</TableHead>
                  <TableHead>{t('kg.keys')}</TableHead>
                  <TableHead>{t('budgets.expiry')}</TableHead>
                  {periods.map((p) => (
                    <TableHead key={p} className='text-center'>
                      {t('budgets.periods.' + p)}
                    </TableHead>
                  ))}
                  <TableHead className='text-center'>{t('budgets.fixed')}</TableHead>
                  {columns.map(({ key, field }) => (
                    <TableHead key={key} className='max-w-48 truncate text-center'>
                      {resolvePluginTitle(field.title, i18n.language, field.key)}
                    </TableHead>
                  ))}
                  <TableHead className='text-right'>{t('kg.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {query.isPending && (
                  <TableRow>
                    <TableCell colSpan={11 + columns.length} className='py-12 text-center'>
                      {t('kg.loading')}
                    </TableCell>
                  </TableRow>
                )}
                {groups.map((g, rowIndex) => {
                  const state = !g.enabled
                    ? 'disabled'
                    : g.budget.expired
                      ? 'expired'
                      : g.budget.spendable != null && Number(g.budget.spendable) === 0
                        ? 'exhausted'
                        : 'enabled';
                  return (
                    <Fragment key={g.id}>
                      <ExpandableTableRow
                        data-testid='key-group-row'
                        expanded={expanded.has(g.id)}
                        onToggle={() => toggle(g.id)}
                        className={expanded.has(g.id) ? 'bg-muted/20' : undefined}
                      >
                        <TableCell>
                          {mode === 'group' ? (
                            <Checkbox
                              aria-label={g.name}
                              checked={selectedGroups.has(g.id)}
                              onCheckedChange={(v) => selectGroups([g], !!v)}
                            />
                          ) : (
                            <Button
                              size='icon'
                              variant='ghost'
                              aria-label={t(expanded.has(g.id) ? 'kg.collapseGroup' : 'kg.expandGroup', { name: g.name })}
                              aria-expanded={expanded.has(g.id)}
                              onClick={() => toggle(g.id)}
                            >
                              {expanded.has(g.id) ? <ChevronDown className='size-4' /> : <ChevronRight className='size-4' />}
                            </Button>
                          )}
                        </TableCell>
                        <TableCell>
                          <div className='flex max-w-60 flex-col items-start'>
                            <GroupQuickEdit onDeferred={deferRecovery} group={g} kind='name' disabled={!writable}>
                              <span className='truncate font-semibold' title={g.name}>
                                {g.name}
                              </span>
                              {state !== 'enabled' && <Badge variant='outline'>{t('kg.' + state)}</Badge>}
                            </GroupQuickEdit>
                            <GroupQuickEdit onDeferred={deferRecovery} group={g} kind='note' disabled={!writable}>
                              <span className='text-muted-foreground truncate text-xs' title={g.note}>
                                {g.note || t('kg.quick.optionalNote')}
                              </span>
                            </GroupQuickEdit>
                          </div>
                        </TableCell>
                        <TableCell>{g.keyCount}</TableCell>
                        <TableCell>
                          <GroupQuickEdit onDeferred={deferRecovery} group={g} kind='expiry' disabled={!writable}>
                            {g.budget.expiresAt ? (
                              <span className='flex flex-col'>
                                <span>
                                  {new Intl.DateTimeFormat(i18n.language, {
                                    timeZone: g.budget.timezone,
                                    year: 'numeric',
                                    month: '2-digit',
                                    day: '2-digit',
                                  }).format(new Date(g.budget.expiresAt))}
                                </span>
                                <span className={g.budget.expired ? 'text-destructive text-xs' : 'text-muted-foreground text-xs'}>
                                  {g.budget.expired
                                    ? t('kg.expired')
                                    : t('kg.quick.remaining', {
                                        count: Math.max(
                                          0,
                                          Math.ceil((Date.parse(g.budget.expiresAt) - Date.parse(g.budget.serverTime)) / 86400000)
                                        ),
                                      })}
                                </span>
                              </span>
                            ) : (
                              t('budgets.neverExpires')
                            )}
                          </GroupQuickEdit>
                        </TableCell>
                        {periods.map((p) => {
                          const w = g.budget.windows.find((w) => w.period === p);
                          return (
                            <TableCell key={p} className='text-center'>
                              <GroupQuickEdit onDeferred={deferRecovery} group={g} kind={p} disabled={!writable}>
                                {w && Number(w.limit) > 0 ? (
                                  <span>
                                    {currency(w.available)}
                                    <span className='text-muted-foreground block'>/ {currency(w.limit)}{w.temporaryUntil && <span title={t('kg.quick.temporary')}> +{currency(w.temporaryAmount)}</span>}</span>
                                  </span>
                                ) : (
                                  t('budgets.notConfigured')
                                )}
                              </GroupQuickEdit>
                            </TableCell>
                          );
                        })}
                        <TableCell className='text-center tabular-nums'>
                          <GroupQuickEdit onDeferred={deferRecovery} group={g} kind='fixed' disabled={!writable}>
                            {g.budget.fixedAvailable == null ? (
                              <span className='text-muted-foreground'>{t('budgets.fixedUnset')}</span>
                            ) : (
                              <span className='font-semibold'>{currency(g.budget.fixedAvailable)}</span>
                            )}
                          </GroupQuickEdit>
                        </TableCell>
                        {columns.map(({ key, field, block, index, action }) => {
                          const value = block.rows?.[rowIndex]?.[index];
                          if (value === undefined) {
                            return (
                              <TableCell key={key} className='text-muted-foreground text-center'>
                                {t('plugins.groups.rowUnavailable')}
                              </TableCell>
                            );
                          }
                          const content = value === null ? (
                            <span className='text-muted-foreground'>{t('budgets.fixedUnset')}</span>
                          ) : (
                            <span className='block max-w-48 truncate font-semibold'>
                              <GroupValue value={value} currency={report?.currency ?? settings?.currencyCode ?? 'USD'} type={field.type} decimals={currencyDisplayDecimals} />
                            </span>
                          );
                          return (
                            <TableCell key={key} className='text-center tabular-nums'>
                              {action && project ? (
                                <GroupActionPopover key={action.revision} action={action} project={project} group={g}>
                                  {content}
                                </GroupActionPopover>
                              ) : content}
                            </TableCell>
                          );
                        })}
                        <TableCell>
                          <div className='flex items-center justify-end gap-1'>
                            <GroupToggle group={g} disabled={!writable} />
                            <Button size='sm' variant='outline' asChild>
                              <Link
                                to='/self-usage'
                                search={{ groupRef: g.id, projectId: project! }}
                                target='_blank'
                                rel='noopener noreferrer'
                                title={t('kg.usageHint')}
                              >
                                <BarChart3 className='size-4' />
                                {t('kg.usage')}
                              </Link>
                            </Button>
                            <Button
                              size='sm'
                              variant='outline'
                              disabled={!writable}
                              aria-label={t('kg.addKey') + ' ' + g.name}
                              onClick={() => setCreate({ kind: 'key', ids: [g.id] })}
                            >
                              <Plus className='size-4' />
                            </Button>
                            <DropdownMenu modal={false}>
                              <DropdownMenuTrigger asChild>
                                <Button size='icon' variant='ghost' aria-label={t('kg.settings') + ' ' + g.name}>
                                  <MoreHorizontal className='size-4' />
                                </Button>
                              </DropdownMenuTrigger>
                              <DropdownMenuContent align='end'>
                                <DropdownMenuGroup>
                                  {apiKeyPermissions.canEditChannelRates && (
                                    <DropdownMenuItem onSelect={() => setRateGroup(g)}>
                                      <Percent aria-hidden='true' />
                                      {t('kg.rate.menu')}
                                    </DropdownMenuItem>
                                  )}
                                  <DropdownMenuItem onSelect={() => setBudget(g)}>
                                    <Wallet aria-hidden='true' />
                                    {t('kg.quick.advanced')}
                                  </DropdownMenuItem>
                                  <DropdownMenuItem disabled={!writable} onSelect={() => setEdit({ kind: 'group', items: [g] })}>
                                    <Settings2 aria-hidden='true' />
                                    {t('kg.editSettings')}
                                  </DropdownMenuItem>
                                  {menuActions.map(action => (
                                    <DropdownMenuItem key={action.pluginID + ':' + action.key}
                                      onSelect={() => setPluginSelection({ action, ids: [g.id], batch: false })}>
                                      <Puzzle aria-hidden='true' />
                                      {resolvePluginTitle(action.title, i18n.language, action.key)}
                                      <Badge variant='secondary' className='ml-auto'>{t('plugins.groups.badge')}</Badge>
                                    </DropdownMenuItem>
                                  ))}
                                </DropdownMenuGroup>
                              </DropdownMenuContent>
                            </DropdownMenu>
                          </div>
                        </TableCell>
                      </ExpandableTableRow>
                      {expanded.has(g.id) && (
                        <TableRow className='hover:bg-transparent'>
                          <TableCell colSpan={11 + columns.length} className='max-w-0 p-0'>
                            {child(g.id)}
                          </TableCell>
                        </TableRow>
                      )}
                    </Fragment>
                  );
                })}
                <ExpandableTableRow expanded={expanded.has(0)} onToggle={() => toggle(0)}>
                  <TableCell>
                    <Button
                      size='icon'
                      variant='ghost'
                      aria-label={t(expanded.has(0) ? 'kg.collapseGroup' : 'kg.expandGroup', { name: t('kg.ungrouped') })}
                      aria-expanded={expanded.has(0)}
                      onClick={() => toggle(0)}
                    >
                      {expanded.has(0) ? <ChevronDown className='size-4' /> : <ChevronRight className='size-4' />}
                    </Button>
                  </TableCell>
                  <TableCell>
                    <button type='button' aria-expanded={expanded.has(0)} onClick={() => toggle(0)} className='font-semibold'>
                      {t('kg.ungrouped')}
                    </button>
                    <p className='text-muted-foreground text-xs'>{t('kg.ungroupedHelp')}</p>
                  </TableCell>
                  <TableCell>{query.data?.ungroupedCount ?? 0}</TableCell>
                  <TableCell colSpan={7 + columns.length} className='text-muted-foreground text-center'>
                    —
                  </TableCell>
                  <TableCell className='text-right'>
                    <Button size='sm' variant='outline' className='mr-1' asChild>
                      <Link to='/self-usage' search={{ groupRef: 0, projectId: project! }} target='_blank' rel='noopener noreferrer'>
                        <BarChart3 className='size-4' />
                        {t('kg.usage')}
                      </Link>
                    </Button>
                    <Button
                      size='sm'
                      variant='outline'
                      disabled={!writable}
                      onClick={() => {
                        changeMode('key');
                        setExpanded(new Set([0]));
                      }}
                    >
                      {t('kg.organize')}
                    </Button>
                  </TableCell>
                </ExpandableTableRow>
                {expanded.has(0) && (
                  <TableRow>
                    <TableCell colSpan={11 + columns.length} className='max-w-0 p-0'>
                      {child(0)}
                    </TableCell>
                  </TableRow>
                )}
              </TableBody>
            </Table>
          </div>
          <div className='flex flex-wrap items-center justify-between gap-3 text-sm'>
            <span className='text-muted-foreground'>
              {t('kg.total', { count: query.data?.total ?? 0 })} · {t('kg.availableLimit', { currency: settings?.currencyCode || 'USD' })}
            </span>
            <div className='flex items-center gap-2'>
              <div className='w-20'>
                <Choice
                  label={t('kg.pageSize')}
                  value={String(limit)}
                  onChange={(v) => changePageSize(Number(v))}
                  options={pageSizes.map((n) => ({ value: String(n), label: String(n) }))}
                />
              </div>
              <Button size='sm' variant='outline' disabled={!offset} onClick={() => setOffset((n) => Math.max(0, n - limit))}>
                {t('kg.previous')}
              </Button>
              <span>{Math.floor(offset / limit) + 1}</span>
              <Button
                size='sm'
                variant='outline'
                disabled={offset + limit >= (query.data?.total ?? 0)}
                onClick={() => setOffset((n) => n + limit)}
              >
                {t('kg.next')}
              </Button>
            </div>
          </div>
        </div>
      </Main>
      {active && pluginSelection && project && (
        <GroupActionDialog selection={pluginSelection} project={project} onClose={() => setPluginSelection(null)}
          onSaved={ids => setSelectedGroups(previous => {
            const next = new Map(previous);
            ids.forEach(id => next.delete(id));
            return next;
          })} />
      )}
      {create && <CreateDialog kind={create.kind} initialGroups={create.ids} onClose={() => setCreate(null)} />}
      {edit && (
        <ManageDialog
          selection={edit}
          onClose={() => {
            setEdit(null);
            setSelectedGroups(new Map());
            setSelectedKeys(new Map());
          }}
        />
      )}
      {rateGroup && writable && apiKeyPermissions.canEditChannelRates && (
        <ChannelRateDialog target={{ groupID: rateGroup.id, name: rateGroup.name }} onClose={() => setRateGroup(null)} />
      )}
      {budget && (
        <BudgetDialog
          target={{ kind: 'group', ownerID: budget.id, name: budget.name }}
          onClose={() => {
            setBudget(null);
            api.refresh();
          }}
        />
      )}
      <ApiKeysDialogs />
      {deleting && (
        <DeleteKeysDialog
          keys={deleting}
          open
          onOpenChange={(open) => !open && setDeleting(null)}
          onDeleted={() => {
            setDeleting(null);
            setSelectedKeys((previous) => {
              const next = new Map(previous);
              deleting.forEach((key) => next.delete(key.id));
              return next;
            });
          }}
        />
      )}
      {move && <MoveDialog group={move} onClose={() => setMove(null)} />}
    </>
  );
}
export default function KeyGroups() {
  const project = useSelectedProjectId();
  const { user } = usePermissions();
  return (
    <ApiKeysProvider key={`${user?.id}:${project}`}>
      <GroupPage />
    </ApiKeysProvider>
  );
}
