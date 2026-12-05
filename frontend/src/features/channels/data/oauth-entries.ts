// 职责: 归一化、校验和映射个人 OAuth 订阅，供渠道表单与凭证管理复用。
// 关联文件:
//   frontend/src/features/channels/data/schema.ts
//   frontend/src/features/channels/data/channels.ts
//   frontend/src/features/channels/hooks/use-oauth-subscriptions.ts
//   frontend/src/features/channels/components/channels-api-key-management-dialog.tsx
// 注意事项: 旧单订阅迁移沿用哨兵 ID；内部 ID、名称和 ProjectID 不作为认证 token。
//   accountID 仅用于本地导入/预览；GraphQL 写入在发送边界按输入字段映射。
import { nanoid } from 'nanoid';
import { namedOAuthCredentialsSchema, type ChannelCredentials, type NamedOAuthCredentials, type OAuthCredentials, OAUTH_CREDENTIAL_REF } from './schema';

export const ALWAYS_OAUTH_CHANNEL_TYPES = ['antigravity', 'github_copilot', 'xai_subscription'];

export function newOAuthEntryID() {
  return `oauth-${nanoid()}`;
}

/** Normalize epoch seconds/millis or an ISO expiry to RFC3339. */
export function normalizeExpiresAt(value: unknown): string | undefined {
  if (value === null || value === undefined || value === '') return undefined;
  if (typeof value !== 'string' && typeof value !== 'number') return undefined;
  const epoch = typeof value === 'number' || /^\d{10,13}$/.test(value);
  const date = epoch ? new Date(Number(value) < 1e12 ? Number(value) * 1000 : Number(value)) : new Date(value);
  return Number.isNaN(date.getTime()) ? undefined : date.toISOString();
}

function objectOf(value: unknown): Record<string, unknown> | undefined {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? value as Record<string, unknown> : undefined;
}

function textOf(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() ? value.trim() : undefined;
}

/** Import OAuth JSON, original CLI auth.json, or Antigravity refreshToken|projectID. */
export function parseOAuthCredentialText(
  text: string
): { entry: NamedOAuthCredentials } | { error: 'invalid_json' | 'missing_token' | 'invalid_format' } {
  const trimmed = text.trim();
  if (trimmed.startsWith('{')) {
    let decoded: unknown;
    try {
      decoded = JSON.parse(trimmed);
    } catch {
      return { error: 'invalid_json' };
    }
    const obj = objectOf(decoded);
    if (!obj) return { error: 'invalid_format' };
    const tokens = objectOf(obj.tokens) ?? obj;
    const accessToken = textOf(tokens.access_token ?? tokens.accessToken);
    const refreshToken = textOf(tokens.refresh_token ?? tokens.refreshToken);
    if (!accessToken && !refreshToken) return { error: 'missing_token' };
    const accountID = textOf(tokens.account_id ?? tokens.accountID ?? obj.account_id ?? obj.accountID);
    const projectId = textOf(obj.project_id ?? obj.projectID);
    return {
      entry: {
        id: newOAuthEntryID(),
        name: textOf(obj.email) ?? accountID ?? projectId,
        projectId,
        credentials: {
          accessToken,
          refreshToken,
          accountID,
          clientID: textOf(tokens.client_id ?? tokens.clientID),
          expiresAt: normalizeExpiresAt(tokens.expires_at ?? tokens.expiry ?? tokens.expiresAt ?? obj.expires_at ?? obj.expiry ?? obj.expiresAt),
          tokenType: textOf(tokens.token_type ?? tokens.tokenType),
          scopes: Array.isArray(tokens.scopes) && tokens.scopes.every((scope) => typeof scope === 'string') ? tokens.scopes : undefined,
        },
      },
    };
  }
  const parts = trimmed.split('|');
  if (parts.length === 2 && parts.every((part) => part.length > 0 && !/\s/.test(part))) {
    const [refreshToken, projectId] = parts;
    return { entry: { id: newOAuthEntryID(), name: projectId, projectId, credentials: { refreshToken } } };
  }
  return { error: 'invalid_format' };
}

export function credentialTokenOf(entry: NamedOAuthCredentials): string {
  return `${entry.credentials?.refreshToken ?? ''}|${entry.credentials?.accessToken ?? ''}|${entry.projectId ?? ''}`;
}

