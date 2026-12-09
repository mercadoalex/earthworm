/**
 * Holds the dashboard read token. The token lives in sessionStorage only (cleared when the tab
 * closes), never in localStorage, cookies or URLs, and is never logged.
 */
const STORAGE_KEY = 'earthworm.token';

type Listener = () => void;
const listeners = new Set<Listener>();
let authFailed = false;

function notify(): void {
  listeners.forEach((l) => l());
}

function storage(): Storage | null {
  try {
    return window.sessionStorage;
  } catch {
    return null;
  }
}

export function getToken(): string | null {
  return storage()?.getItem(STORAGE_KEY) || null;
}

export function setToken(token: string): void {
  const t = token.trim();
  if (!t) {
    clearToken();
    return;
  }
  storage()?.setItem(STORAGE_KEY, t);
  authFailed = false;
  notify();
}

export function clearToken(): void {
  storage()?.removeItem(STORAGE_KEY);
  authFailed = false;
  notify();
}

/** True after the server rejected the current credentials (401/403) or the WebSocket handshake. */
export function hasAuthFailed(): boolean {
  return authFailed;
}

export function reportAuthFailure(): void {
  if (authFailed) return;
  authFailed = true;
  notify();
}

/** Subscribes to token and auth state changes. Returns an unsubscribe function. */
export function subscribe(listener: Listener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

/** Subprotocols for the WebSocket handshake. The token is sent as "bearer.<token>", never in the URL. */
export function wsProtocols(): string[] {
  const token = getToken();
  return token ? ['earthworm.v1', `bearer.${token}`] : ['earthworm.v1'];
}
