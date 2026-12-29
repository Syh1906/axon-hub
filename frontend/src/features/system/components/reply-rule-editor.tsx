import { useState } from 'react';
import { z } from 'zod';
import { useTranslation } from 'react-i18next';
import { formatInlineError } from '@/lib/error-parser';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { Textarea } from '@/components/ui/textarea';
import {
  fields,
  noticeSample,
  stages,
  testReplyRules,
  type Action,
  type Condition,
  type ReplyRule,
  type ReplyConfig,
  type SampleResult,
} from '../data/reply-rules';

const conditionSchema = z
  .object({
    field: z.enum(fields),
    path: z.string().optional(),
    match: z.enum(['exact', 'prefix', 'contains', 'regex']),
    value: z.string(),
  })
  .strict();
const actionSchema = z
  .object({
    kind: z.enum(['log', 'error', 'replace', 'drop']),
    status: z.number().int().optional(),
    code: z.string().optional(),
    message: z.string().optional(),
    retry: z.boolean().optional(),
    body: z.record(z.string(), z.unknown()).optional(),
  })
  .strict();
const schema = z
  .object({
    name: z.string(),
    enabled: z.boolean(),
    priority: z.number().int(),
    stage: z.enum(stages),
    any: z.boolean().optional(),
    normalize: z.boolean().optional(),
    prefixes: z.array(z.string()).optional(),
    rejectIncomplete: z.boolean().optional(),
    conditions: z.array(conditionSchema),
    actions: z.array(actionSchema),
  })
  .strict();

export function RuleSelect<T extends string>({
  label,
  value,
  values,
  group,
  onChange,
}: {
  label: string;
  value: T;
  values: readonly T[];
  group: string;
  onChange: (value: T) => void;
}) {
  const { t } = useTranslation();
  return (
    <label className='grid gap-1.5 text-sm'>
      <span>{label}</span>
      <select
        className='border-input bg-background h-9 min-w-0 rounded-md border px-2'
        value={value}
        onChange={(e) => onChange(e.target.value as T)}
      >
        {values.map((v) => (
          <option key={v} value={v}>
            {t('replyRules.' + group + '.' + v)}
          </option>
        ))}
      </select>
    </label>
  );
}

