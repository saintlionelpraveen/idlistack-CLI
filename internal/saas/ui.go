package saas

// DashboardHTML returns the production SaaS Cloud Portal served at '/'.
const DashboardHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width,initial-scale=1" />
  <title>IdliStack Cloud — Deploy from VS Code to K3s</title>
  <style>
    :root { --bg:#0b1020; --card:#131b31; --border:#243154; --txt:#e8eefc; --muted:#95a5c6; --acc:#38bdf8; --ok:#22c55e; --err:#ef4444; }
    * { box-sizing:border-box; }
    body { margin:0; font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif; background:var(--bg); color:var(--txt); line-height:1.5; }
    .wrap { max-width:980px; margin:0 auto; padding:28px 20px; }
    .top { display:flex; justify-content:space-between; align-items:center; flex-wrap:wrap; gap:12px; border-bottom:1px solid var(--border); padding-bottom:16px; margin-bottom:24px; }
    h1 { margin:0; font-size:1.35rem; letter-spacing:-0.01em; }
    .badge { font-size:.78rem; padding:3px 10px; border-radius:999px; background:#18294d; color:var(--acc); border:1px solid #2b457a; }
    .card { background:var(--card); border:1px solid var(--border); border-radius:12px; padding:20px; margin-bottom:18px; }
    .row { display:flex; gap:10px; flex-wrap:wrap; align-items:center; }
    input, button { font:inherit; padding:10px 12px; border-radius:8px; border:1px solid var(--border); background:#0d1428; color:var(--txt); }
    input { flex:1; min-width:190px; }
    button { cursor:pointer; background:var(--acc); color:#071224; font-weight:600; border:none; }
    button.sec { background:#1c2847; color:var(--txt); border:1px solid var(--border); }
    button.danger { background:#451a1f; color:#fca5a5; border:1px solid #7f1d1d; }
    .muted { color:var(--muted); font-size:.9rem; }
    .token-box { background:#080d1a; border:1px dashed var(--border); padding:10px 12px; border-radius:8px; word-break:break-all; font-family:ui-monospace,SFMono-Regular,Menlo,monospace; font-size:.82rem; margin-top:10px; }
    table { width:100%; border-collapse:collapse; margin-top:12px; }
    th, td { text-align:left; padding:10px 8px; border-bottom:1px solid var(--border); font-size:.92rem; }
    a { color:var(--acc); text-decoration:none; }
    a:hover { text-decoration:underline; }
    .pill { display:inline-block; padding:2px 8px; border-radius:999px; font-size:.78rem; font-weight:600; }
    .pill.ok { background:#103824; color:#86efac; }
    .pill.warn { background:#3c2d10; color:#fcd34d; }
    .err { color:#fca5a5; margin-top:8px; font-size:.9rem; }
  </style>
</head>
<body>
  <div class="wrap">
    <div class="top">
      <div>
        <h1>IdliStack Cloud</h1>
        <div class="muted">Zero-config multi-tenant Kubernetes deployments from VS Code</div>
      </div>
      <span class="badge">K3s Multi-Node Cluster</span>
    </div>

    <div id="authCard" class="card">
      <h2 style="margin-top:0;font-size:1.1rem">Sign In or Create Account</h2>
      <p class="muted">Create an account to deploy up to 5 apps directly from the IdliStack VS Code extension onto our cluster.</p>
      <div class="row">
        <input id="email" type="email" placeholder="developer@example.com" />
        <input id="password" type="password" placeholder="Password (min 6 chars)" />
        <button onclick="auth('login')">Sign In</button>
        <button class="sec" onclick="auth('register')">Create Account</button>
      </div>
      <div id="authErr" class="err"></div>
    </div>

    <div id="appPanel" style="display:none">
      <div class="card">
        <div class="row" style="justify-content:space-between">
          <div>
            <strong id="userEmail"></strong>
            <div class="muted">Quota: <span id="appCount">0</span> / <span id="maxApps">5</span> active apps</div>
          </div>
          <div class="row">
            <button class="sec" onclick="loadApps()">Refresh</button>
            <button class="sec" onclick="copyToken()">Copy API Token</button>
            <button class="danger" onclick="logout()">Sign Out</button>
          </div>
        </div>
        <div id="tokenBox" class="token-box" style="display:none"></div>
      </div>

      <div class="card">
        <h2 style="margin-top:0;font-size:1.05rem">Your Deployed Applications</h2>
        <table>
          <thead>
            <tr><th>App</th><th>Stack</th><th>Status</th><th>Public URL</th><th>Actions</th></tr>
          </thead>
          <tbody id="appsBody"><tr><td colspan="5" class="muted">Loading...</td></tr></tbody>
        </table>
      </div>
    </div>
  </div>
<script>
let token = localStorage.getItem('idli_saas_token') || '';
function setErr(m){ document.getElementById('authErr').textContent = m || ''; }
async function api(path, opts={}){
  const headers = Object.assign({}, opts.headers || {});
  if (token) headers['Authorization'] = 'Bearer ' + token;
  const r = await fetch(path, Object.assign({}, opts, { headers }));
  const txt = await r.text();
  let j = {};
  try { j = JSON.parse(txt); } catch(_) {}
  if (!r.ok) throw new Error(j.error || txt || ('HTTP ' + r.status));
  return j;
}
async function auth(kind){
  setErr('');
  try {
    const email = document.getElementById('email').value.trim();
    const password = document.getElementById('password').value;
    const res = await api('/api/v1/auth/' + kind, {
      method:'POST',
      headers:{'Content-Type':'application/json'},
      body: JSON.stringify({ email, password })
    });
    token = res.token;
    localStorage.setItem('idli_saas_token', token);
    await refreshSession();
  } catch(e){ setErr(e.message); }
}
function logout(){
  token = '';
  localStorage.removeItem('idli_saas_token');
  document.getElementById('authCard').style.display = 'block';
  document.getElementById('appPanel').style.display = 'none';
}
function copyToken(){
  const box = document.getElementById('tokenBox');
  box.style.display = 'block';
  box.textContent = token;
  navigator.clipboard && navigator.clipboard.writeText(token).catch(()=>{});
}
async function refreshSession(){
  if (!token) return;
  try {
    const me = await api('/api/v1/auth/me');
    document.getElementById('userEmail').textContent = me.email;
    document.getElementById('maxApps').textContent = me.maxApps || 5;
    document.getElementById('authCard').style.display = 'none';
    document.getElementById('appPanel').style.display = 'block';
    await loadApps();
  } catch(e){ logout(); }
}
async function loadApps(){
  const body = document.getElementById('appsBody');
  try {
    const data = await api('/api/v1/apps');
    const apps = data.apps || [];
    document.getElementById('appCount').textContent = apps.length;
    if (!apps.length) {
      body.innerHTML = '<tr><td colspan="5" class="muted">No deployments yet. Open any project in VS Code and run <code>IdliStack: Deploy (Up)</code>.</td></tr>';
      return;
    }
    body.innerHTML = apps.map(a => {
      const ok = a.state === 'Running';
      return '<tr>' +
        '<td><strong>' + esc(a.appName) + '</strong><div class="muted">' + esc(a.namespace) + '</div></td>' +
        '<td>' + esc(a.stack || '-') + ' :' + a.port + '</td>' +
        '<td><span class="pill ' + (ok ? 'ok' : 'warn') + '">' + esc(a.state) + ' (' + a.readyReplicas + '/' + a.desiredReplicas + ')</span></td>' +
        '<td><a href="' + esc(a.url) + '" target="_blank" rel="noopener">' + esc(a.url) + '</a></td>' +
        '<td><button class="danger" onclick="delApp(\'' + esc(a.slug) + '\')">Delete</button></td>' +
      '</tr>';
    }).join('');
  } catch(e){
    body.innerHTML = '<tr><td colspan="5" class="err">' + esc(e.message) + '</td></tr>';
  }
}
async function delApp(slug){
  if (!confirm('Destroy deployment ' + slug + '?')) return;
  await api('/api/v1/apps/' + encodeURIComponent(slug), { method:'DELETE' });
  await loadApps();
}
function esc(s){ return String(s||'').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c])); }
refreshSession();
</script>
</body>
</html>
`
