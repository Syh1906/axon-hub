import { useEffect, useMemo, useRef, useState } from 'react';
import { Download, Loader2 } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { downloadRanking, ExportProblem, fetchModelCount, loadedModelCount, maxLeaderboardExportRows, type ExportSelection } from '../data/export-ranking';

export function ExportRankingDialog({ disabled, getSelection, refresh }: {
  disabled: boolean; getSelection: () => ExportSelection | null; refresh: () => void;
}) {
  const { t } = useTranslation();
  const [selection, setSelection] = useState<ExportSelection | null>(null);
  const [all, setAll] = useState(true);
  const [top, setTop] = useState('20');
  const [details, setDetails] = useState(false);
  const [error, setError] = useState('');
  const [needsRefresh, setNeedsRefresh] = useState(false);
  const [busy, setBusy] = useState(false);
  const request = useRef<AbortController | null>(null);
  useEffect(() => () => request.current?.abort(), []);
  const n = Number(top);
  const valid = all || (Number.isSafeInteger(n) && n > 0);
  const count = selection && valid ? (all ? selection.count : Math.min(selection.count, n)) : 0;
  const localModels = useMemo(() => selection && details && count && count <= maxLeaderboardExportRows ? loadedModelCount(selection.visibleEntries, count) : undefined, [selection, details, count]);
  const remoteNeeded = !!selection && details && count > 0 && count <= maxLeaderboardExportRows && localModels === undefined;
  const [preview, setPreview] = useState<{ selection: ExportSelection; count: number; models?: number; problem?: Error }>();
  const remotePreview = remoteNeeded && preview?.selection === selection && preview?.count === count ? preview : undefined;
  const shouldFetch = remoteNeeded && !remotePreview;
  useEffect(() => {
    if (!shouldFetch || !selection) return;
    const controller = new AbortController();
    const timer = window.setTimeout(async () => {
      try {
        const models = await fetchModelCount(selection, count, controller.signal);
        if (!controller.signal.aborted) setPreview({ selection, count, models });
      } catch (e) {
        if (!controller.signal.aborted) setPreview({ selection, count, problem: e instanceof Error ? e : new Error('failed') });
      }
    }, 300);
    return () => { window.clearTimeout(timer); controller.abort(); };
  }, [selection, shouldFetch, count]);
  const models = localModels ?? remotePreview?.models;
  const previewError = remotePreview?.problem;
  const refreshRequired = needsRefresh || previewError?.message === 'refresh';
  const overLimit = count + (details ? models ?? 0 : 0) > maxLeaderboardExportRows;
  const blocked = !count || overLimit || busy || (details && models === undefined);
  const onOpenChange = (open: boolean) => {
    if (open) {
      setSelection(getSelection());
      setAll(true); setTop('20'); setDetails(false); setError(''); setNeedsRefresh(false);
    } else {
      request.current?.abort();
      request.current = null;
      setSelection(null);
      setPreview(undefined);
      setBusy(false);
    }
  };
  const submit = async () => {
    if (!selection || blocked || request.current || refreshRequired) return;
    const controller = new AbortController();
    request.current = controller;
    setBusy(true);
    setError('');
    try {
      const rowsLabel = all ? t('consumption.export.all') : t('consumption.export.topN', { count: n });
      await downloadRanking(selection, all ? undefined : n, details, controller.signal, selection.scope + ' · ' + rowsLabel);
      onOpenChange(false);
    } catch (e) {
      if (!controller.signal.aborted) {
        const code = e instanceof Error ? e.message : '';
        const known = ['refresh', 'forbidden', 'busy', 'limit'].includes(code) ? code : 'failed';
        setError(t(`consumption.export.errors.${known}`, { max: e instanceof ExportProblem ? e.max : undefined }));
        setNeedsRefresh(known === 'refresh');
      }
    } finally {
      if (request.current === controller) { request.current = null; setBusy(false); }
    }
  };

  return (
    <Dialog open={!!selection} onOpenChange={onOpenChange}>
      <DialogTrigger asChild><Button variant='outline' disabled={disabled}><Download />{t('consumption.export.title')}</Button></DialogTrigger>
      {selection && (
        <DialogContent className='sm:max-w-[470px]'>
          <DialogHeader>
            <DialogTitle>{t('consumption.export.title')}</DialogTitle>
            <DialogDescription className='mt-2 space-y-1' asChild>
              <div><p>{selection.scope}</p><p>{selection.dates}</p></div>
            </DialogDescription>
          </DialogHeader>
          <fieldset disabled={busy} className='space-y-3 border-t pt-4'>
            <legend className='sr-only'>{t('consumption.export.range')}</legend>
            <div className='text-sm font-medium' aria-hidden>{t('consumption.export.range')}</div>
            <label className='flex items-center gap-3 text-sm'>
              <input type='radio' name='export-rows' checked={all} onChange={() => setAll(true)} className='size-4 accent-primary' />
              {t('consumption.export.matches', { count: selection.count, entity: selection.entity })}
            </label>
            <div className='flex items-center gap-2 text-sm'>
              <label className='flex items-center gap-3'><input type='radio' name='export-rows' checked={!all} onChange={() => setAll(false)} className='size-4 accent-primary' />{t('consumption.export.top')}</label>
              <Input type='number' aria-label={t('consumption.export.limit')} className='h-8 w-20' min={1} step={1} disabled={all || busy} value={top} onChange={e => setTop(e.target.value)} />
              {t('consumption.export.unit')}
            </div>
            {selection.filter.dimension !== 'MODEL' && (
              <div className='pt-2'>
                <label className='flex items-center gap-3 text-sm'><Checkbox checked={details} disabled={busy} onCheckedChange={checked => setDetails(checked === true)} />{t('consumption.export.details')}</label>
                <p className='text-muted-foreground mt-1 ml-7 text-xs' role='status'>
                  {details && count > 0 && !previewError && !overLimit
                    ? (models === undefined ? t('consumption.export.counting') : t('consumption.export.counts', { count, models }))
                    : t('consumption.export.detailsHelp')}
                </p>
              </div>
            )}
          </fieldset>
          {overLimit && <p className='text-destructive text-sm' role='alert'>
            {t('consumption.export.errors.limit', { max: maxLeaderboardExportRows })}
          </p>}
          {previewError && <p className='text-destructive text-sm' role='alert'>
            {t(`consumption.export.errors.${['refresh', 'forbidden', 'busy', 'limit'].includes(previewError.message) ? previewError.message : 'failed'}`,
              { max: previewError instanceof ExportProblem ? previewError.max : undefined })}
          </p>}
          {error && !previewError && <p className='text-destructive text-sm' role='alert'>{error}</p>}
          <DialogFooter divided>
            <Button variant='outline' onClick={() => onOpenChange(false)}>{t('common.buttons.cancel')}</Button>
            {refreshRequired ? (
              <Button onClick={() => { onOpenChange(false); refresh(); }}>{t('consumption.export.refresh')}</Button>
            ) : previewError && !['limit', 'forbidden'].includes(previewError.message) ? (
              <Button onClick={() => setPreview(undefined)}>{t('common.buttons.retry')}</Button>
            ) : (
              <Button disabled={blocked} onClick={() => void submit()}>
                {busy ? <Loader2 className='animate-spin' /> : <Download />}
                {busy ? t('consumption.export.preparing') : t('consumption.export.download', { count, entity: selection.entity })}
              </Button>
            )}
          </DialogFooter>
        </DialogContent>
      )}
    </Dialog>
  );
}
