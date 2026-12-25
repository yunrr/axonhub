import type { ProxyType } from './channels-proxy-dialog';

export type FetchModelsProxyType = 'disabled' | 'environment' | 'url';

export interface FetchModelsFormProxy {
  url?: string;
  username?: string;
  password?: string;
}

export interface FetchModelsProxyPayload extends FetchModelsFormProxy {
  type: FetchModelsProxyType;
}

// Use form proxy state only for previews that explicitly opt in to it.
// Regular edits omit the override so the backend resolves the latest saved proxy.
export function buildFetchModelsProxy(params: {
  useFormProxy: boolean;
  proxyType: ProxyType;
  proxyConfig?: FetchModelsFormProxy;
}): FetchModelsProxyPayload | undefined {
  if (!params.useFormProxy) {
    return undefined;
  }

  return {
    ...(params.proxyConfig ?? {}),
    type: params.proxyType as FetchModelsProxyType,
  };
}
