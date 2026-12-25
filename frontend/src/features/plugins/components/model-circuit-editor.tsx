import { useRef, useState, type ReactNode } from 'react';
import { IconChevronDown, IconChevronRight, IconPlus, IconRefresh, IconTrash, IconUpload, IconX } from '@tabler/icons-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { TagsInput } from '@/components/ui/tags-input';
import { cn } from '@/lib/utils';
import {
  checkRoutes, circuitSettings, emptyLane, emptyRoute, importCircuitRoutes, laneFields, parameters, readCircuitDraft,
  type CircuitRoute,
} from '../data/model-circuits';
import { useModelCircuits, useUpdatePluginSettings, type Plugin } from '../data/plugins';

interface CircuitProps {
  plugin: Plugin;
  owner: boolean;
  onCancel: () => void;
}

export function CircuitDetails({ plugin, owner, onCancel, children }: CircuitProps & { children: ReactNode }) {
  const { t } = useTranslation();
  const [tab, setTab] = useState('circuits');
  return (
    <Tabs value={tab} onValueChange={setTab} className='min-h-0 flex-1 gap-0'>
      <TabsList className='mx-5 my-2 shrink-0'>
        <TabsTrigger value='overview'>{t('plugins.circuit.overview')}</TabsTrigger>
        <TabsTrigger value='circuits'>{t('plugins.circuit.title')}</TabsTrigger>
      </TabsList>
      <TabsContent className='flex min-h-0 flex-col' value='overview'>{children}</TabsContent>
      <TabsContent value='circuits' forceMount className='flex min-h-0 flex-col data-[state=inactive]:hidden'>
        <CircuitEditor key={JSON.stringify([plugin.version, plugin.config])} plugin={plugin} owner={owner}
          onCancel={onCancel} visible={tab === 'circuits'} />
      </TabsContent>
    </Tabs>
  );
}

function StatusList({ plugin }: { plugin: Plugin }) {
  const { t, i18n } = useTranslation();
  const active = plugin.runtimeStatus === 'active';
  const query = useModelCircuits(plugin.id, active);
  return (
    <section className='space-y-2'>
      <div className='flex items-center justify-between'>
        <h3 className='text-sm font-semibold'>{t('plugins.circuit.status')}</h3>
        {active && (
          <div className='text-muted-foreground flex items-center gap-2 text-xs'>
            {query.dataUpdatedAt > 0 && new Date(query.dataUpdatedAt).toLocaleTimeString(i18n.language)}
            <Button type='button' variant='ghost' size='sm' className='text-foreground h-7' disabled={query.isFetching}
              onClick={() => query.refetch()}>
              <IconRefresh className={cn('size-4', query.isFetching && 'animate-spin')} />
              {t('plugins.circuit.refresh')}
            </Button>
          </div>
        )}
      </div>
      {!active ? (
        <p className='text-muted-foreground text-xs'>{plugin.runtimeError || t('plugins.circuit.inactive')}</p>
      ) : query.isLoading ? (
        <p className='text-muted-foreground text-xs'>{t('plugins.loading')}</p>
      ) : query.isError || !query.data?.length ? (
        <p role='alert' className='text-destructive text-xs'>{t('plugins.circuit.unavailable')}</p>
      ) : (
        <div className='max-h-40 divide-y overflow-y-auto rounded-xl border'>
          {query.data.map((row) => {
            const remaining = row.retryAt && Math.ceil((Date.parse(row.retryAt) - query.dataUpdatedAt) / 60000);
            const label = row.phase === 'open' && remaining && remaining > 0
              ? t('plugins.circuit.remaining', { minutes: remaining })
              : t(`plugins.circuit.${row.phase}`);
            const model = `${row.requestModel} / ${row.primaryModel}`;
            return (
              <div key={JSON.stringify([row.requestModel, row.primaryModel])}
                className='grid min-h-10 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-2 px-3 py-1 text-xs sm:grid-cols-3'>
                <span className='truncate font-medium sm:text-sm' title={model}>{model}</span>
                <span className='text-muted-foreground'>{t('plugins.circuit.failures', { count: row.failures })}</span>
                <span className='col-span-2 flex items-center gap-1.5 sm:col-span-1'>
                  <span className={cn('size-2 shrink-0 rounded-full', row.phase === 'normal' ? 'bg-emerald-500' : 'bg-amber-500')} />
                  {label}
                </span>
              </div>
            );
          })}
        </div>
      )}
    </section>
  );
}

