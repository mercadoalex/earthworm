import React, { useState, useSyncExternalStore } from 'react';
import { getToken, setToken, clearToken, hasAuthFailed, subscribe } from './tokenStore';

const AuthBar: React.FC = () => {
  const hasToken = useSyncExternalStore(subscribe, () => getToken() !== null);
  const failed = useSyncExternalStore(subscribe, hasAuthFailed);
  const [value, setValue] = useState('');
  const [invalid, setInvalid] = useState(false);

  const save = (e: React.FormEvent) => {
    e.preventDefault();
    if (!value.trim()) return;
    const ok = setToken(value);
    setInvalid(!ok);
    if (ok) setValue('');
  };

  return (
    <div className="AuthBar" style={{ marginTop: '8px' }}>
      {failed && (
        <div role="alert" style={{ color: '#e00' }}>
          {hasToken
            ? 'The token was rejected (401/403) or the server is unreachable. Enter a valid read token, or save it again to retry.'
            : 'The server requires a token (401/403). Enter a read token.'}
        </div>
      )}
      {invalid && (
        <div role="alert" style={{ color: '#e00' }}>
          The token contains characters that cannot be sent. Check that it was copied completely.
        </div>
      )}
      {hasToken && !failed ? (
        <button type="button" onClick={clearToken}>Log out</button>
      ) : (
        <form onSubmit={save} style={{ display: 'inline-flex', gap: '6px' }}>
          <input
            type="password"
            aria-label="Read token"
            placeholder="Read token"
            autoComplete="off"
            value={value}
            onChange={(e) => setValue(e.target.value)}
          />
          <button type="submit">Save token</button>
          {hasToken && <button type="button" onClick={clearToken}>Log out</button>}
        </form>
      )}
    </div>
  );
};

export default AuthBar;