/** Keep the disable bookkeeping ref when moving a legacy subscription into oauths. */
export function buildLegacyOAuthEntry(apiKey: string | null | undefined): NamedOAuthCredentials | undefined {
  if (!apiKey?.trim()) return undefined;
  const parsed = parseOAuthCredentialText(apiKey);
  return 'error' in parsed ? undefined : { ...parsed.entry, id: OAUTH_CREDENTIAL_REF };
}

export function appendOAuthEntry(existing: NamedOAuthCredentials[] | null | undefined, apiKey: string | null | undefined, raw: string) {
  const parsed = parseOAuthCredentialText(raw);
  if ('error' in parsed) return { status: 'invalid' as const };
  const legacy = existing?.length ? undefined : buildLegacyOAuthEntry(apiKey);
  const entries = legacy ? [legacy] : existing ?? [];
  if (entries.some((entry) => credentialTokenOf(entry) === credentialTokenOf(parsed.entry))) {
    return { status: 'duplicate' as const };
  }
  return { status: 'added' as const, entries: [...entries, parsed.entry], migratedLegacy: !!legacy };
}

/** Validate named drafts without regenerating stable IDs or changing echoed metadata. */
export function normalizeOAuthEntries(entries: NamedOAuthCredentials[] | null | undefined): NamedOAuthCredentials[] | null | undefined {
  if (!entries) return entries;
  const ids = new Set<string>();
  return entries.map((entry) => {
    const parsed = namedOAuthCredentialsSchema.safeParse(entry);
    if (!parsed.success || !entry.id.trim() || ids.has(entry.id) ||
      !(textOf(entry.credentials?.accessToken) || textOf(entry.credentials?.refreshToken))) {
      throw new Error('channels.dialogs.oauth.errors.credentialsInvalid');
    }
    ids.add(entry.id);
    return { ...entry, credentials: { ...entry.credentials } };
  });
}

/** Wire shape for catalog previews and credential JSON copies; never include the entry ID. */
export function oauthEntryCredentialJSON(entry: NamedOAuthCredentials): string {
  const credentials = entry.credentials;
  return JSON.stringify({
    access_token: credentials?.accessToken,
    refresh_token: credentials?.refreshToken,
    account_id: credentials?.accountID,
    client_id: credentials?.clientID,
    expires_at: credentials?.expiresAt,
    token_type: credentials?.tokenType,
    scopes: credentials?.scopes,
    project_id: entry.projectId,
  });
}

function toOAuthCredentialsInput(credentials: OAuthCredentials | null | undefined): Omit<OAuthCredentials, 'accountID'> | null | undefined {
  if (credentials == null) return credentials;
  const fields = ['accessToken', 'refreshToken', 'clientID', 'expiresAt', 'tokenType', 'scopes'] as const;
  return Object.fromEntries(fields.filter((field) => Object.hasOwn(credentials, field)).map((field) => [field, credentials[field]]));
}

/** Project local OAuth drafts to the GraphQL input contract only at the write boundary. */
export function toChannelOAuthInput<T extends object>(input: T): T {
  if (!('credentials' in input) || input.credentials == null) return input;
  const credentials = input.credentials as ChannelCredentials;
  if (!Object.hasOwn(credentials, 'oauth') && !Object.hasOwn(credentials, 'oauths')) return input;
  const mapped = { ...credentials };
  if (Object.hasOwn(credentials, 'oauth')) mapped.oauth = toOAuthCredentialsInput(credentials.oauth);
  if (Object.hasOwn(credentials, 'oauths')) {
    mapped.oauths = credentials.oauths?.map((entry) => {
      const fields = ['id', 'name', 'projectId'] as const;
      const named = Object.fromEntries(fields.filter((field) => Object.hasOwn(entry, field)).map((field) => [field, entry[field]])) as NamedOAuthCredentials;
      if (Object.hasOwn(entry, 'credentials')) named.credentials = toOAuthCredentialsInput(entry.credentials);
      return named;
    }) ?? credentials.oauths;
  }
  return { ...input, credentials: mapped };
}

/** Third-party mode must not revive inherited official subscriptions on save. */
export function withoutOAuthSubscriptions<T extends object>(credentials: T): T {
  const { oauths: _entries, oauth: _legacy, isOAuth: _official, ...plain } = credentials as T & {
    oauths?: NamedOAuthCredentials[] | null; oauth?: unknown; isOAuth?: boolean;
  };
  return plain as T;
}
