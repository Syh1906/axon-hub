import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { formatInlineError, notifyGraphQLError } from '@/lib/error-parser';
import { extractNumberID } from '@/lib/utils';
import { usePermissions } from '@/hooks/usePermissions';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { useAllChannelSummarys } from '@/features/channels/data/channels';
import { newRule, useReplyRules, useSaveReplyRules, type ReplyConfig, type ReplyRule } from '../data/reply-rules';
import { ReplyRuleEditor, RuleSelect } from './reply-rule-editor';

type Scope = { channelID?: string; channelName?: string };
function RuleList({ channelID, channelName }: Scope) {
  const { t } = useTranslation();
  const tr = (key: string) => t('replyRules.' + key);
  const { hasSystemScope } = usePermissions();
  const writable = hasSystemScope(channelID ? 'write_channels' : 'write_settings');
  const global = useReplyRules();
  const local = useReplyRules(channelID);
  const save = useSaveReplyRules(channelID);
  const [editor, setEditor] = useState<{ index: number; rule: ReplyRule } | null>(null);
  const [limits, setLimits] = useState<Pick<ReplyConfig, 'maxBytes' | 'waitMs' | 'onLimit'> | null>(null);
  const data = local.data;
  if (local.isError || global.isError) {
    const loadErrorText = formatInlineError(local.error ?? global.error, 'common.errors.loadFailed');
    return loadErrorText ? <p role='alert'>{loadErrorText}</p> : null;
  }
  if (!data || !global.data) return <p role='status'>{t('common.loading')}</p>;
  const inherited = channelID && global.data.mode !== 'off' ? (global.data.rules ?? []) : [];
  const own = data.rules ?? [];
  const scope = channelID ? `${channelName} #${extractNumberID(channelID)}` : tr('global');
  const entries = [
    ...own.map((rule, index) => ({ rule, index, scope, active: data.mode === 'custom' })),
    ...inherited.map((rule) => ({ rule, index: -1, scope: tr('global'), active: data.mode !== 'off' })),
  ].sort((a, b) => a.rule.priority - b.rule.priority);
  const saveConfig = async (next: ReplyConfig) => {
    await save.mutateAsync(next);
    toast.success(tr('saved'));
  };
  const saveInline = (next: ReplyConfig) => {
    void saveConfig(next).catch((error) => {
      notifyGraphQLError(error);
    });
  };
  const withDraft = (draft: ReplyRule) => {
    const rules = [...own];
    const i = editor?.index ?? -1;
    if (i < 0) rules.push(draft);
    else rules[i] = draft;
    return { ...data, mode: data.mode === 'inherit' ? ('custom' as const) : data.mode, rules };
  };
  const addRule = (preset: boolean) =>
    setEditor({ index: -1, rule: newRule(tr(preset ? 'presetName' : 'new'), tr('safeMessage'), preset) });
  return (
    <section className='grid min-w-0 gap-4'>
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <h3 className='text-lg font-semibold'>{scope}</h3>
        {writable && (
          <div className='flex flex-wrap gap-2'>
            <Button size='sm' variant='outline' onClick={() => addRule(true)}>
              {tr('addPreset')}
            </Button>
            <Button size='sm' onClick={() => addRule(false)}>
              {tr('addRule')}
            </Button>
          </div>
        )}
      </div>
      <fieldset disabled={!writable || save.isPending} className='max-w-sm'>
        <RuleSelect
          label={tr('mode')}
          value={data.mode}
          values={channelID ? ['inherit', 'custom', 'off'] : ['custom', 'off']}
          group='mode'
          onChange={(mode) => saveInline({ ...data, mode })}
        />
      </fieldset>
      {channelID && <p className='text-muted-foreground text-sm'>{tr('inheritHint')}</p>}
      <div className='overflow-x-auto rounded-md border'>
        <table className='w-full text-left text-sm'>
          <thead className='bg-muted/40'>
            <tr>
              {['name', 'scope', 'stage', 'priority', 'enabled', 'actions', 'manage'].map((k) => (
                <th key={k} className='px-3 py-2 font-medium whitespace-nowrap'>
                  {tr(k)}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {entries.map(({ rule, index, scope: source, active }, i) => (
              <tr key={i} className='border-t'>
                <td className='px-3 py-2 font-medium'>{rule.name}</td>
                <td className='px-3 py-2'>{source}</td>
                <td className='px-3 py-2'>{tr('stage.' + rule.stage)}</td>
                <td className='px-3 py-2'>{rule.priority}</td>
                <td className='px-3 py-2'>{active && rule.enabled ? tr('yes') : tr('no')}</td>
                <td className='px-3 py-2'>{rule.actions.map((a) => tr('action.' + a.kind)).join(' → ')}</td>
                <td className='px-3 py-2'>
                  {index >= 0 && writable ? (
                    <div className='flex gap-1'>
                      <Button variant='ghost' size='sm' onClick={() => setEditor({ index, rule })}>
                        {tr('editShort')}
                      </Button>
                      <Button
                        variant='ghost'
                        size='sm'
                        disabled={save.isPending}
                        onClick={() => saveInline({ ...data, rules: own.filter((_, j) => j !== index) })}
                      >
                        {tr('remove')}
                      </Button>
                    </div>
                  ) : index < 0 ? (
                    tr('inherited')
                  ) : (
                    '—'
                  )}
                </td>
              </tr>
            ))}
            {!entries.length && (
              <tr>
                <td colSpan={7} className='text-muted-foreground p-4'>
                  {tr('empty')}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
      <details
        className='rounded-md border p-3'
        onToggle={(e) => {
          if (e.currentTarget.open && !limits)
            setLimits({
              maxBytes: data.maxBytes ?? global.data?.maxBytes ?? 4096,
              waitMs: data.waitMs ?? global.data?.waitMs ?? 1500,
              onLimit: data.onLimit ?? global.data?.onLimit ?? 'pass',
            });
        }}
      >
        <summary className='cursor-pointer text-sm font-medium'>{tr('limits')}</summary>
        {limits && (
          <fieldset disabled={!writable || save.isPending} className='mt-3 grid gap-2 sm:grid-cols-3'>
            <label className='grid gap-1 text-sm'>
              {tr('maxBytes')}
              <Input
                type='number'
                min='1'
                max='1048576'
                value={limits.maxBytes}
                onChange={(e) => setLimits({ ...limits, maxBytes: Number(e.target.value) })}
              />
            </label>
            <label className='grid gap-1 text-sm'>
              {tr('waitMs')}
              <Input
                type='number'
                min='1'
                max='60000'
                value={limits.waitMs}
                onChange={(e) => setLimits({ ...limits, waitMs: Number(e.target.value) })}
              />
            </label>
            <RuleSelect
              label={tr('onLimit')}
              value={limits.onLimit ?? 'pass'}
              values={['pass', 'error']}
              group='limit'
              onChange={(onLimit) => setLimits({ ...limits, onLimit })}
            />
            <Button className='justify-self-start' variant='outline' size='sm' onClick={() => saveInline({ ...data, ...limits })}>
              {t('common.buttons.save')}
            </Button>
          </fieldset>
        )}
      </details>
      {editor && (
        <ReplyRuleEditor
          initial={editor.rule}
          scope={scope}
          onClose={() => setEditor(null)}
          onSave={(draft) => saveConfig(withDraft(draft))}
          testConfig={(draft) => ({ ...withDraft(draft), mode: 'custom', rules: [...withDraft(draft).rules, ...inherited] })}
        />
      )}
    </section>
  );
}

export function ReplyRulesSettings() {
  const { t } = useTranslation();
  const { hasSystemScope } = usePermissions();
  const channels = useAllChannelSummarys(null, { enabled: hasSystemScope('read_channels') });
  const [id, setID] = useState('');
  const list = channels.data?.edges.map((e) => e.node) ?? [];
  return (
    <div className='grid gap-4'>
      <label className='grid max-w-sm gap-1.5 text-sm'>
        {t('replyRules.scope')}
        <select className='bg-background h-9 rounded-md border px-2' value={id} onChange={(e) => setID(e.target.value)}>
          <option value=''>{t('replyRules.global')}</option>
          {list.map((c) => (
            <option key={c.id} value={c.id}>
              {c.name} #{extractNumberID(c.id)}
            </option>
          ))}
        </select>
      </label>
      <RuleList key={id} channelID={id || undefined} channelName={list.find((c) => c.id === id)?.name} />
    </div>
  );
}
export function ChannelReplyRulesDialog({ channelID, channelName, onClose }: Required<Scope> & { onClose: () => void }) {
  const { t } = useTranslation();
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <DialogContent className='sm:max-w-4xl'>
        <DialogHeader>
          <DialogTitle>{t('replyRules.title')}</DialogTitle>
        </DialogHeader>
        <RuleList channelID={channelID} channelName={channelName} />
      </DialogContent>
    </Dialog>
  );
}