type Props = {
  initial: ReplyRule;
  scope: string;
  onClose: () => void;
  onSave: (rule: ReplyRule) => Promise<void>;
  testConfig: (draft: ReplyRule) => ReplyConfig;
};
export function ReplyRuleEditor({ initial, scope, onClose, onSave, testConfig }: Props) {
  const { t } = useTranslation();
  const tr = (key: string) => t('replyRules.' + key);
  const [rule, setRule] = useState(initial);
  const [tab, setTab] = useState('logic');
  const [advanced, setAdvanced] = useState(false);
  const [json, setJson] = useState('');
  const [sample, setSample] = useState(JSON.stringify(noticeSample, null, 2));
  const [error, setError] = useState('');
  const [result, setResult] = useState<SampleResult | null>(null);
  const [busy, setBusy] = useState(false);
  const update = (patch: Partial<ReplyRule>) => {
    setRule({ ...rule, ...patch });
    setResult(null);
    setError('');
  };
  function condition(i: number, patch: Partial<Condition>) {
    update({ conditions: rule.conditions.map((v, j) => (j === i ? { ...v, ...patch } : v)) });
  }
  function action(i: number, patch: Partial<Action>) {
    update({ actions: rule.actions.map((v, j) => (j === i ? { ...v, ...patch } : v)) });
  }
  function current() {
    return advanced
      ? schema.parse(JSON.parse(json))
      : {
          ...rule,
          prefixes: rule.stage === 'first' ? rule.prefixes?.filter((p) => p.trim()) : undefined,
          rejectIncomplete:
            rule.stage === 'first' && rule.prefixes?.some((p) => p.trim()) && rule.actions.at(-1)?.kind === 'error'
              ? rule.rejectIncomplete
              : undefined,
        };
  }
  function switchMode() {
    try {
      if (advanced) setRule(current());
      else setJson(JSON.stringify(current(), null, 2));
      setAdvanced(!advanced);
      setError('');
    } catch (e) {
      setError(String(e));
    }
  }
  async function run(save: boolean) {
    setError('');
    setBusy(true);
    setResult(null);
    try {
      const draft = current();
      if (save) {
        await onSave(draft);
        onClose();
        return;
      }
      let input: Record<string, unknown> = { stage: draft.stage };
      let parsed: unknown;
      try {
        parsed = JSON.parse(sample);
      } catch {
        parsed = undefined;
      }
      if (parsed === undefined) {
        input.text = sample;
        input.error = sample;
      } else if (parsed && typeof parsed === 'object' && 'stage' in parsed) {
        input = parsed as Record<string, unknown>;
      } else {
        input.body = parsed;
      }
      setResult(await testReplyRules(testConfig(draft), input));
    } catch (e) {
      const isLocalValidation = e instanceof SyntaxError || e instanceof z.ZodError;
      if (isLocalValidation) {
        setError(e.message);
      } else {
        setError(formatInlineError(e, 'common.errors.somethingWentWrong'));
      }
    } finally {
      setBusy(false);
    }
  }
  const chooseTab = (next: string) => {
    if (advanced && next !== 'logic') {
      try {
        setRule(current());
        setAdvanced(false);
      } catch (e) {
        setError(String(e));
        return false;
      }
    }
    setTab(next);
    setResult(null);
    return true;
  };
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !busy) onClose();
      }}
    >
      <DialogContent className='flex flex-col overflow-hidden sm:max-w-3xl'>
        <DialogHeader>
          <DialogTitle>{tr('edit')}</DialogTitle>
          <DialogDescription>
            {scope} · {rule.name}
          </DialogDescription>
        </DialogHeader>
        <Tabs value={tab} onValueChange={chooseTab}>
          <TabsList>
            {['basic', 'logic', 'test'].map((v) => (
              <TabsTrigger key={v} value={v}>
                {tr('tabs.' + v)}
              </TabsTrigger>
            ))}
          </TabsList>
        </Tabs>
        <div className='min-h-0 overflow-y-auto px-1 pb-1'>
          {tab === 'basic' && (
            <div className='grid gap-4'>
              <label className='grid gap-1.5'>
                {tr('name')}
                <Input value={rule.name} onChange={(e) => update({ name: e.target.value })} />
              </label>
              <label className='grid gap-1.5'>
                {tr('priority')}
                <Input type='number' value={rule.priority} onChange={(e) => update({ priority: Number(e.target.value) })} />
              </label>
              <label className='flex items-center gap-2'>
                <input type='checkbox' checked={rule.enabled} onChange={(e) => update({ enabled: e.target.checked })} />
                {tr('enabled')}
              </label>
            </div>
          )}
          {tab === 'logic' && (
            <div className='grid gap-4'>
              <div className='flex items-center justify-between gap-3'>
                <span className='text-sm font-medium'>{advanced ? tr('json') : tr('form')}</span>
                <Button size='sm' variant='outline' onClick={switchMode}>
                  {advanced ? tr('form') : tr('json')}
                </Button>
              </div>
              {advanced ? (
                <label className='grid gap-2 text-sm'>
                  {tr('json')}
                  <Textarea
                    className='min-h-80 font-mono text-xs'
                    value={json}
                    onChange={(e) => {
                      setJson(e.target.value);
                      setResult(null);
                    }}
                  />
                </label>
              ) : (
                <>
                  <div className='grid gap-3 sm:grid-cols-2'>
                    <RuleSelect
                      label={tr('stage')}
                      value={rule.stage}
                      values={stages}
                      group='stage'
                      onChange={(stage) => update({ stage })}
                    />
                    <RuleSelect
                      label={tr('conditions')}
                      value={rule.any ? 'any' : 'all'}
                      values={['all', 'any']}
                      group='logic'
                      onChange={(v) => update({ any: v === 'any' })}
                    />
                  </div>
                  <label className='flex items-center gap-2 text-sm'>
                    <input type='checkbox' checked={!!rule.normalize} onChange={(e) => update({ normalize: e.target.checked })} />
                    {tr('normalize')}
                  </label>
                  {rule.stage === 'first' && (
                    <label className='grid gap-1.5 text-sm'>
                      {tr('prefixes')}
                      <Textarea
                        rows={2}
                        value={rule.prefixes?.join('\n') ?? ''}
                        onChange={(e) => update({ prefixes: e.target.value.split('\n') })}
                      />
                    </label>
                  )}
                  {rule.stage === 'first' && rule.prefixes?.some((p) => p.trim()) && rule.actions.at(-1)?.kind === 'error' && (
                    <label className='flex gap-2 text-sm'>
                      <input
                        type='checkbox'
                        checked={!!rule.rejectIncomplete}
                        onChange={(e) => update({ rejectIncomplete: e.target.checked })}
                      />
                      {tr('rejectIncomplete')}
                    </label>
                  )}
                  {rule.conditions.map((c, i) => (
                    <div className='grid items-end gap-2 rounded-md border p-3 sm:grid-cols-[1fr_1fr_2fr_auto]' key={i}>
                      <RuleSelect
                        label={tr('field')}
                        value={c.field}
                        values={fields}
                        group='field'
                        onChange={(field) => condition(i, { field })}
                      />
                      <RuleSelect
                        label={tr('match')}
                        value={c.match}
                        values={['contains', 'exact', 'prefix', 'regex']}
                        group='match'
                        onChange={(match) => condition(i, { match })}
                      />
                      <div className='grid gap-1.5'>
                        {(c.field === 'header' || c.field === 'json') && (
                          <Input
                            aria-label={tr('path')}
                            placeholder={tr('path')}
                            value={c.path ?? ''}
                            onChange={(e) => condition(i, { path: e.target.value })}
                          />
                        )}
                        <Input
                          aria-label={tr('value')}
                          placeholder={tr('value')}
                          value={c.value}
                          onChange={(e) => condition(i, { value: e.target.value })}
                        />
                      </div>
                      <Button
                        size='sm'
                        variant='ghost'
                        disabled={rule.conditions.length === 1}
                        onClick={() => update({ conditions: rule.conditions.filter((_, j) => i !== j) })}
                      >
                        {tr('remove')}
                      </Button>
                    </div>
                  ))}
                  <Button
                    className='justify-self-start'
                    size='sm'
                    variant='outline'
                    onClick={() => update({ conditions: [...rule.conditions, { field: 'text', match: 'contains', value: '' }] })}
                  >
                    {tr('addCondition')}
                  </Button>
                  <Label>{tr('actions')}</Label>
                  {rule.actions.map((a, i) => (
                    <div key={i} className='grid gap-3 rounded-md border p-3'>
                      <div className='flex flex-wrap items-end gap-2'>
                        <RuleSelect
                          label={tr('action')}
                          value={a.kind}
                          values={rule.stage === 'event' ? ['log', 'error', 'drop', 'replace'] : ['log', 'error']}
                          group='action'
                          onChange={(kind) =>
                            action(i, {
                              kind,
                              status: kind === 'error' ? 502 : undefined,
                              message: kind === 'error' ? tr('safeMessage') : '',
                            })
                          }
                        />
                        {i > 0 && (
                          <Button
                            size='sm'
                            variant='ghost'
                            onClick={() => {
                              const arr = [...rule.actions];
                              [arr[i - 1], arr[i]] = [arr[i], arr[i - 1]];
                              update({ actions: arr });
                            }}
                          >
                            {tr('moveUp')}
                          </Button>
                        )}
                        <Button
                          size='sm'
                          variant='ghost'
                          disabled={rule.actions.length === 1}
                          onClick={() => update({ actions: rule.actions.filter((_, j) => j !== i) })}
                        >
                          {tr('remove')}
                        </Button>
                      </div>
                      {a.kind === 'error' && (
                        <div className='grid gap-3 sm:grid-cols-2'>
                          <label className='grid gap-1 text-sm'>
                            {tr('status')}
                            <Input
                              type='number'
                              min={400}
                              max={599}
                              value={a.status ?? 502}
                              onChange={(e) => action(i, { status: Number(e.target.value) })}
                            />
                          </label>
                          <label className='grid gap-1 text-sm'>
                            {tr('code')}
                            <Input value={a.code ?? ''} onChange={(e) => action(i, { code: e.target.value })} />
                          </label>
                        </div>
                      )}
                      {(a.kind === 'error' || a.kind === 'replace') && (
                        <label className='grid gap-1 text-sm'>
                          {tr('message')}
                          <Input value={a.message ?? ''} onChange={(e) => action(i, { message: e.target.value })} />
                        </label>
                      )}
                      {a.kind === 'error' && rule.stage !== 'event' && rule.stage !== 'final' && (
                        <label className='flex gap-2 text-sm'>
                          <input type='checkbox' checked={!!a.retry} onChange={(e) => action(i, { retry: e.target.checked })} />
                          {tr('retry')}
                        </label>
                      )}
                    </div>
                  ))}
                  <Button
                    size='sm'
                    className='justify-self-start'
                    variant='outline'
                    onClick={() => update({ actions: [{ kind: 'log' }, ...rule.actions] })}
                  >
                    {tr('addAction')}
                  </Button>
                </>
              )}
            </div>
          )}
          {tab === 'test' && (
            <div className='grid gap-3'>
              <label className='grid gap-2 text-sm'>
                {tr('sample')}
                <Textarea
                  className='min-h-40 font-mono text-xs'
                  value={sample}
                  onChange={(e) => {
                    setSample(e.target.value);
                    setResult(null);
                  }}
                />
              </label>
              <p className='text-muted-foreground text-xs'>{tr('sampleHint')}</p>
              <Button disabled={busy} className='justify-self-start' variant='outline' onClick={() => void run(false)}>
                {tr('run')}
              </Button>
              {result && (
                <div role='status' className='grid gap-1 rounded-md border p-3 text-sm'>
                  <strong>{result.matched.length ? tr('matched') : tr('unmatched')}</strong>
                  {result.matched.join(' → ')}
                  {result.terminal && (
                    <span>
                      {tr('action.' + result.terminal.kind)} · {result.terminal.status} {result.terminal.message}
                    </span>
                  )}
                  {result.terminal?.body && <pre className='overflow-auto'>{JSON.stringify(result.terminal.body, null, 2)}</pre>}
                </div>
              )}
            </div>
          )}
        </div>
        {error && (
          <p role='alert' className='text-destructive text-sm break-words'>
            {error}
          </p>
        )}
        <DialogFooter pinned divided>
          {tab !== 'test' && (
            <Button
              className='sm:mr-auto'
              disabled={busy}
              variant='outline'
              onClick={() => {
                if (chooseTab('test')) void run(false);
              }}
            >
              {tr('run')}
            </Button>
          )}
          <Button disabled={busy} variant='outline' onClick={onClose}>
            {t('common.buttons.cancel')}
          </Button>
          <Button disabled={busy} onClick={() => void run(true)}>
            {tr('saveRule')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
