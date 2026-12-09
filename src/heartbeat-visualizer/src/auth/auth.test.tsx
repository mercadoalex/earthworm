import React from 'react';
import { render, screen, fireEvent, act, renderHook } from '@testing-library/react';
import '@testing-library/jest-dom';
import AuthBar from './AuthBar';
import { authFetch } from './authFetch';
import { getToken, setToken, clearToken, hasAuthFailed } from './tokenStore';
import { fetchHeartbeats } from '../services/dataService';
import { useWebSocket } from '../hooks/useWebSocket';

const TOKEN = 'secret-read-token';

beforeEach(() => {
  clearToken();
  window.localStorage.clear();
});

describe('tokenStore', () => {
  it('stores the token in sessionStorage only', () => {
    setToken(` ${TOKEN} `);
    expect(getToken()).toBe(TOKEN);
    expect(window.sessionStorage.getItem('earthworm.token')).toBe(TOKEN);
    expect(window.localStorage.length).toBe(0);
  });

  it('clears the token on logout', () => {
    setToken(TOKEN);
    clearToken();
    expect(getToken()).toBeNull();
    expect(window.sessionStorage.getItem('earthworm.token')).toBeNull();
  });
});

describe('authFetch', () => {
  const origFetch = global.fetch;
  afterEach(() => {
    global.fetch = origFetch;
  });

  it('sends the Authorization header and keeps the token out of the URL', async () => {
    const mock = jest.fn().mockResolvedValue({ ok: true, status: 200, json: async () => [] });
    global.fetch = mock as unknown as typeof fetch;
    setToken(TOKEN);
    await fetchHeartbeats(new Date(0), new Date(1000));
    const [url, init] = mock.mock.calls[0];
    expect(String(url)).not.toContain(TOKEN);
    expect(new Headers(init.headers).get('Authorization')).toBe(`Bearer ${TOKEN}`);
  });

  it('sends no Authorization header without a token', async () => {
    const mock = jest.fn().mockResolvedValue({ ok: true, status: 200 });
    global.fetch = mock as unknown as typeof fetch;
    await authFetch('http://x/api');
    expect(new Headers(mock.mock.calls[0][1].headers).has('Authorization')).toBe(false);
  });

  it.each([401, 403])('flags auth failure on %i without retrying', async (status) => {
    const mock = jest.fn().mockResolvedValue({ ok: false, status });
    global.fetch = mock as unknown as typeof fetch;
    setToken(TOKEN);
    await authFetch('http://x/api');
    expect(hasAuthFailed()).toBe(true);
    expect(mock).toHaveBeenCalledTimes(1);
  });
});

describe('useWebSocket auth', () => {
  class FakeWS {
    static instances: FakeWS[] = [];
    static OPEN = 1;
    readyState = 0;
    onopen: (() => void) | null = null;
    onclose: (() => void) | null = null;
    onmessage: ((e: unknown) => void) | null = null;
    onerror: (() => void) | null = null;
    constructor(public url: string, public protocols?: string | string[]) {
      FakeWS.instances.push(this);
    }
    close() {}
    send() {}
  }
  const origWS = global.WebSocket;
  beforeEach(() => {
    jest.useFakeTimers();
    FakeWS.instances = [];
    (global as unknown as { WebSocket: unknown }).WebSocket = FakeWS;
  });
  afterEach(() => {
    jest.useRealTimers();
    global.WebSocket = origWS;
  });

  it('uses only earthworm.v1 without a token', () => {
    renderHook(() => useWebSocket('ws://h/ws'));
    expect(FakeWS.instances[0].protocols).toEqual(['earthworm.v1']);
  });

  it('sends the token as a subprotocol, not in the URL', () => {
    setToken(TOKEN);
    renderHook(() => useWebSocket('ws://h/ws'));
    expect(FakeWS.instances[0].protocols).toEqual(['earthworm.v1', `bearer.${TOKEN}`]);
    expect(FakeWS.instances[0].url).not.toContain(TOKEN);
  });

  it('does not reconnect in a loop when the handshake is rejected', () => {
    setToken(TOKEN);
    const { result } = renderHook(() => useWebSocket('ws://h/ws'));
    act(() => FakeWS.instances[0].onclose?.());
    act(() => {
      jest.advanceTimersByTime(120000);
    });
    expect(FakeWS.instances).toHaveLength(1);
    expect(result.current.status).toBe('auth_required');
  });

  it('reconnects when the token changes', () => {
    setToken(TOKEN);
    renderHook(() => useWebSocket('ws://h/ws'));
    act(() => FakeWS.instances[0].onclose?.());
    act(() => setToken('another-token'));
    expect(FakeWS.instances).toHaveLength(2);
    expect(FakeWS.instances[1].protocols).toEqual(['earthworm.v1', 'bearer.another-token']);
  });
});

describe('AuthBar', () => {
  it('uses a password input, saves and logs out', () => {
    render(<AuthBar />);
    const input = screen.getByLabelText('Read token');
    expect(input).toHaveAttribute('type', 'password');
    fireEvent.change(input, { target: { value: TOKEN } });
    fireEvent.click(screen.getByText('Save token'));
    expect(getToken()).toBe(TOKEN);
    fireEvent.click(screen.getByText('Log out'));
    expect(getToken()).toBeNull();
  });

  it('shows a message and prompts again on 401/403', () => {
    render(<AuthBar />);
    act(() => setToken(TOKEN));
    // simulate rejection
    const { reportAuthFailure } = require('./tokenStore');
    act(() => reportAuthFailure());
    expect(screen.getByRole('alert')).toHaveTextContent('rejected');
    expect(screen.getByLabelText('Read token')).toBeInTheDocument();
  });
});
