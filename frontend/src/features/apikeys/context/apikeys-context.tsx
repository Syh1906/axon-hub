import { createContext, useCallback, useContext, useState, useRef } from 'react';
import { useSelectedProjectId } from '@/stores/projectStore';
import { usePermissions } from '@/hooks/usePermissions';
import { defaultGroupsKey, readDefaultGroups } from '../data/default-groups';
import { ApiKey } from '../data/schema';

type ApiKeyDialogType =
  | 'create'
  | 'edit'
  | 'delete'
  | 'status'
  | 'view'
  | 'profiles'
  | 'profileTemplates'
  | 'archive'
  | 'bulkDisable'
  | 'bulkArchive'
  | 'bulkEnable'
  | 'bulkDelete'
  | 'rotate';

const BULK_DIALOG_TYPES: Partial<Record<ApiKeyDialogType, true>> = {
  bulkDisable: true,
  bulkArchive: true,
  bulkEnable: true,
  bulkDelete: true,
};

interface ApiKeysContextType {
  groupFilters: number[];
  setGroupFilters: (ids: number[]) => void;
  groupStorageKey: string;
  selectedApiKey: ApiKey | null;
  setSelectedApiKey: (apiKey: ApiKey | null) => void;
  bulkActionTargets: ApiKey[];
  liveApiKeys: ApiKey[];
  setLiveApiKeys: (apiKeys: ApiKey[]) => void;
  isDialogOpen: Record<ApiKeyDialogType, boolean>;
  openDialog: (type: ApiKeyDialogType, apiKey?: ApiKey | ApiKey[]) => void;
  closeDialog: (type?: ApiKeyDialogType) => void;
  resetRowSelection: () => void;
  setResetRowSelection: (fn: () => void) => void;
}

const ApiKeysContext = createContext<ApiKeysContextType | undefined>(undefined);

export function ApiKeysProvider({ children }: { children: React.ReactNode }) {
  const { user } = usePermissions();
  const project = useSelectedProjectId();
  const groupStorageKey = defaultGroupsKey(user?.id ?? '', project ?? '');
  const [groupFilters, setGroupFilters] = useState<number[]>(() => readDefaultGroups(groupStorageKey));
  const [selectedApiKey, setSelectedApiKey] = useState<ApiKey | null>(null);
  const [bulkActionTargets, setBulkActionTargets] = useState<ApiKey[]>([]);
  const [liveApiKeys, setLiveApiKeys] = useState<ApiKey[]>([]);
  const [isDialogOpen, setIsDialogOpen] = useState<Record<ApiKeyDialogType, boolean>>({
    create: false,
    edit: false,
    delete: false,
    status: false,
    view: false,
    profiles: false,
    profileTemplates: false,
    archive: false,
    bulkDisable: false,
    bulkArchive: false,
    bulkEnable: false,
    bulkDelete: false,
    rotate: false,
  });
  const resetRowSelectionRef = useRef<() => void>(() => {});

  const openDialog = useCallback((type: ApiKeyDialogType, apiKey?: ApiKey | ApiKey[]) => {
    if (apiKey) {
      if (Array.isArray(apiKey)) {
        if (BULK_DIALOG_TYPES[type]) {
          // Freeze immutable target snapshot independently from live table selection.
          setBulkActionTargets([...apiKey]);
        }
      } else {
        setSelectedApiKey(apiKey);
      }
    }
    setIsDialogOpen((prev) => ({ ...prev, [type]: true }));
  }, []);

  const closeDialog = useCallback((type?: ApiKeyDialogType) => {
    if (type) {
      setIsDialogOpen((prev) => ({ ...prev, [type]: false }));
      if (BULK_DIALOG_TYPES[type]) {
        setBulkActionTargets([]);
      }
      if (
        type === 'delete' ||
        type === 'edit' ||
        type === 'view' ||
        type === 'archive' ||
        type === 'status' ||
        type === 'profiles' ||
        type === 'rotate'
      ) {
        setSelectedApiKey(null);
      }
    } else {
      // Close all dialogs
      setIsDialogOpen({
        create: false,
        edit: false,
        delete: false,
        status: false,
        view: false,
        profiles: false,
        profileTemplates: false,
        archive: false,
        bulkDisable: false,
        bulkArchive: false,
        bulkEnable: false,
        bulkDelete: false,
        rotate: false,
      });
      setSelectedApiKey(null);
      setBulkActionTargets([]);
    }
  }, []);

  const resetRowSelection = useCallback(() => {
    resetRowSelectionRef.current();
  }, []);

  const setResetRowSelection = useCallback((fn: () => void) => {
    resetRowSelectionRef.current = fn;
  }, []);

  return (
    <ApiKeysContext.Provider
      value={{
        groupFilters,
        setGroupFilters,
        groupStorageKey,
        selectedApiKey,
        setSelectedApiKey,
        bulkActionTargets,
        liveApiKeys,
        setLiveApiKeys,
        isDialogOpen,
        openDialog,
        closeDialog,
        resetRowSelection,
        setResetRowSelection,
      }}
    >
      {children}
    </ApiKeysContext.Provider>
  );
}

export default ApiKeysProvider;

export function useApiKeysContext() {
  const context = useContext(ApiKeysContext);
  if (context === undefined) {
    throw new Error('useApiKeysContext must be used within a ApiKeysProvider');
  }
  return context;
}
