/**
 * Holds the dashboard read token. The token lives in sessionStorage only (cleared when the tab
 * closes), never in localStorage, cookies or URLs, and is never logged.
 */
import { clusters } from '../config';

const STORAGE_KEY = 'earthworm.token';

type Listener = () => void;
const listeners = new Set<Listener>();
let authFailed = false;
let version = 0;

// Characters allowed in a WebSocket subprotocol (RFC 7230 token), so the constructor cannot throw.
const TOKEN_RE = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/;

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

/** Saves the token. Returns false (and stores nothing) if it has characters that cannot be sent. */
export function setToken(token: string): boolean {
  const t = token.trim();
  if (!t) {
    clearToken();
    return true;
  }
  if (!TOKEN_RE.test(t)) return false;
  storage()?.setItem(STORAGE_KEY, t);
  authFailed = false;
  version++;
  notify();
  return true;
}

/** Increments on every setToken/clearToken, so saving the same token again still reconnects. */
export function getTokenVersion(): number {
  return version;
}

export function clearToken(): void {
  storage()?.removeItem(STORAGE_KEY);
  authFailed = false;
  version++;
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

/** True if the URL's origin is one of the configured cluster endpoints (the only hosts that get the token). */
export function isTrustedUrl(url: string): boolean {
  try {
    const origin = new URL(url, window.location.href).origin;
    return clusters.some((c) => {
      const origins = [c.apiBaseUrl, c.wsEndpoint].map((u) => new URL(u, window.location.href).origin);
      return origins.includes(origin);
    });
  } catch {
    return false;
  }
}

/** Subprotocols for the WebSocket handshake. The token is sent as "bearer.<token>", never in the URL. */
export function wsProtocolsFor(url: string): string[] {
  const token = getToken();
  return token && isTrustedUrl(url) ? ['earthworm.v1', `bearer.${token}`] : ['earthworm.v1'];
}
