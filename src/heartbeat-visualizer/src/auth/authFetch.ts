import { getToken, isTrustedUrl, reportAuthFailure } from './tokenStore';

/**
 * fetch wrapper for API calls: adds "Authorization: Bearer <token>" when a token is set and
 * reports 401/403. The token is only sent to configured cluster origins,
 * and so the UI can prompt for a token. Callers must not retry on auth failure.
 */
export async function authFetch(url: string, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers);
  const token = getToken();
  if (token && isTrustedUrl(url)) headers.set('Authorization', `Bearer ${token}`);
  const res = await fetch(url, { ...init, headers });
  if (res.status === 401 || res.status === 403) reportAuthFailure();
  return res;
}