function CircuitEditor({ plugin, owner, onCancel, visible }: CircuitProps & { visible: boolean }) {
  const { t } = useTranslation();
  const save = useUpdatePluginSettings();
  const upload = useRef<HTMLInputElement>(null);
  const [draft, setDraft] = useState(() => {
    try {
      return readCircuitDraft(plugin);
    } catch {
      return null;
    }
  });
  const [importing, setImporting] = useState(false);
  const [revision, setRevision] = useState(0);
  const busy = importing || save.isPending;
  if (!draft) return <p role='alert' className='text-destructive p-5 text-sm'>{t('plugins.circuit.invalidStored')}</p>;

  const importFile = async (file: File) => {
    setImporting(true);
    try {
      const imported = importCircuitRoutes(await file.text());
      const error = checkRoutes(imported.routes);
      if (error) return toast.error(t(`plugins.circuit.${error}`));
      setDraft({ ...draft, routes: imported.routes });
      setRevision((value) => value + 1);
      toast.info(t(imported.stateDir ? 'plugins.circuit.ignorePath' : 'plugins.circuit.imported'));
    } catch {
      toast.error(t('plugins.circuit.invalidImport'));
    } finally {
      setImporting(false);
    }
  };

  return (
    <form className='flex min-h-0 flex-1 flex-col' onSubmit={(event) => {
      event.preventDefault();
      if (!owner || busy) return;
      const error = checkRoutes(draft.routes);
      if (error) return toast.error(t(`plugins.circuit.${error}`));
      save.mutate({ id: plugin.id, priority: plugin.priority, config: circuitSettings(draft) });
    }}>
      <div className='min-h-0 flex-1 space-y-4 overflow-y-auto px-5 pt-1 pb-4'>
        {visible && <StatusList plugin={plugin} />}
        <fieldset className='grid min-w-0 grid-cols-3 gap-3' disabled={!owner || busy}>
          {parameters.map((key) => {
            const field = plugin.configFields.find((item) => item.name === key);
            return (
              <label className='flex min-w-0 flex-col justify-between gap-1 text-xs font-medium' key={key}>
                {t(`plugins.circuit.${key}`)}
                <Input className='h-8 px-2' type='number' required min={field?.minimum ?? 1} max={field?.maximum ?? undefined}
                  value={draft[key]} onChange={(event) => setDraft({ ...draft, [key]: event.target.value })} />
              </label>
            );
          })}
        </fieldset>
        <div className='flex flex-wrap items-center gap-2'>
          <h3 className='mr-auto text-sm font-semibold'>{t('plugins.circuit.rules')}</h3>
          {owner && (
            <>
              <input ref={upload} type='file' hidden accept='.json,application/json' onChange={(event) => {
                const file = event.target.files?.[0];
                event.target.value = '';
                if (file) void importFile(file);
              }} />
              <Button type='button' variant='outline' size='sm' disabled={busy} onClick={() => upload.current?.click()}>
                <IconUpload />{t('plugins.circuit.import')}
              </Button>
              <Button type='button' variant='outline' size='sm' disabled={busy}
                onClick={() => setDraft({ ...draft, routes: [emptyRoute(), ...draft.routes] })}>
                <IconPlus />{t('plugins.circuit.add')}
              </Button>
            </>
          )}
        </div>
        <div className='space-y-2' key={revision}>
          {!draft.routes.length && <p className='text-muted-foreground text-sm'>{t('plugins.circuit.empty')}</p>}
          {draft.routes.map((rule, index) => (
            <RuleEditor key={draft.routes.length - index} rule={rule} initialOpen={index === 0} disabled={!owner || busy}
              onChange={(next) => setDraft({ ...draft, routes: draft.routes.map((item, i) => i === index ? next : item) })}
              remove={() => {
                setDraft({ ...draft, routes: draft.routes.filter((_, i) => i !== index) });
                setRevision((value) => value + 1);
              }} />
          ))}
        </div>
      </div>
      <div className='flex shrink-0 items-center gap-2 border-t px-5 py-3'>
        <p className='text-muted-foreground mr-auto text-xs'>{t('plugins.circuit.shared')}</p>
        {owner && (
          <>
            <Button type='button' variant='outline' disabled={busy} onClick={onCancel}>{t('plugins.cancel')}</Button>
            <Button type='submit' disabled={busy || !draft.routes.length}>
              {t(save.isPending ? 'plugins.config.saving' : 'plugins.config.save')}
            </Button>
          </>
        )}
      </div>
    </form>
  );
}

