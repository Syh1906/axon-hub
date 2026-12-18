'use client';

import { useEffect, useState } from 'react';
import { z } from 'zod';
import { useForm } from 'react-hook-form';
import { zodResolver } from '@hookform/resolvers/zod';
import { Plus, X } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { usePermissions } from '@/hooks/usePermissions';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Checkbox } from '@/components/ui/checkbox';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Form, FormField, FormItem, FormLabel, FormMessage, FormControl } from '@/components/ui/form';
import { Input } from '@/components/ui/input';
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { useChannelSetting } from '@/features/system/data/system';
import { useUpdateChannel } from '../data/channels';
import { Channel, ReasoningEffortMapping, TransformOptions } from '../data/schema';
import { mergeChannelSettingsForUpdate } from '../utils/merge';

interface Props {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  currentRow: Channel;
}

// Form schema: reasoningEffortMapping is a list of {from, to} entries, validated for
// uniqueness of `from` (duplicate from values would make the result order-dependent).
const transformOptionsFormSchema = z.object({
  codexToolSearch: z.boolean(),
  responsesAudio: z.boolean(),
  responsesClientVideo: z.boolean(),
  responsesHostedVideo: z.boolean(),
  codexVideoRead: z.enum(['inherit', 'on', 'off']),
  codexPageContextCompatibility: z.boolean().optional(),
  forceArrayInstructions: z.boolean().optional(),
  forceArrayInputs: z.boolean().optional(),
  replaceDeveloperRoleWithSystem: z.boolean().optional(),
  reasoningEffortMapping: z
    .array(
      z.object({
        from: z.string().min(1),
        to: z.string().min(1),
      })
    )
    .refine(
      (mappings) => {
        const fromValues = mappings.map((m) => m.from);
        return new Set(fromValues).size === fromValues.length;
      },
      { message: 'Each source effort can only be mapped once' }
    )
    .optional(),
});

type TransformOptionsFormValues = z.infer<typeof transformOptionsFormSchema>;

const EFFORT_SUGGESTIONS = ['none', 'low', 'medium', 'high', 'xhigh', 'max'];

const mediaOptions = ['codexToolSearch', 'responsesAudio', 'responsesClientVideo', 'responsesHostedVideo'] as const;

function mediaDefaults(options?: TransformOptions | null) {
  const codexVideoRead = options?.codexVideoRead;
  return {
    codexToolSearch: options?.codexToolSearch ?? false,
    responsesAudio: options?.responsesAudio ?? false,
    responsesClientVideo: options?.responsesClientVideo ?? false,
    responsesHostedVideo: options?.responsesHostedVideo ?? false,
    codexVideoRead: (codexVideoRead == null ? 'inherit' : codexVideoRead ? 'on' : 'off') as TransformOptionsFormValues['codexVideoRead'],
  };
}

