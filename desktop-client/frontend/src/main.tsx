import React, { useCallback, useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import './style.css';

function App() {
  const [url, setUrl] = useState<string>('');
  const [status, setStatus] = useState<'loading' | 'ready' | 'error'>('loading');
  const [errorMsg, setErrorMsg] = useState<string>('');

  const boot = useCallback(async (restart = false) => {
    setStatus('loading');
    setErrorMsg('');
    const api = (window as any).go?.main?.App;
    if (!api?.OpenWebUI) {
      setUrl('http://127.0.0.1:7860');
      setStatus('ready');
      return;
    }
    try {
      const next: string = restart && api.RestartWebUI
        ? await api.RestartWebUI()
        : await api.OpenWebUI();
      if (next && next.startsWith('http')) {
        setUrl(next);
        setStatus('ready');
      } else {
        setErrorMsg(next || '未能连接到内置 Web 服务');
        setStatus('error');
      }
    } catch (e: any) {
      setErrorMsg(e?.message || String(e));
      setStatus('error');
    }
  }, []);

  useEffect(() => {
    boot(false);
  }, [boot]);

  if (status === 'ready' && url) {
    return <iframe title="cftunnelX WebUI" src={url} />;
  }

  return (
    <div className="splash">
      <div className="splash-card">
        <div className="splash-title">cftunnel<span>X</span></div>
        {status === 'loading' ? (
          <>
            <div className="spinner" />
            <div className="splash-desc">正在启动本地 Web 控制台...</div>
          </>
        ) : (
          <>
            <div className="splash-err">{errorMsg}</div>
            <div className="splash-actions">
              <button onClick={() => boot(false)}>重试连接</button>
              <button className="secondary" onClick={() => boot(true)}>重启内置服务</button>
            </div>
          </>
        )}
      </div>
    </div>
  );
}

createRoot(document.getElementById('root')!).render(<App />);
