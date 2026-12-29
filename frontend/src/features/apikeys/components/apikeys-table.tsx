import React, { useState, useMemo, useEffect } from 'react';
import { ColumnDef, ColumnFiltersState, RowData, RowSelectionState, SortingState, VisibilityState, flexRender, getCoreRowModel, getFacetedRowModel, getFacetedUniqueValues, useReactTable } from '@tanstack/react-table';
import { IconX, IconUserOff, IconArchive, IconCheck, IconTrash } from '@tabler/icons-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import type { DateTimeRangeValue } from '@/utils/date-range';
import { usePermissions } from '@/hooks/usePermissions';
import { Button } from '@/components/ui/button';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { TableSkeleton } from '@/components/ui/table-skeleton';
import { ServerSidePagination } from '@/components/server-side-pagination';
import { useApiKeysContext } from '../context/apikeys-context';
import { areBulkTargetsManageable, canManageApiKey } from '../data/permissions';
import { ApiKey, ApiKeyConnection } from '../data/schema';
import { DataTableToolbar } from './data-table-toolbar';

declare module '@tanstack/react-table' {
  // eslint-disable-next-line @typescript-eslint/no-unused-vars
  interface ColumnMeta<TData extends RowData, TValue> {
    className: string;
  }
}

interface DataTableProps {
  columns: ColumnDef<ApiKey>[];
  data: ApiKey[];
  loading: boolean;
  pageInfo?: ApiKeyConnection['pageInfo'];
  pageSize: number;
  totalCount?: number;
  searchFilter: string;
  statusFilter: string[];
  userFilter: string[];
  dateRange?: DateTimeRangeValue;
  sorting: SortingState;
  onNextPage: () => void;
  onPreviousPage: () => void;
  onPageSizeChange: (pageSize: number) => void;
  onSearchFilterChange: (value: string) => void;
  onStatusFilterChange: (value: string[]) => void;
  onUserFilterChange: (value: string[]) => void;
  onDateRangeChange: (value: DateTimeRangeValue | undefined) => void;
  onSortingChange: (updater: SortingState | ((previous: SortingState) => SortingState)) => void;
  onResetFilters?: () => void;
  canWrite?: boolean;
  canViewCreators?: boolean;
}

