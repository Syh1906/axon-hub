import { Loader2, Pause, Play } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { formatInlineError } from '@/lib/error-parser';
import { useSystemTime } from '@/hooks/use-system-time';
import { usePermissions } from '@/hooks/usePermissions';
import { Alert, AlertDescription } from '@/components/ui/alert';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card';
import { Progress } from '@/components/ui/progress';
import { useCleanupTask, usePauseCleanupTask } from '../data/maintenance';

export function CleanupTaskProgress() {
  const { t } = useTranslation();
  const { format } = useSystemTime();
  const { hasSystemScope } = usePermissions();
  const query = useCleanupTask();
  const pause = usePauseCleanupTask();
  const task = query.data;
  if (!task)
    return query.isError ? (
      <Alert variant='destructive'>
        <AlertDescription>{t('system.maintenance.statusError')}</AlertDescription>
      </Alert>
    ) : null;
  const working = ['queued', 'running', 'waiting'].includes(task.status);
  const canResume = ['paused', 'failed'].includes(task.status);
  const completed = task.stages.filter((stage) => stage.completed).length;
  const current = task.stages[task.currentStage];
  const elapsed = (Date.parse(task.updatedAt) - Date.parse(task.createdAt)) / 1000;
  const rate = (field: 'scannedCount' | 'processedCount') => {
    if (!task.lastSuccessAt || elapsed <= 0) return '—';
    const total = task.stages.reduce((sum, stage) => sum + stage[field], 0);
    return (total / elapsed).toLocaleString(undefined, { maximumFractionDigits: 2 });
  };
  const lagHours = current?.dataTime ? Math.max(0, (Date.parse(current.cutoffTime) - Date.parse(current.dataTime)) / 3_600_000) : null;
  const metrics = [
    [t('system.maintenance.lastSuccess'), task.lastSuccessAt ? format(task.lastSuccessAt) : '—'],
    [t('system.maintenance.batchLimit'), task.effectiveBatchSize],
    [t('system.maintenance.timeouts'), task.consecutiveTimeouts],
    [t('system.maintenance.dataTime'), current?.dataTime ? format(current.dataTime) : '—'],
    [t('system.maintenance.lag'), lagHours === null ? '—' : t('system.maintenance.hours', { hours: lagHours.toFixed(1) })],
    [t('system.maintenance.rates'), `${rate('scannedCount')} / ${rate('processedCount')}`],
  ];
  return (
    <Card>
      <CardHeader className='flex flex-row flex-wrap items-start justify-between gap-3'>
        <div className='flex flex-col gap-2'>
          <CardTitle className='flex flex-wrap items-center gap-2'>
            {working && <Loader2 className='size-4 animate-spin' />}
            {t('system.maintenance.taskTitle')}
            <Badge variant='secondary'>{t(`system.maintenance.status.${task.status}`)}</Badge>
          </CardTitle>
          <CardDescription>{t('system.maintenance.backgroundHint')}</CardDescription>
        </div>
        {hasSystemScope('write_settings') && (working || canResume) && (
          <Button
            variant='outline'
            size='sm'
            disabled={pause.isPending || (working && task.pauseRequested)}
            onClick={() => pause.mutate({ id: task.id, paused: working })}
          >
            {working ? <Pause /> : <Play />}
            {t(
              task.pauseRequested && working
                ? 'system.maintenance.pausing'
                : working
                  ? 'system.maintenance.pause'
                  : 'system.maintenance.resume'
            )}
          </Button>
        )}
      </CardHeader>
      <CardContent className='flex flex-col gap-3'>
        <div className='flex justify-between text-sm'>
          <span>{t('system.maintenance.completedStages', { count: completed, total: task.stages.length })}</span>
          <span className='text-muted-foreground'>{format(task.updatedAt, 'yyyy-MM-dd HH:mm:ss')}</span>
        </div>
        <Progress value={task.stages.length ? (completed * 100) / task.stages.length : 0} aria-label={t('system.maintenance.taskTitle')} />
        {task.waitReason && task.status !== 'completed' && (
          <Alert variant={canResume ? 'destructive' : 'default'}>
            <AlertDescription>
              {t(`system.maintenance.reason.${task.waitReason}`, { defaultValue: t('system.maintenance.reason.batch_failed') })}
            </AlertDescription>
          </Alert>
        )}
        <dl className='grid grid-cols-[repeat(auto-fit,minmax(min(100%,11rem),1fr))] gap-x-4 gap-y-3 text-sm'>
          {metrics.map(([label, value]) => (
            <div key={label}>
              <dt className='text-muted-foreground text-xs'>{label}</dt>
              <dd className='mt-1 font-medium tabular-nums'>{value}</dd>
            </div>
          ))}
        </dl>
        <div className='divide-y rounded-md border'>
          {task.stages.map((stage, index) => (
            <div
              className='flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm'
              key={`${stage.resourceType}-${stage.recheck}`}
            >
              <span className={index === task.currentStage ? 'text-primary font-medium' : ''}>
                {t(`system.storage.policy.resourceTypes.${stage.resourceType}`)}
                {stage.recheck && (
                  <Badge className='ms-2' variant='secondary'>
                    {t('system.maintenance.recheck')}
                  </Badge>
                )}
                {stage.fromTime && (
                  <span className='text-muted-foreground ms-2 text-xs font-normal'>
                    {t('system.maintenance.since', { from: format(stage.fromTime, 'yyyy-MM-dd HH:mm') })}
                  </span>
                )}
              </span>
              <span className='text-muted-foreground tabular-nums'>
                {t('system.maintenance.stageCounts', {
                  scanned: stage.scannedCount.toLocaleString(),
                  processed: stage.processedCount.toLocaleString(),
                })}
                {stage.completed ? ` · ${t('system.maintenance.status.completed')}` : ''}
              </span>
            </div>
          ))}
        </div>
        {(() => {
          const alertText = pause.isError
            ? formatInlineError(pause.error, 'system.maintenance.statusError')
            : query.isError
              ? formatInlineError(query.error, 'system.maintenance.statusError')
              : '';
          if (!alertText) return null;
          return (
            <Alert variant='destructive'>
              <AlertDescription>{alertText}</AlertDescription>
            </Alert>
          );
        })()}
      </CardContent>
    </Card>
  );
}
