import { pluginFetch } from './runtime';

export type StorageDriver = 'sqlite' | 'postgres';
export type StorageSource = 'uri' | 'secret' | 'instance';

export interface InstanceOption {
  namespace: string;
  name: string;
  provider?: string;
  ready: boolean;
}

export interface StorageSettings {
  driver: StorageDriver;
  source?: StorageSource;
  secretName?: string;
  instance?: Pick<InstanceOption, 'namespace' | 'name'>;
  secrets: string[];
  instances: InstanceOption[];
  canConfigure: boolean;
}

export interface StorageSettingsRequest {
  driver: StorageDriver;
  source?: StorageSource;
  uri?: string;
  secretName?: string;
  instanceNamespace?: string;
  instanceName?: string;
}

async function response<T>(res: Response): Promise<T> {
  if (!res.ok) {
    const text = await res.text().catch(() => '');
    let message = text;
    try {
      message = JSON.parse(text).error ?? text;
    } catch {
      // Keep the response body when it is not JSON.
    }
    throw new Error(message || `HTTP ${res.status}`);
  }
  return res.json() as Promise<T>;
}

export const fetchStorageSettings = async (): Promise<StorageSettings> =>
  response<StorageSettings>(await pluginFetch('/api/settings/storage'));

export const saveStorageSettings = async (
  request: StorageSettingsRequest
): Promise<void> => {
  await response<{ restarting: boolean }>(
    await pluginFetch('/api/settings/storage', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(request),
    })
  );
};