export function ApiKeysTable({
  columns,
  data,
  loading,
  pageInfo,
  pageSize,
  totalCount,
  searchFilter,
  statusFilter,
  userFilter,
  dateRange,
  sorting,
  onNextPage,
  onPreviousPage,
  onPageSizeChange,
  onSearchFilterChange,
  onStatusFilterChange,
  onUserFilterChange,
  onDateRangeChange,
  onSortingChange,
  onResetFilters,
  canWrite = true,
  canViewCreators = false,
}: DataTableProps) {
  const { t } = useTranslation();
  const {
    setResetRowSelection,
    setLiveApiKeys,
    bulkActionTargets,
    isDialogOpen,
    openDialog,
    closeDialog,
  } = useApiKeysContext();

  useEffect(() => {
    setLiveApiKeys(data);
  }, [data, setLiveApiKeys]);
  const [rowSelection, setRowSelection] = useState<RowSelectionState>({});
  const [columnVisibility, setColumnVisibility] = useState<VisibilityState>({ creator: false });
  const [columnFilters, setColumnFilters] = useState<ColumnFiltersState>([]);

  useEffect(() => {
    const resetFn = () => {
      setRowSelection({});
    };
    setResetRowSelection(resetFn);
  }, [setResetRowSelection]);

  React.useEffect(() => {
    const newFilters: ColumnFiltersState = [];
    if (searchFilter) {
      // Use 'name' column for the search filter display
      newFilters.push({ id: 'name', value: searchFilter });
    }
    if (statusFilter.length > 0) {
      newFilters.push({ id: 'status', value: statusFilter });
    }
    if (userFilter.length > 0) {
      newFilters.push({ id: 'creator', value: userFilter });
    }
    setColumnFilters(newFilters);
  }, [searchFilter, statusFilter, userFilter]);

  const handleColumnFiltersChange = (updater: ColumnFiltersState | ((prev: ColumnFiltersState) => ColumnFiltersState)) => {
    const newFilters = typeof updater === 'function' ? updater(columnFilters) : updater;
    setColumnFilters(newFilters);

    const nameFilterValue = newFilters.find((f) => f.id === 'name')?.value;
    const statusFilterValue = newFilters.find((f) => f.id === 'status')?.value;
    const userFilterValue = newFilters.find((f) => f.id === 'creator')?.value;

    // The search filter is represented by the 'name' column in the table
    const newSearchFilter = typeof nameFilterValue === 'string' ? nameFilterValue : '';
    if (newSearchFilter !== searchFilter) {
      onSearchFilterChange(newSearchFilter);
    }

    const newStatusFilter = Array.isArray(statusFilterValue) ? statusFilterValue : [];
    if (JSON.stringify(newStatusFilter.sort()) !== JSON.stringify(statusFilter.sort())) {
      onStatusFilterChange(newStatusFilter);
    }

    const newUserFilter = Array.isArray(userFilterValue) ? userFilterValue : [];
    if (JSON.stringify(newUserFilter.sort()) !== JSON.stringify(userFilter.sort())) {
      onUserFilterChange(newUserFilter);
    }
  };

  const { user: currentUser } = usePermissions();
  const table = useReactTable({
    data,
    columns,
    state: {
      sorting,
      columnVisibility,
      rowSelection,
      columnFilters,
    },
    enableRowSelection: (row) => canManageApiKey(row.original, currentUser, canWrite),
    onRowSelectionChange: setRowSelection,
    onSortingChange,
    onColumnFiltersChange: handleColumnFiltersChange,
    onColumnVisibilityChange: setColumnVisibility,
    getCoreRowModel: getCoreRowModel(),
    manualPagination: true,
    manualFiltering: true,
    manualSorting: true,
    getFacetedRowModel: getFacetedRowModel(),
    getFacetedUniqueValues: getFacetedUniqueValues(),
    getRowId: (row) => row.id,
  });

  const filteredSelectedRows = useMemo(() => table.getFilteredSelectedRowModel().rows, [table, rowSelection, data]);

  const selectedCount = filteredSelectedRows.length;

  // Clear rowSelection when data or permissions change and any selected row is
  // missing or no longer manageable (TanStack Table does not purge existing
  // rowSelection entries when enableRowSelection changes).
  useEffect(() => {
    const selectedIds = Object.keys(rowSelection).filter((id) => rowSelection[id]);
    if (selectedIds.length === 0) return;
    if (data.length === 0) {
      setRowSelection({});
      return;
    }
    const byId = new Map(data.map((apiKey) => [apiKey.id, apiKey]));
    const anyInvalid = selectedIds.some((id) => {
      const row = byId.get(id);
      return !row || !canManageApiKey(row, currentUser, canWrite);
    });
    if (anyInvalid) {
      setRowSelection({});
    }
  }, [data, rowSelection, currentUser, canWrite]);

  // If a bulk confirmation dialog is open and live data or permissions invalidate
  // any frozen target, explicitly close the dialog and notify the user so the
  // dialog flag can never linger and reopen later on a different selection.
  useEffect(() => {
    const activeBulkType = (['bulkDisable', 'bulkEnable', 'bulkArchive', 'bulkDelete'] as const).find(
      (type) => isDialogOpen[type]
    );
    if (!activeBulkType || bulkActionTargets.length === 0) return;
    if (!areBulkTargetsManageable(bulkActionTargets, data, currentUser, canWrite)) {
      setRowSelection({});
      closeDialog(activeBulkType);
      toast.error(t('apikeys.delete.errors.selectionChanged'));
    }
  }, [data, bulkActionTargets, isDialogOpen, currentUser, canWrite, closeDialog, t]);

  const openBulkAction = (type: 'bulkDisable' | 'bulkEnable' | 'bulkArchive' | 'bulkDelete') => {
    const currentRows = filteredSelectedRows.map((row) => row.original as ApiKey);
    if (currentRows.length === 0) return;
    const allManageable = currentRows.every((apiKey) => canManageApiKey(apiKey, currentUser, canWrite));
    if (!allManageable) {
      setRowSelection({});
      toast.error(t('apikeys.delete.errors.selectionChanged'));
      return;
    }
    openDialog(type, currentRows);
  };

  return (
    <div className='flex min-h-0 flex-1 flex-col overflow-hidden'>
      <DataTableToolbar
        table={table}
        dateRange={dateRange}
        onDateRangeChange={onDateRangeChange}
        onResetFilters={onResetFilters}
        canViewCreators={canViewCreators}
      />
      <div data-testid='api-keys-table-scroll' className='shadow-soft relative mt-4 min-h-0 flex-1 overflow-auto rounded-2xl border border-[var(--table-border)]'>
        <Table className='border-separate border-spacing-0 rounded-2xl bg-[var(--table-background)]'>
          <TableHeader className='sticky top-0 z-20 bg-[var(--table-header)] shadow-sm'>
            {table.getHeaderGroups().map((headerGroup) => (
              <TableRow key={headerGroup.id} className='group/row border-0'>
                {headerGroup.headers.map((header) => {
                  return (
                    <TableHead
                      key={header.id}
                      colSpan={header.colSpan}
                      className={`${header.column.columnDef.meta?.className ?? ''} text-muted-foreground border-0 text-xs font-semibold tracking-wider uppercase`}
                    >
                      {header.isPlaceholder ? null : flexRender(header.column.columnDef.header, header.getContext())}
                    </TableHead>
                  );
                })}
              </TableRow>
            ))}
          </TableHeader>
          <TableBody className='space-y-1 !bg-[var(--table-background)] p-2'>
            {loading ? (
              <TableSkeleton rows={pageSize} columns={columns.length} />
            ) : table.getRowModel().rows?.length ? (
              table.getRowModel().rows.map((row) => (
                <TableRow
                  key={row.id}
                  data-state={row.getIsSelected() && 'selected'}
                  className='group/row table-row-hover rounded-xl border-0 !bg-[var(--table-background)] transition-all duration-200 ease-in-out'
                >
                  {row.getVisibleCells().map((cell) => (
                    <TableCell key={cell.id} className={`${cell.column.columnDef.meta?.className ?? ''} border-0 bg-inherit px-4 py-3`}>
                      {flexRender(cell.column.columnDef.cell, cell.getContext())}
                    </TableCell>
                  ))}
                </TableRow>
              ))
            ) : (
              <TableRow className='!bg-[var(--table-background)]'>
                <TableCell colSpan={columns.length} className='h-24 !bg-[var(--table-background)] text-center'>
                  {t('common.noData')}
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </div>
      <div data-testid='api-keys-pagination' className='mt-4 flex-shrink-0'>
        <ServerSidePagination
          pageInfo={pageInfo}
          pageSize={pageSize}
          dataLength={data.length}
          totalCount={totalCount}
          selectedRows={Object.keys(rowSelection).length}
          onNextPage={onNextPage}
          onPreviousPage={onPreviousPage}
          onPageSizeChange={onPageSizeChange}
        />
      </div>
      {/* Floating Bulk Actions Bar */}
      {selectedCount > 0 && canWrite && (
        <div className='fixed bottom-6 left-1/2 z-50 -translate-x-1/2'>
          <div className='bg-background flex items-center gap-2 rounded-lg border px-4 py-2 shadow-lg'>
            <Button variant='ghost' size='icon' className='h-8 w-8' onClick={() => setRowSelection({})}>
              <IconX className='h-4 w-4' />
            </Button>
            <div className='flex items-center gap-1.5 px-2'>
              <span className='bg-primary text-primary-foreground flex h-6 min-w-6 items-center justify-center rounded px-1.5 text-xs font-medium'>
                {selectedCount}
              </span>
              <span className='text-muted-foreground text-sm'>{t('common.selected')}</span>
            </div>
            <div className='bg-border mx-2 h-6 w-px' />
            <Button
              variant='ghost'
              size='icon'
              className='text-destructive h-8 w-8 hover:bg-red-100 hover:text-red-700'
              onClick={() => openBulkAction('bulkDisable')}
              title={t('common.buttons.disable')}
            >
              <IconUserOff className='h-4 w-4' />
            </Button>
            <Button
              variant='ghost'
              size='icon'
              className='h-8 w-8 text-green-600 hover:bg-green-100 hover:text-green-700'
              onClick={() => openBulkAction('bulkEnable')}
              title={t('common.buttons.enable')}
            >
              <IconCheck className='h-4 w-4' />
            </Button>
            <Button
              variant='ghost'
              size='icon'
              className='h-8 w-8 text-orange-600 hover:bg-orange-100 hover:text-orange-700'
              onClick={() => openBulkAction('bulkArchive')}
              title={t('common.buttons.archive')}
            >
              <IconArchive className='h-4 w-4' />
            </Button>
            <Button
              variant='ghost'
              size='icon'
              className='text-destructive h-8 w-8 hover:bg-red-100 hover:text-red-700'
              onClick={() => openBulkAction('bulkDelete')}
              title={t('apikeys.delete.confirm')}
              aria-label={t('apikeys.delete.confirm')}
            >
              <IconTrash className='h-4 w-4' />
            </Button>
          </div>
        </div>
      )}
    </div>
  );
}
