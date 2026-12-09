import { useEffect, useRef, useState, useCallback } from 'react';
import { config } from '../config';
import { getToken, getTokenVersion, subscribe, wsProtocolsFor, reportAuthFailure } from '../auth/tokenStore';
import type { WebSocketMessage, EnrichedKernelEvent, CausalChainMessage, PredictionMessage } from '../types/heartbeat';

export type ConnectionStatus = 'connecting' | 'connected' | 'disconnected' | 'auth_required';

export interface UseWebSocketReturn {
  status: ConnectionStatus;
  lastMessage: WebSocketMessage | null;
  lastEbpfEvent: EnrichedKernelEvent | null;
  lastCausalChain: CausalChainMessage['payload'] | null;
  lastPrediction: PredictionMessage['payload'] | null;
  sendMessage: (data: string) => void;
}

/**
 * Computes the reconnection delay with exponential backoff.
 * delay = min(2^n * initialDelayMs, maxDelayMs)
 */
/** Consecutive failures before the socket ever opened (with a token set) that trigger auth_required. */
const AUTH_SUSPECT_THRESHOLD = 3;

export function computeReconnectDelay(failureCount: number): number {
  const { initialDelayMs, maxDelayMs } = config.reconnect;
  return Math.min(Math.pow(2, failureCount) * initialDelayMs, maxDelayMs);
}

export function useWebSocket(url: string = config.wsEndpoint): UseWebSocketReturn {
  const [status, setStatus] = useState<ConnectionStatus>('disconnected');
  const [lastMessage, setLastMessage] = useState<WebSocketMessage | null>(null);
  const [lastEbpfEvent, setLastEbpfEvent] = useState<EnrichedKernelEvent | null>(null);
  const [lastCausalChain, setLastCausalChain] = useState<CausalChainMessage['payload'] | null>(null);
  const [lastPrediction, setLastPrediction] = useState<PredictionMessage['payload'] | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const [tokenVersion, setTokenVersion] = useState(getTokenVersion());

  useEffect(() => subscribe(() => setTokenVersion(getTokenVersion())), []);

  // One effect run owns one connection lifecycle. Every handler checks `cancelled`, so events
  // from a socket closed by cleanup (token change, url change, unmount) are ignored.
  useEffect(() => {
    let cancelled = false;
    let failureCount = 0;
    let preOpenFailures = 0;
    let timer: ReturnType<typeof setTimeout> | null = null;

    const connect = () => {
      if (cancelled) return;
      setStatus('connecting');
      let ws: WebSocket;
      try {
        ws = new WebSocket(url, wsProtocolsFor(url));
      } catch {
        // Invalid subprotocol (for example a token with illegal characters).
        setStatus('auth_required');
        reportAuthFailure();
        return;
      }
      wsRef.current = ws;
      let opened = false;

      ws.onopen = () => {
        if (cancelled) return;
        opened = true;
        failureCount = 0;
        preOpenFailures = 0;
        setStatus('connected');
      };

      ws.onmessage = (event) => {
        if (cancelled) return;
        try {
          const parsed: WebSocketMessage = JSON.parse(event.data);
          setLastMessage(parsed);

          // Route to type-specific state
          switch (parsed.type) {
            case 'ebpf_event':
              setLastEbpfEvent(parsed.payload as EnrichedKernelEvent);
              break;
            case 'causal_chain':
              setLastCausalChain(parsed.payload as CausalChainMessage['payload']);
              break;
            case 'prediction':
              setLastPrediction(parsed.payload as PredictionMessage['payload']);
              break;
          }
        } catch {
          // Skip malformed messages
        }
      };

      ws.onclose = () => {
        if (cancelled || wsRef.current !== ws) return;
        // Browsers hide the 401/403 of a failed upgrade, so a rejected token and a server that is
        // down look the same. Keep backing off, and only after several consecutive failures
        // before the socket ever opened, stop and ask for a token. Saving a token reconnects.
        if (!opened && getToken() !== null) {
          preOpenFailures++;
          if (preOpenFailures >= AUTH_SUSPECT_THRESHOLD) {
            setStatus('auth_required');
            reportAuthFailure();
            return;
          }
        }
        setStatus('disconnected');
        if (failureCount >= config.reconnect.maxRetries) {
          console.warn(`WebSocket: gave up after ${config.reconnect.maxRetries} retries. Start the Go server and refresh to reconnect.`);
          return;
        }
        const delay = computeReconnectDelay(failureCount);
        failureCount++;
        timer = setTimeout(connect, delay);
      };

      ws.onerror = () => {
        // onclose will fire after onerror, triggering reconnect
      };
    };

    connect();

    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
      if (wsRef.current) {
        wsRef.current.close();
        wsRef.current = null;
      }
    };
  }, [url, tokenVersion]);

  const sendMessage = useCallback((data: string) => {
    if (wsRef.current && wsRef.current.readyState === WebSocket.OPEN) {
      wsRef.current.send(data);
    }
  }, []);

  return { status, lastMessage, lastEbpfEvent, lastCausalChain, lastPrediction, sendMessage };
}
