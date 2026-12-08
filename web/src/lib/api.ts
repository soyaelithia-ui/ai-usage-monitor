import type {
  AnalyticsResponse,
  DiscoveryResponse,
  EventsResponse,
  ReconciliationResponse,
  SessionStatus,
  SharedFilters,
  SourcesResponse,
} from './types';

export type { SessionStatus } from './types';

export class UnauthorizedError extends Error {
  constructor() {
    super('Sesión caducada o no iniciada');
  }
}

async function apiGet<T>(url: string): Promise<T> {
  const res = await fetch(url, {
    credentials: 'same-origin',
    cache: 'no-store',
  });
  if (res.status === 401) {
    throw new UnauthorizedError();
  }
  if (!res.ok) {
    let msg = `Error HTTP ${res.status}`;
    try {
      const body = await res.json();
      if (body?.error) msg = body.error;
    } catch {}
    throw new Error(msg);
  }
  return (await res.json()) as T;
}

export function buildFilterQuery(filters: SharedFilters, extra: Record<string, string | number> = {}): string {
  const params = new URLSearchParams();
  params.set('window', filters.window);
  if (filters.agent) params.set('agent', filters.agent);
  if (filters.model) params.set('model', filters.model);
  if (filters.provider) params.set('provider', filters.provider);
  if (filters.sessionId) params.set('sessionId', filters.sessionId);
  for (const [k, v] of Object.entries(extra)) {
    params.set(k, String(v));
  }
  return params.toString();
}

function normalizeSessionStatus(raw: Partial<SessionStatus>): SessionStatus {
  const tokenRequired = raw.tokenRequired ?? raw.authMode !== 'local';
  const authMode = raw.authMode ?? (tokenRequired ? 'token' : 'local');
  return {
    authMode,
    tokenRequired,
    permanent: raw.permanent,
    csrf: raw.csrf ?? '',
    expiresAt: raw.expiresAt ?? '',
  };
}

export async function checkSession(): Promise<SessionStatus | null> {
  const res = await fetch('/auth/session', {
    credentials: 'same-origin',
    cache: 'no-store',
  });
  if (!res.ok) return null;
  return normalizeSessionStatus((await res.json()) as Partial<SessionStatus>);
}

type AccessStatus = { status: 'none' | 'pending' | 'approved' | 'claimed' | 'expired' | 'denied'; code?: string };

async function authRequest(path: string, method: string) {
  const res = await fetch(path, {
    method, credentials: 'same-origin', cache: 'no-store',
    headers: method === 'GET' ? {} : { 'Content-Type': 'application/json' },
  });
  if (!res.ok) throw new Error((await res.json()).error || 'Error de autenticación');
  return res;
}

export async function accessRequest(method: 'GET' | 'POST' | 'DELETE'): Promise<AccessStatus> {
  const res = await authRequest('/auth/request', method);
  return method === 'DELETE' ? { status: 'none' } : await res.json();
}

export async function claimAccess(): Promise<SessionStatus | null> {
  const res = await authRequest('/auth/claim', 'POST');
  if (res.status === 202) return null;
  return normalizeSessionStatus(await res.json());
}

export async function logoutSession(csrf: string): Promise<void> {
  await fetch('/auth/logout', {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'X-CSRF-Token': csrf,
    },
    credentials: 'same-origin',
    cache: 'no-store',
    body: JSON.stringify({}),
  });
}

export function fetchAnalytics(filters: SharedFilters): Promise<AnalyticsResponse> {
  return apiGet<AnalyticsResponse>(`/api/analytics?${buildFilterQuery(filters)}`);
}

export function fetchEvents(
  filters: SharedFilters,
  limit = 50,
  offset = 0,
): Promise<EventsResponse> {
  return apiGet<EventsResponse>(`/api/events?${buildFilterQuery(filters, { limit, offset })}`);
}

export function fetchSources(): Promise<SourcesResponse> {
  return apiGet<SourcesResponse>('/api/sources');
}

export function fetchDiscovery(): Promise<DiscoveryResponse> {
  return apiGet<DiscoveryResponse>('/api/discovery');
}

export function fetchReconciliation(filters: SharedFilters): Promise<ReconciliationResponse> {
  return apiGet<ReconciliationResponse>(`/api/reconciliation?${buildFilterQuery(filters)}`);
}
