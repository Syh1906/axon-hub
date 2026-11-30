import { useSyncExternalStore } from 'react';

function subscribe(notify: () => void) {
  document.addEventListener('visibilitychange', notify);
  return () => document.removeEventListener('visibilitychange', notify);
}

const isVisible = () => document.visibilityState !== 'hidden';

export function usePageVisible() {
  return useSyncExternalStore(subscribe, isVisible);
}