export function ChannelsTransformOptionsDialog({ open, onOpenChange, currentRow }: Props) {
  const { t } = useTranslation();
  const updateChannel = useUpdateChannel();
  const { hasSystemScope } = usePermissions();
  const showVideo = currentRow.type === 'codex';
  const canRead = hasSystemScope('read_settings');
  const global = useChannelSetting({ enabled: open && showVideo && canRead });

  const form = useForm<TransformOptionsFormValues>({
    resolver: zodResolver(transformOptionsFormSchema),
    defaultValues: {
      ...mediaDefaults(currentRow.settings?.transformOptions),
      codexPageContextCompatibility: currentRow.settings?.transformOptions?.codexPageContextCompatibility ?? false,
      forceArrayInstructions: currentRow.settings?.transformOptions?.forceArrayInstructions || false,
      forceArrayInputs: currentRow.settings?.transformOptions?.forceArrayInputs || false,
      replaceDeveloperRoleWithSystem: currentRow.settings?.transformOptions?.replaceDeveloperRoleWithSystem || false,
      reasoningEffortMapping: currentRow.settings?.transformOptions?.reasoningEffortMapping || [],
    },
  });

  // Draft row for the add-new controls. Kept separate from the form list so partial
  // input never lands in the validated list (empty rows are filtered on submit anyway).
  const [draft, setDraft] = useState<ReasoningEffortMapping>({ from: '', to: '' });

  useEffect(() => {
    if (open) {
      form.reset({
        ...mediaDefaults(currentRow.settings?.transformOptions),
        codexPageContextCompatibility: currentRow.settings?.transformOptions?.codexPageContextCompatibility ?? false,
        forceArrayInstructions: currentRow.settings?.transformOptions?.forceArrayInstructions || false,
        forceArrayInputs: currentRow.settings?.transformOptions?.forceArrayInputs || false,
        replaceDeveloperRoleWithSystem: currentRow.settings?.transformOptions?.replaceDeveloperRoleWithSystem || false,
        reasoningEffortMapping: currentRow.settings?.transformOptions?.reasoningEffortMapping || [],
      });
      setDraft({ from: '', to: '' });
    }
  }, [open, currentRow, form]);

  const mappings = form.watch('reasoningEffortMapping') || [];
  const video = form.watch('codexVideoRead');
  const policy = canRead && global.isSuccess ? global.data : undefined;
  const enabled = video === 'inherit' ? policy?.codexVideoRead : video === 'on';
  const videoStatus = () => {
    if (policy?.codexVideoReadSuspended) return t('channels.media.suspended');
    if (!policy || currentRow.codexVideoReadEligible == null) return t('channels.media.unknown');
    const source = t(video === 'inherit' ? 'channels.media.global' : 'channels.media.channel');
    if (enabled && !currentRow.codexVideoReadEligible) return t('channels.media.ineligible', { source });
    return t('channels.media.effective', {
      state: t(enabled ? 'channels.media.on' : 'channels.media.off'),
      source,
    });
  };

  const addMapping = () => {
    const sanitized = { from: draft.from.trim(), to: draft.to.trim() };
    if (!sanitized.from || !sanitized.to) {
      return;
    }
    form.setValue('reasoningEffortMapping', [...mappings, sanitized], {
      shouldValidate: true,
      shouldDirty: true,
    });
    setDraft({ from: '', to: '' });
  };

  const removeMapping = (index: number) => {
    form.setValue(
      'reasoningEffortMapping',
      mappings.filter((_, i) => i !== index),
      { shouldValidate: true, shouldDirty: true }
    );
  };

  const onSubmit = async (values: TransformOptionsFormValues) => {
    try {
      const transformOptions: TransformOptions = {
        codexToolSearch: values.codexToolSearch,
        responsesAudio: values.responsesAudio,
        responsesClientVideo: values.responsesClientVideo,
        responsesHostedVideo: values.responsesHostedVideo,
        codexVideoRead: values.codexVideoRead === 'inherit' ? null : values.codexVideoRead === 'on',
        codexPageContextCompatibility: values.codexPageContextCompatibility,
        forceArrayInstructions: values.forceArrayInstructions,
        forceArrayInputs: values.forceArrayInputs,
        replaceDeveloperRoleWithSystem: values.replaceDeveloperRoleWithSystem,
      };
      // Empty list is treated as "clear": send [] so the backend removes the mapping.
      // undefined would mean "don't touch", but the dialog is the sole editor here.
      transformOptions.reasoningEffortMapping = values.reasoningEffortMapping || [];
      const nextSettings = mergeChannelSettingsForUpdate(currentRow.settings, {
        transformOptions,
      });

      await updateChannel.mutateAsync({
        id: currentRow.id,
        input: {
          settings: nextSettings,
        },
      });
      toast.success(t('channels.messages.updateSuccess'));
      onOpenChange(false);
    } catch (_error) {
      toast.error(t('common.errors.internalServerError'));
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(state) => {
        if (!state) {
          form.reset();
        }
        onOpenChange(state);
      }}
    >
      <DialogContent className='grid-rows-[auto_minmax(0,1fr)_auto] overflow-hidden sm:max-w-2xl'>
        <DialogHeader className='text-left'>
          <DialogTitle>{t('channels.dialogs.transformOptions.title')}</DialogTitle>
          <DialogDescription>{t('channels.dialogs.transformOptions.description', { name: currentRow.name })}</DialogDescription>
        </DialogHeader>

        <div className='flex min-h-0 flex-col gap-6 overflow-y-auto px-1 pb-1'>
          <Card>
            <CardHeader>
              <CardTitle className='text-lg'>{t('channels.dialogs.transformOptions.options.title')}</CardTitle>
              <CardDescription>{t('channels.dialogs.transformOptions.options.description')}</CardDescription>
            </CardHeader>
            <CardContent className='space-y-4'>
              <Form {...form}>
                <form className='space-y-4'>
                  <FormField
                    control={form.control}
                    name='codexPageContextCompatibility'
                    render={({ field }) => (
                      <FormItem className='flex items-center gap-2'>
                        <FormControl>
                          <Checkbox checked={field.value ?? false} onCheckedChange={field.onChange} />
                        </FormControl>
                        <div className='flex flex-col gap-0.5'>
                          <FormLabel className='cursor-pointer text-sm font-normal'>
                            {t('channels.dialogs.fields.transformOptions.codexPageContextCompatibility.label')}
                          </FormLabel>
                          <p className='text-muted-foreground text-xs'>
                            {t('channels.dialogs.fields.transformOptions.codexPageContextCompatibility.description')}
                          </p>
                        </div>
                        <FormMessage />
                      </FormItem>
                    )}
                  />

                  <FormField
                    control={form.control}
                    name='forceArrayInstructions'
                    render={({ field }) => (
                      <FormItem className='flex items-center gap-2'>
                        <FormControl>
                          <Checkbox checked={field.value || false} onCheckedChange={field.onChange} />
                        </FormControl>
                        <div className='space-y-0.5'>
                          <FormLabel className='cursor-pointer text-sm font-normal'>
                            {t('channels.dialogs.fields.transformOptions.forceArrayInstructions.label')}
                          </FormLabel>
                          <p className='text-muted-foreground text-xs'>
                            {t('channels.dialogs.fields.transformOptions.forceArrayInstructions.description')}
                          </p>
                        </div>
                        <FormMessage />
                      </FormItem>
                    )}
                  />

                  <FormField
                    control={form.control}
                    name='forceArrayInputs'
                    render={({ field }) => (
                      <FormItem className='flex items-center gap-2'>
                        <FormControl>
                          <Checkbox checked={field.value || false} onCheckedChange={field.onChange} />
                        </FormControl>
                        <div className='space-y-0.5'>
                          <FormLabel className='cursor-pointer text-sm font-normal'>
                            {t('channels.dialogs.fields.transformOptions.forceArrayInputs.label')}
                          </FormLabel>
                          <p className='text-muted-foreground text-xs'>
                            {t('channels.dialogs.fields.transformOptions.forceArrayInputs.description')}
                          </p>
                        </div>
                        <FormMessage />
                      </FormItem>
                    )}
                  />

                  <FormField
                    control={form.control}
                    name='replaceDeveloperRoleWithSystem'
                    render={({ field }) => (
                      <FormItem className='flex items-center gap-2'>
                        <FormControl>
                          <Checkbox checked={field.value || false} onCheckedChange={field.onChange} />
                        </FormControl>
                        <div className='space-y-0.5'>
                          <FormLabel className='cursor-pointer text-sm font-normal'>
                            {t('channels.dialogs.fields.transformOptions.replaceDeveloperRoleWithSystem.label')}
                          </FormLabel>
                          <p className='text-muted-foreground text-xs'>
                            {t('channels.dialogs.fields.transformOptions.replaceDeveloperRoleWithSystem.description')}
                          </p>
                        </div>
                        <FormMessage />
                      </FormItem>
                    )}
                  />

                  <FormField
                    control={form.control}
                    name='reasoningEffortMapping'
                    render={() => (
                      <FormItem className='space-y-2'>
                        <FormLabel className='text-sm font-normal'>
                          {t('channels.dialogs.fields.transformOptions.reasoningEffortMapping.label')}
                        </FormLabel>
                        <p className='text-muted-foreground text-xs'>
                          {t('channels.dialogs.fields.transformOptions.reasoningEffortMapping.description')}
                        </p>
                        <FormControl>
                          <div className='space-y-2'>
                            <div className='grid grid-cols-1 gap-2 md:grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)_auto] md:items-center'>
                              <Input
                                list='reasoning-effort-from-suggestions'
                                placeholder={t('channels.dialogs.fields.transformOptions.reasoningEffortMapping.fromPlaceholder')}
                                value={draft.from}
                                onChange={(e) => setDraft({ ...draft, from: e.target.value })}
                                className='min-w-0'
                              />
                              <span className='text-muted-foreground hidden justify-center md:flex'>→</span>
                              <Input
                                list='reasoning-effort-to-suggestions'
                                placeholder={t('channels.dialogs.fields.transformOptions.reasoningEffortMapping.toPlaceholder')}
                                value={draft.to}
                                onChange={(e) => setDraft({ ...draft, to: e.target.value })}
                                className='min-w-0'
                              />
                              <Button type='button' size='sm' onClick={addMapping} disabled={!draft.from.trim() || !draft.to.trim()}>
                                <Plus size={16} />
                              </Button>
                              <datalist id='reasoning-effort-from-suggestions'>
                                {EFFORT_SUGGESTIONS.map((v) => (
                                  <option key={v} value={v} />
                                ))}
                              </datalist>
                              <datalist id='reasoning-effort-to-suggestions'>
                                {EFFORT_SUGGESTIONS.map((v) => (
                                  <option key={v} value={v} />
                                ))}
                              </datalist>
                            </div>

                            {mappings.length === 0 ? (
                              <p className='text-muted-foreground py-2 text-center text-sm'>
                                {t('channels.dialogs.fields.transformOptions.reasoningEffortMapping.noMappings')}
                              </p>
                            ) : (
                              mappings.map((mapping, index) => (
                                <div key={index} className='flex items-center justify-between rounded-lg border p-2'>
                                  <div className='flex flex-1 items-center gap-2'>
                                    <span className='text-sm'>{mapping.from}</span>
                                    <span className='text-muted-foreground'>→</span>
                                    <span className='text-sm'>{mapping.to}</span>
                                  </div>
                                  <Button
                                    type='button'
                                    variant='ghost'
                                    size='sm'
                                    onClick={() => removeMapping(index)}
                                    className='text-destructive hover:text-destructive'
                                  >
                                    <X size={16} />
                                  </Button>
                                </div>
                              ))
                            )}
                          </div>
                        </FormControl>
                        <FormMessage />
                      </FormItem>
                    )}
                  />
                </form>
              </Form>
            </CardContent>
          </Card>
          <Card>
            <CardHeader>
              <CardTitle className='text-lg'>{t('channels.media.title')}</CardTitle>
              <CardDescription>{t('channels.media.description')}</CardDescription>
            </CardHeader>
            <CardContent className='flex flex-col gap-5'>
              <Form {...form}>
                {mediaOptions.map((name) => (
                  <FormField
                    key={name}
                    control={form.control}
                    name={name}
                    render={({ field }) => (
                      <FormItem className='flex items-center gap-2'>
                        <FormControl>
                          <Checkbox className='border-foreground/25 size-5' checked={field.value} onCheckedChange={field.onChange} />
                        </FormControl>
                        <div className='flex flex-col gap-1'>
                          <FormLabel className='cursor-pointer text-base'>{t(`channels.media.${name}`)}</FormLabel>
                          <p className='text-muted-foreground text-sm'>{t(`channels.media.${name}Hint`)}</p>
                        </div>
                      </FormItem>
                    )}
                  />
                ))}
                {showVideo && (
                  <FormField
                    control={form.control}
                    name='codexVideoRead'
                    render={({ field }) => (
                      <FormItem className='border-t pt-4'>
                        <div className='flex flex-wrap items-center justify-between gap-2'>
                          <FormLabel className='text-base'>{t('channels.media.bridge')}</FormLabel>
                          <Select value={field.value} onValueChange={field.onChange}>
                            <FormControl>
                              <SelectTrigger className='w-fit'>
                                <SelectValue />
                              </SelectTrigger>
                            </FormControl>
                            <SelectContent>
                              <SelectGroup>
                                {['inherit', 'on', 'off'].map((option) => (
                                  <SelectItem value={option} key={option}>
                                    {t(`channels.media.${option}`)}
                                  </SelectItem>
                                ))}
                              </SelectGroup>
                            </SelectContent>
                          </Select>
                        </div>
                        <p className='text-muted-foreground text-sm'>{videoStatus()}</p>
                        <p className='text-muted-foreground text-sm'>{t('channels.media.bridgeHint')}</p>
                      </FormItem>
                    )}
                  />
                )}
              </Form>
            </CardContent>
          </Card>
        </div>

        <DialogFooter>
          <Button type='button' variant='outline' onClick={() => onOpenChange(false)}>
            {t('common.buttons.cancel')}
          </Button>
          <Button type='button' onClick={form.handleSubmit(onSubmit)} disabled={updateChannel.isPending}>
            {updateChannel.isPending ? t('common.buttons.saving') : t('common.buttons.save')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
