const storageKey = 'key-groups-default-page-size-v1';
export const DEFAULT_GROUP_PAGE_SIZE = 50;
export const MAX_GROUP_PAGE_SIZE = 100;
export const GROUP_PAGE_SIZES = [10, 20, DEFAULT_GROUP_PAGE_SIZE, MAX_GROUP_PAGE_SIZE];

export function parseGroupPageSize(value: string | null) {
  if (!value || !/^\d+$/.test(value)) return undefined;
  const size = Number(value);
  return size >= 1 && size <= MAX_GROUP_PAGE_SIZE ? size : undefined;
}

export function readDefaultGroupPageSize() {
  try {
    return parseGroupPageSize(localStorage.getItem(storageKey)) ?? DEFAULT_GROUP_PAGE_SIZE;
  } catch {
    // Browsers can block access to local storage.
    return DEFAULT_GROUP_PAGE_SIZE;
  }
}

export function saveDefaultGroupPageSize(size: number) {
  localStorage.setItem(storageKey, String(size));
}
