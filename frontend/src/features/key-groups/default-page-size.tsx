import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import {
  DEFAULT_GROUP_PAGE_SIZE,
  GROUP_PAGE_SIZES,
  MAX_GROUP_PAGE_SIZE,
  parseGroupPageSize,
  readDefaultGroupPageSize,
  saveDefaultGroupPageSize,
} from './page-size';

export function DefaultPageSize({ onApply }: { onApply: (size: number) => void }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const [draft, setDraft] = useState('');
  const size = parseGroupPageSize(draft);

  function save() {
    if (size === undefined) return;
    try {
      saveDefaultGroupPageSize(size);
    } catch {
      toast.error(t('kg.defaultPageSize.saveFailed'));
      return;
    }
    onApply(size);
    setOpen(false);
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (next) setDraft(String(readDefaultGroupPageSize()));
        setOpen(next);
      }}
    >
      <DialogTrigger asChild>
        <Button type='button' variant='outline' size='sm'>
          {t('kg.defaultPageSize.title')}
        </Button>
      </DialogTrigger>
      <DialogContent className='sm:max-w-md'>
        <DialogHeader>
          <DialogTitle>{t('kg.defaultPageSize.title')}</DialogTitle>
          <DialogDescription>{t('kg.defaultPageSize.help')}</DialogDescription>
        </DialogHeader>
        <form
          className='grid gap-4'
          onSubmit={(event) => {
            event.preventDefault();
            save();
          }}
        >
          <div className='grid gap-2'>
            <div className='flex flex-wrap items-center justify-between gap-2'>
              <Label htmlFor='group-page-size'>{t('kg.pageSize')}</Label>
              <span id='group-page-size-range' className={size === undefined ? 'text-destructive text-sm' : 'text-muted-foreground text-sm'}>
                {t('kg.defaultPageSize.range', { max: MAX_GROUP_PAGE_SIZE })}
              </span>
            </div>
            <Input
              id='group-page-size'
              type='number'
              inputMode='numeric'
              min={1}
              max={MAX_GROUP_PAGE_SIZE}
              required
              aria-describedby='group-page-size-range'
              aria-invalid={size === undefined}
              value={draft}
              onChange={(event) => setDraft(event.target.value)}
            />
          </div>
          <div className='grid grid-cols-4 gap-2'>
            {GROUP_PAGE_SIZES.map((value) => (
              <Button key={value} type='button' variant='outline' className='px-2' onClick={() => setDraft(String(value))}>
                {value}
              </Button>
            ))}
          </div>
          <DialogFooter divided>
            <Button type='button' variant='ghost' className='sm:mr-auto' onClick={() => setDraft(String(DEFAULT_GROUP_PAGE_SIZE))}>
              {t('kg.defaultPageSize.reset')}
            </Button>
            <Button type='button' variant='outline' onClick={() => setOpen(false)}>
              {t('common.buttons.cancel')}
            </Button>
            <Button type='submit' disabled={size === undefined}>
              {t('kg.defaultPageSize.saveAndApply')}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