function RuleEditor({ rule, initialOpen, disabled, onChange, remove }: {
  rule: CircuitRoute;
  initialOpen: boolean;
  disabled: boolean;
  onChange: (next: CircuitRoute) => void;
  remove: () => void;
}) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(initialOpen);
  return (
    <section className='rounded-xl border p-3'>
      <div className='flex items-center gap-2'>
        <Button type='button' variant='ghost' size='icon' className='size-6 shrink-0' aria-expanded={open}
          aria-label={t('plugins.circuit.toggle')} onClick={() => setOpen(!open)}>
          {open ? <IconChevronDown /> : <IconChevronRight />}
        </Button>
        <Input className='h-8 min-w-0 flex-1 border-transparent px-1 font-semibold shadow-none hover:border-input'
          aria-label={t('plugins.circuit.model')} placeholder={t('plugins.circuit.model')} disabled={disabled}
          value={rule.model} onChange={(event) => onChange({ ...rule, model: event.target.value })} />
        <Select disabled={disabled} value={rule.nativeRetries ? 'native' : 'tiered'}
          onValueChange={(value) => onChange({ ...rule, nativeRetries: value === 'native' })}>
          <SelectTrigger size='sm' className='px-2 text-xs' aria-label={t('plugins.circuit.mode')}><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value='tiered'>{t('plugins.circuit.tiered')}</SelectItem>
            <SelectItem value='native'>{t('plugins.circuit.native')}</SelectItem>
          </SelectContent>
        </Select>
        {!disabled && (
          <Button type='button' variant='outline' size='icon' className='text-destructive size-8 shrink-0'
            aria-label={t('plugins.circuit.remove')} onClick={remove}><IconTrash /></Button>
        )}
      </div>
      {open && (
        <fieldset className='mt-2 min-w-0 space-y-2' disabled={disabled}>
          {(['primary', 'fallback'] as const).map((key) => (
            <div key={key} className='grid grid-cols-[5rem_minmax(0,1fr)] items-center gap-1 text-xs font-medium'>
              <span>{t(`plugins.circuit.${key}`)}</span>
              <TagsInput aria-label={t(`plugins.circuit.${key}`)} className='min-h-8 px-2 py-1 [&>div]:max-w-full [&_span]:break-all'
                placeholder={t('plugins.circuit.tag')} value={rule[key]} onChange={(tags) => onChange({ ...rule, [key]: tags })} />
            </div>
          ))}
          {rule.lanes.map((lane, index) => (
            <div key={index} className='flex items-end gap-2'>
              {laneFields.map((key) => (
                <label key={key} className='min-w-0 flex-1 space-y-1 text-xs font-medium'>
                  <span className={index ? 'sr-only' : 'block'}>{t(`plugins.circuit.${key}`)}</span>
                  <Input type='number' className='h-8 px-2' min={1} max={Number.MAX_SAFE_INTEGER} value={lane[key] || ''}
                    onChange={(event) => onChange({
                      ...rule, lanes: rule.lanes.map((item, i) => i === index ? { ...lane, [key]: Number(event.target.value) } : item),
                    })} />
                </label>
              ))}
              {!disabled && (index === 0 ? (
                <Button type='button' size='icon' variant='outline' className='size-8 shrink-0' aria-label={t('plugins.circuit.addLane')}
                  onClick={() => onChange({ ...rule, lanes: [...rule.lanes, emptyLane()] })}><IconPlus /></Button>
              ) : (
                <Button type='button' size='icon' variant='ghost' className='size-8 shrink-0' aria-label={t('plugins.circuit.removeLane')}
                  onClick={() => onChange({ ...rule, lanes: rule.lanes.filter((_, i) => i !== index) })}><IconX /></Button>
              ))}
            </div>
          ))}
        </fieldset>
      )}
    </section>
  );
}
