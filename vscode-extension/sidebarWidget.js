const crypto = require('crypto');
const path = require('path');
const vscode = require('vscode');

const DEPLOY_STAGES = [
    { step: 1, label: 'Packing workspace...' },
    { step: 2, label: 'Inspecting project...' },
    { step: 3, label: 'Building container image...' },
    { step: 4, label: 'Pushing image to registry...' },
    { step: 5, label: 'Deploying to cluster...' },
    { step: 6, label: 'Deployed!' }
];

function mapDeployStage(rawLine, currentStep = 0) {
    const text = String(rawLine || '').toLowerCase();
    let candidate = null;

    if (
        text.includes('deploying to k3s') ||
        text.includes('authenticating with frappe') ||
        text.includes('namespace cleanup') ||
        text.includes('scheduling ') ||
        text.includes('applying kubernetes') ||
        text.includes('container startup') ||
        text.includes('readiness checks')
    ) {
        candidate = DEPLOY_STAGES[4];
    } else if (
        text.includes('pushing layers') ||
        text.includes('pushing manifest') ||
        text.includes('exporting layers') ||
        text.includes('exporting manifest') ||
        text.includes('writing image') ||
        text.includes('oci image built & pushed')
    ) {
        candidate = DEPLOY_STAGES[3];
    } else if (
        text.includes('building & pushing') ||
        text.includes('building ') ||
        text.includes('buildctl') ||
        text.includes('load build definition') ||
        text.includes('exporting to image') ||
        /^#\d+\s/.test(text.trim())
    ) {
        candidate = DEPLOY_STAGES[2];
    } else if (
        text.includes('uploading to cloud') ||
        text.includes('workspace extracted') ||
        text.includes('detecting stack') ||
        text.includes('detected stack') ||
        text.includes('builder slot')
    ) {
        candidate = DEPLOY_STAGES[1];
    } else if (text.includes('packed ')) {
        candidate = DEPLOY_STAGES[0];
    }

    if (candidate && candidate.step > currentStep) {
        return candidate;
    }
    const idx = Math.max(0, Math.min(DEPLOY_STAGES.length - 1, (currentStep || 1) - 1));
    return DEPLOY_STAGES[idx];
}

class CloudSidebarProvider {
    constructor(ctx) {
        this.ctx = ctx;
        this.view = null;
        this.deployAbort = null;
        this.cachedInspect = null;
    }

    resolveWebviewView(webviewView) {
        this.view = webviewView;
        webviewView.webview.options = {
            enableScripts: true
        };
        webviewView.webview.html = this.buildHtml();

        webviewView.onDidDispose(() => {
            if (this.deployAbort) {
                this.deployAbort.abort();
                this.deployAbort = null;
            }
            this.view = null;
        });

        webviewView.onDidChangeVisibility(() => {
            if (webviewView.visible) {
                this.pushState().catch(() => {});
            }
        });

        webviewView.webview.onDidReceiveMessage((msg) => {
            this.handleMessage(msg).catch((err) => {
                this.post({ type: 'error', message: err && err.message ? err.message : String(err) });
            });
        });

        this.pushState().catch(() => {});
    }

    post(payload) {
        if (this.view && this.view.webview) {
            this.view.webview.postMessage(payload);
        }
    }

    async pushState(extra = {}) {
        const {
            getConfig,
            getWorkspaceRoot,
            sanitizeAppName,
            getCloudAuth,
            clearCloudAuth,
            isAuthFailure,
            requestJSON
        } = this.ctx;
        const { cloudUrl, portalUrl } = getConfig();
        const root = getWorkspaceRoot();
        const defaultName = root ? sanitizeAppName(path.basename(root)) : '';
        const auth = await getCloudAuth();

        const state = {
            type: 'state',
            cloudUrl,
            portalUrl,
            workspacePath: root || '',
            defaultAppName: defaultName,
            authenticated: false,
            email: '',
            userId: '',
            activeApps: 0,
            maxApps: 5,
            authMode: '',
            registry: '',
            apps: [],
            inspect: this.cachedInspect && this.cachedInspect.root === root ? this.cachedInspect.plan : null,
            ...extra
        };

        const healthPromise = requestJSON(cloudUrl, 'GET', '/healthz', null).catch(() => ({}));

        if (auth && auth.token) {
            try {
                const me = await requestJSON(cloudUrl, 'GET', '/api/v1/auth/me', auth.token);
                state.authenticated = true;
                state.email = me.email || auth.email || '';
                state.userId = me.userId || '';
                state.activeApps = me.activeApps ?? 0;
                state.maxApps = me.maxApps ?? 5;

                const appsRes = await requestJSON(cloudUrl, 'GET', '/api/v1/apps', auth.token).catch((appsErr) => {
                    state.authNotice = appsErr && appsErr.message ? `Could not refresh apps: ${appsErr.message}` : '';
                    return { apps: [] };
                });
                state.apps = appsRes.apps || [];
                if (me.activeApps === undefined) {
                    state.activeApps = state.apps.length;
                }
            } catch (err) {
                if (isAuthFailure(err)) {
                    await clearCloudAuth();
                    state.authNotice = 'Session expired. Please sign in again.';
                } else {
                    state.authNotice = err && err.message ? err.message : String(err);
                }
            }
        }
        const health = await healthPromise;
        state.authMode = health.authMode || '';
        state.registry = health.registry || '';

        this.post(state);
    }

    async handleMessage(msg) {
        if (!msg || typeof msg !== 'object') return;
        const {
            getConfig,
            getWorkspaceRoot,
            sanitizeAppName,
            getCloudAuth,
            saveCloudAuth,
            clearCloudAuth,
            packWorkspaceTarGz,
            uploadArchiveJSON,
            streamDeploySSE,
            requestJSON,
            output
        } = this.ctx;
        const { cloudUrl, portalUrl } = getConfig();

        switch (msg.type) {
            case 'ready':
            case 'refresh': {
                await this.pushState();
                return;
            }
            case 'login':
            case 'register': {
                const email = String(msg.email || '').trim();
                const password = String(msg.password || '');
                const fullName = String(msg.fullName || '').trim();
                if (!email || !password) {
                    this.post({ type: 'authError', message: 'Email and password are required.' });
                    return;
                }
                if (msg.type === 'register') {
                    if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) {
                        this.post({ type: 'authError', message: 'Please enter a valid email address.' });
                        return;
                    }
                    if (password.length < 6) {
                        this.post({ type: 'authError', message: 'Password must be at least 6 characters.' });
                        return;
                    }
                }
                const endpoint = msg.type === 'register' ? '/api/v1/auth/register' : '/api/v1/auth/login';
                const payload = msg.type === 'register' ? { email, password, fullName } : { email, password };
                try {
                    const res = await requestJSON(cloudUrl, 'POST', endpoint, null, payload);
                    if (!res || !res.token) {
                        this.post({ type: 'authError', message: 'Server did not return a session token. Please try signing in.' });
                        return;
                    }
                    const signedEmail = res.email || email;
                    await saveCloudAuth(res.token, signedEmail, { pushSidebar: false });
                    this.post({ type: 'authSuccess', email: signedEmail });
                    await this.pushState();
                } catch (err) {
                    this.post({ type: 'authError', message: err && err.message ? err.message : String(err) });
                }
                return;
            }
            case 'logout': {
                await clearCloudAuth();
                await this.pushState();
                return;
            }
            case 'openPortal': {
                await vscode.env.openExternal(vscode.Uri.parse(portalUrl));
                return;
            }
            case 'inspect': {
                const auth = await getCloudAuth();
                const root = getWorkspaceRoot();
                if (!auth || !auth.token) {
                    this.post({ type: 'error', message: 'Please sign in first.' });
                    return;
                }
                if (!root) {
                    this.post({ type: 'error', message: 'Open a project folder first.' });
                    return;
                }
                this.post({ type: 'busy', action: 'inspect', message: 'Inspecting project...', stage: 'Packing & inspecting workspace...' });
                const { archive, fileCount } = packWorkspaceTarGz(root);
                const portNum = Number(msg.port || 0);
                const inspectPath = portNum > 0 ? `/api/v1/inspect?port=${encodeURIComponent(String(portNum))}` : '/api/v1/inspect';
                const plan = await uploadArchiveJSON(cloudUrl, inspectPath, auth.token, archive);
                const enriched = {
                    ...plan,
                    fileCount,
                    archiveBytes: archive.length,
                    appName: sanitizeAppName(msg.appName || path.basename(root)),
                    requireConfirm: Boolean(msg.openConfirm)
                };
                this.cachedInspect = { root, plan: enriched };
                this.post({ type: 'inspectResult', inspect: enriched });
                return;
            }
            case 'deployConfirmed': {
                const auth = await getCloudAuth();
                const root = getWorkspaceRoot();
                if (!auth || !auth.token) {
                    this.post({ type: 'error', message: 'Please sign in first.' });
                    return;
                }
                if (!root) {
                    this.post({ type: 'error', message: 'Open a project folder first.' });
                    return;
                }
                if (this.deployAbort) {
                    this.deployAbort.abort();
                }
                const ac = new AbortController();
                this.deployAbort = ac;

                const appName = sanitizeAppName(msg.appName || path.basename(root));
                const portNum = Number(msg.port || 0);
                const portQs = portNum > 0 ? `&port=${encodeURIComponent(String(portNum))}` : '';
                const endpoint = `/api/v1/deploy?name=${encodeURIComponent(appName)}${portQs}`;

                let stageStep = 1;
                this.post({ type: 'deployStart', appName, stage: DEPLOY_STAGES[0].label, step: stageStep });

                try {
                    const { archive } = packWorkspaceTarGz(root);
                    stageStep = 2;
                    this.post({ type: 'deployStage', stage: DEPLOY_STAGES[1].label, step: stageStep });

                    const result = await streamDeploySSE(cloudUrl, endpoint, auth.token, archive, (ev) => {
                        if (ev.type === 'log' && ev.text) {
                            const next = mapDeployStage(ev.text, stageStep);
                            if (next.step > stageStep) {
                                stageStep = next.step;
                                this.post({ type: 'deployStage', stage: next.label, step: stageStep });
                            }
                        }
                    }, ac.signal);

                    this.post({ type: 'deployStage', stage: DEPLOY_STAGES[5].label, step: 6 });
                    this.post({
                        type: 'deployDone',
                        url: result.url,
                        app: result.app || {}
                    });
                    await this.pushState();
                } catch (err) {
                    const errMsg = err && err.message ? err.message : String(err);
                    if (ac.signal.aborted) {
                        this.post({ type: 'deployCancelled', message: 'Deployment cancelled.' });
                    } else {
                        output.appendLine(`\n[Deploy ERROR] ${errMsg}`);
                        this.post({ type: 'deployError', message: errMsg });
                    }
                } finally {
                    if (this.deployAbort === ac) {
                        this.deployAbort = null;
                    }
                }
                return;
            }
            case 'cancelDeploy': {
                if (this.deployAbort) {
                    this.deployAbort.abort();
                    this.deployAbort = null;
                }
                return;
            }
            case 'openUrl': {
                if (msg.url) {
                    await vscode.env.openExternal(vscode.Uri.parse(String(msg.url)));
                }
                return;
            }
            case 'copyText': {
                if (msg.text) {
                    await vscode.env.clipboard.writeText(String(msg.text));
                    vscode.window.showInformationMessage('Copied URL to clipboard.');
                }
                return;
            }
            case 'viewLogs': {
                await vscode.commands.executeCommand('idlistack.logs', msg.app || null);
                return;
            }
            case 'manageEnv': {
                await vscode.commands.executeCommand('idlistack.env', msg.app || null);
                return;
            }
            case 'deleteApp': {
                const slug = String(msg.slug || '').trim();
                const appName = String(msg.appName || slug);
                if (!slug) return;
                const auth = await getCloudAuth();
                if (!auth || !auth.token) return;
                const confirm = await vscode.window.showWarningMessage(
                    `Destroy "${appName}" permanently?`,
                    { modal: true },
                    'Destroy'
                );
                if (confirm !== 'Destroy') return;
                await requestJSON(cloudUrl, 'DELETE', `/api/v1/apps/${encodeURIComponent(slug)}`, auth.token);
                vscode.window.showInformationMessage(`Destroyed ${appName}.`);
                await this.pushState();
                return;
            }
        }
    }

    buildHtml() {
        const nonce = crypto.randomBytes(16).toString('hex');
        return `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8" />
  <meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'nonce-${nonce}'; script-src 'nonce-${nonce}';" />
  <meta name="viewport" content="width=device-width, initial-scale=1.0" />
  <style nonce="${nonce}">
    * { box-sizing: border-box; }
    body {
      margin: 0;
      padding: 10px;
      color: var(--vscode-foreground);
      font-family: var(--vscode-font-family);
      font-size: 12px;
      line-height: 1.45;
    }
    .stack { display: flex; flex-direction: column; gap: 10px; }
    .row { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
    .between { justify-content: space-between; }
    .mt-4 { margin-top: 4px; }
    .mt-10 { margin-top: 10px; }
    .mb-6 { margin-bottom: 6px; }
    .mb-8 { margin-bottom: 8px; }
    .my-4 { margin: 4px 0; }
    .my-confirm { margin: 6px 0 8px 0; font-weight: 500; }
    .app-meta { margin: 2px 0 6px 0; }
    .w-full { width: 100%; }
    .flex-1 { flex: 1; }
    .flex-2 { flex: 2; }
    .err-text { color: var(--vscode-testing-iconFailed, #f87171); margin-bottom: 6px; min-height: 14px; }
    .card {
      border: 1px solid var(--vscode-panel-border, rgba(128,128,128,0.28));
      border-radius: 6px;
      padding: 10px;
      background: var(--vscode-editorWidget-background, rgba(128,128,128,0.06));
    }
    .card-accent {
      border-color: var(--vscode-focusBorder, #007acc);
      background: rgba(0, 122, 204, 0.08);
    }
    .card-success {
      border-color: var(--vscode-testing-iconPassed, #22c55e);
      background: rgba(34, 197, 94, 0.1);
    }
    .card-error {
      border-color: var(--vscode-testing-iconFailed, #ef4444);
      background: rgba(239, 68, 68, 0.1);
    }
    .title { font-weight: 600; font-size: 12.5px; }
    .muted { color: var(--vscode-descriptionForeground); font-size: 11px; }
    .mono { font-family: var(--vscode-editor-font-family, monospace); font-size: 11px; word-break: break-all; }
    .badge {
      display: inline-block;
      padding: 1px 6px;
      border-radius: 999px;
      font-size: 10.5px;
      font-weight: 600;
      background: var(--vscode-badge-background);
      color: var(--vscode-badge-foreground);
    }
    .badge-ok { background: rgba(34, 197, 94, 0.2); color: var(--vscode-testing-iconPassed, #22c55e); }
    label { display: block; font-size: 11px; color: var(--vscode-descriptionForeground); margin-bottom: 3px; }
    input {
      width: 100%;
      padding: 5px 7px;
      border-radius: 4px;
      border: 1px solid var(--vscode-input-border, rgba(128,128,128,0.35));
      background: var(--vscode-input-background);
      color: var(--vscode-input-foreground);
      font: inherit;
      margin-bottom: 7px;
    }
    input:focus { outline: 1px solid var(--vscode-focusBorder); }
    button {
      cursor: pointer;
      border: none;
      border-radius: 4px;
      padding: 6px 10px;
      font: inherit;
      font-weight: 600;
      background: var(--vscode-button-background);
      color: var(--vscode-button-foreground);
    }
    button:hover:not(:disabled) { background: var(--vscode-button-hoverBackground); }
    button:disabled { opacity: 0.55; cursor: not-allowed; }
    button.sec {
      background: var(--vscode-button-secondaryBackground, rgba(128,128,128,0.22));
      color: var(--vscode-button-secondaryForeground, var(--vscode-foreground));
      font-weight: 500;
    }
    button.sec:hover:not(:disabled) {
      background: var(--vscode-button-secondaryHoverBackground, rgba(128,128,128,0.34));
    }
    button.danger {
      background: rgba(239, 68, 68, 0.18);
      color: var(--vscode-testing-iconFailed, #f87171);
      font-weight: 500;
    }
    button.sm { padding: 3px 7px; font-size: 11px; }
    .tabs { display: flex; gap: 4px; margin-bottom: 8px; }
    .tab { flex: 1; padding: 4px 6px; font-size: 11px; text-align: center; }
    .tab.active { background: var(--vscode-button-background); color: var(--vscode-button-foreground); }
    .kv { display: grid; grid-template-columns: 72px 1fr; gap: 3px 6px; font-size: 11px; margin: 6px 0; }
    .gear-row {
      display: flex;
      align-items: center;
      gap: 10px;
    }
    .gear-cluster {
      position: relative;
      width: 38px;
      height: 32px;
      flex-shrink: 0;
    }
    .gear-lg {
      position: absolute;
      left: 0;
      top: 0;
      width: 26px;
      height: 26px;
      color: var(--vscode-focusBorder, #007acc);
      animation: spinCw 2.6s linear infinite;
      transform-origin: center center;
    }
    .gear-sm {
      position: absolute;
      right: 0;
      bottom: 0;
      width: 17px;
      height: 17px;
      color: var(--vscode-descriptionForeground, #888);
      animation: spinCcw 1.8s linear infinite;
      transform-origin: center center;
    }
    .gear-info {
      flex: 1;
      min-width: 0;
    }
    @keyframes spinCw {
      from { transform: rotate(0deg); }
      to { transform: rotate(360deg); }
    }
    @keyframes spinCcw {
      from { transform: rotate(360deg); }
      to { transform: rotate(0deg); }
    }
    .app-item {
      border-top: 1px solid var(--vscode-panel-border, rgba(128,128,128,0.2));
      padding-top: 8px;
      margin-top: 8px;
    }
    .app-item:first-child { border-top: none; padding-top: 0; margin-top: 0; }
    .hidden { display: none !important; }
  </style>
</head>
<body>
  <div class="stack">
    <div class="row between">
      <div>
        <div class="title">IdliStack Cloud</div>
        <div id="cloudHost" class="muted">Connecting...</div>
      </div>
      <div class="row">
        <button id="btnPortal" class="sec sm" type="button" title="Open IdliStack Console Login (/console?login=1)">Portal</button>
        <button id="btnRefresh" class="sec sm" type="button">Refresh</button>
      </div>
    </div>

    <div id="authNoticeCard" class="card card-error hidden"></div>
    <div id="inlineErr" class="card card-error hidden"></div>

    <!-- Sign In / Create Account Card -->
    <div id="authCard" class="card hidden">
      <div class="tabs">
        <button id="tabLogin" class="sec tab active" type="button">Sign In</button>
        <button id="tabRegister" class="sec tab" type="button">Create Account</button>
      </div>
      <div id="fieldNameWrap" class="hidden">
        <label for="inName">Full Name (optional)</label>
        <input id="inName" type="text" placeholder="Developer Name" />
      </div>
      <div id="fieldCredsWrap">
        <label for="inEmail">Email</label>
        <input id="inEmail" type="email" placeholder="developer@example.com" />
        <label for="inPassword">Password</label>
        <input id="inPassword" type="password" placeholder="Minimum 6 characters" />
      </div>
      <div id="authErr" class="muted err-text"></div>
      <button id="btnAuthSubmit" type="button" class="w-full">Sign In to Cloud</button>
    </div>

    <!-- Connected Account Summary -->
    <div id="accountCard" class="card hidden">
      <div class="row between">
        <div>
          <div id="accEmail" class="title"></div>
          <div id="accMeta" class="muted"></div>
        </div>
        <button id="btnLogout" class="sec sm" type="button">Sign Out</button>
      </div>
    </div>

    <!-- Interactive Inspect & "Yes, Deploy" Widget -->
    <div id="deployCard" class="card hidden">
      <div class="row between mb-6">
        <div class="title">Deploy Workspace</div>
        <span id="tierBadge" class="badge hidden"></span>
      </div>
      <div id="noWorkspaceMsg" class="muted hidden">Open a project folder in the IDE to inspect and deploy.</div>
      <div id="workspaceForm">
        <label for="inAppName">App Name (URL slug)</label>
        <input id="inAppName" type="text" placeholder="my-app" />
        <label for="inPort">Port override (optional — auto-detected)</label>
        <input id="inPort" type="number" min="1" max="65535" placeholder="Auto" />
        <div class="row">
          <button id="btnInspect" class="sec flex-1" type="button">Inspect</button>
          <button id="btnPrepareDeploy" type="button" class="flex-2">Deploy Workspace</button>
        </div>
      </div>

      <!-- Inline "Yes, Deploy" Confirmation Widget -->
      <div id="confirmBox" class="card card-accent mt-10 hidden">
        <div class="title">Confirm Cloud Deployment</div>
        <div id="planKv" class="kv"></div>
        <div id="confirmQuestion" class="my-confirm"></div>
        <div class="row">
          <button id="btnYesDeploy" type="button" class="flex-2">Yes, Deploy Now</button>
          <button id="btnCancelConfirm" class="sec flex-1" type="button">Cancel</button>
        </div>
      </div>

      <!-- Rotating Gear Progress Indicator -->
      <div id="progressBox" class="card card-accent mt-10 hidden">
        <div class="gear-row">
          <div class="gear-cluster" aria-hidden="true">
            <svg class="gear-lg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
              <circle cx="12" cy="12" r="3.2" />
              <path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1Z" />
            </svg>
            <svg class="gear-sm" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
              <circle cx="12" cy="12" r="3" />
              <path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1Z" />
            </svg>
          </div>
          <div class="gear-info">
            <div id="progressLabel" class="title">Deploying...</div>
            <div id="progressStage" class="muted">Packing workspace...</div>
          </div>
          <button id="btnCancelRun" class="danger sm hidden" type="button">Cancel</button>
        </div>
      </div>

      <!-- Deploy Error -->
      <div id="deployErrorBox" class="card card-error mt-10 hidden">
        <div id="deployErrorTitle" class="title">Deployment Failed</div>
        <div id="deployErrorMsg" class="muted mt-4"></div>
      </div>

      <!-- Deploy Result -->
      <div id="resultBox" class="card card-success mt-10 hidden">
        <div class="row between">
          <div class="title">Live on IdliStack Cloud</div>
          <span class="badge badge-ok">Deployed!</span>
        </div>
        <div id="resultUrl" class="mono my-4"></div>
        <div id="resultImg" class="muted mono mb-8"></div>
        <div class="row">
          <button id="btnOpenLive" type="button" class="sm">Open App</button>
          <button id="btnCopyLive" type="button" class="sec sm">Copy URL</button>
        </div>
      </div>
    </div>

    <!-- Deployments List -->
    <div id="appsCard" class="card hidden">
      <div class="row between mb-6">
        <div class="title">Your Cloud Apps</div>
        <span id="appsCount" class="badge">0</span>
      </div>
      <div id="appsList"></div>
    </div>
  </div>

  <script nonce="${nonce}">
    (function () {
      const vscode = acquireVsCodeApi();
      const $ = (id) => document.getElementById(id);

      let authMode = 'login';
      let isAuthPending = false;
      let currentState = null;
      let latestUrl = '';
      let isDeploying = false;

      function setAuthPending(pending) {
        isAuthPending = pending;
        $('btnAuthSubmit').disabled = pending;
        $('tabLogin').disabled = pending;
        $('tabRegister').disabled = pending;
        if (pending) {
          $('btnAuthSubmit').textContent =
            authMode === 'register' ? 'Creating Account...' : 'Signing In...';
        } else {
          $('btnAuthSubmit').textContent =
            authMode === 'register' ? 'Create Account' : 'Sign In to Cloud';
        }
      }

      function setAuthTab(mode) {
        if (isAuthPending) return;
        authMode = mode === 'register' ? 'register' : 'login';
        $('tabLogin').classList.toggle('active', authMode === 'login');
        $('tabRegister').classList.toggle('active', authMode === 'register');
        $('fieldNameWrap').classList.toggle('hidden', authMode !== 'register');
        $('btnAuthSubmit').textContent =
          authMode === 'register' ? 'Create Account' : 'Sign In to Cloud';
        $('authErr').textContent = '';
      }

      function submitAuth() {
        if (isAuthPending) return;
        $('authErr').textContent = '';
        const email = $('inEmail').value.trim();
        const password = $('inPassword').value;
        const fullName = $('inName').value.trim();

        if (!email || !password) {
          $('authErr').textContent = 'Email and password are required.';
          return;
        }
        if (authMode === 'register') {
          if (!/^[^\\s@]+@[^\\s@]+\\.[^\\s@]+$/.test(email)) {
            $('authErr').textContent = 'Please enter a valid email address.';
            return;
          }
          if (password.length < 6) {
            $('authErr').textContent = 'Password must be at least 6 characters.';
            return;
          }
        }

        setAuthPending(true);
        vscode.postMessage({
          type: authMode,
          email,
          password,
          fullName
        });
      }

      $('tabLogin').addEventListener('click', () => setAuthTab('login'));
      $('tabRegister').addEventListener('click', () => setAuthTab('register'));

      $('btnPortal').addEventListener('click', () => vscode.postMessage({ type: 'openPortal' }));
      $('btnRefresh').addEventListener('click', () => {
        $('inlineErr').classList.add('hidden');
        vscode.postMessage({ type: 'refresh' });
      });
      $('btnLogout').addEventListener('click', () => vscode.postMessage({ type: 'logout' }));

      $('btnAuthSubmit').addEventListener('click', submitAuth);
      for (const id of ['inName', 'inEmail', 'inPassword']) {
        $(id).addEventListener('keydown', (e) => {
          if (e.key === 'Enter') {
            e.preventDefault();
            submitAuth();
          }
        });
      }

      $('btnInspect').addEventListener('click', () => {
        $('inlineErr').classList.add('hidden');
        $('confirmBox').classList.add('hidden');
        $('deployErrorBox').classList.add('hidden');
        vscode.postMessage({
          type: 'inspect',
          appName: $('inAppName').value,
          port: $('inPort').value,
          openConfirm: false
        });
      });

      $('btnPrepareDeploy').addEventListener('click', () => {
        $('inlineErr').classList.add('hidden');
        $('resultBox').classList.add('hidden');
        $('deployErrorBox').classList.add('hidden');
        vscode.postMessage({
          type: 'inspect',
          appName: $('inAppName').value,
          port: $('inPort').value,
          openConfirm: true
        });
      });

      $('btnYesDeploy').addEventListener('click', () => {
        $('confirmBox').classList.add('hidden');
        $('deployErrorBox').classList.add('hidden');
        vscode.postMessage({
          type: 'deployConfirmed',
          appName: $('inAppName').value,
          port: $('inPort').value
        });
      });

      $('btnCancelConfirm').addEventListener('click', () => {
        $('confirmBox').classList.add('hidden');
      });

      $('btnCancelRun').addEventListener('click', () => {
        vscode.postMessage({ type: 'cancelDeploy' });
      });

      $('btnOpenLive').addEventListener('click', () => {
        if (latestUrl) vscode.postMessage({ type: 'openUrl', url: latestUrl });
      });

      $('btnCopyLive').addEventListener('click', () => {
        if (latestUrl) vscode.postMessage({ type: 'copyText', text: latestUrl });
      });

      function addKvRow(container, labelText, valText) {
        const k = document.createElement('div');
        k.className = 'muted';
        k.textContent = labelText;
        const v = document.createElement('div');
        v.className = 'mono';
        v.textContent = valText;
        container.appendChild(k);
        container.appendChild(v);
      }

      function renderInspect(plan) {
        if (!plan) return;
        const r = plan.resources || {};
        const tier = r.tier || 'standard';
        $('tierBadge').textContent = tier + ' tier';
        $('tierBadge').classList.remove('hidden');

        const kv = $('planKv');
        kv.textContent = '';
        addKvRow(kv, 'App', plan.appName || $('inAppName').value || 'app');
        addKvRow(kv, 'Stack', (plan.stack || 'auto') + (plan.runtime ? ' (' + plan.runtime + ')' : ''));
        addKvRow(kv, 'Port', String(plan.port || 8080));
        addKvRow(kv, 'Compute', tier + ' (' + (r.cpu || '-') + ' CPU, ' + (r.memory || '-') + ' RAM)');
        addKvRow(kv, 'Replicas', String(r.replicas || 2) + ' (max ' + String(r.maxReplicas || 4) + ')');
        if (Array.isArray(plan.dependencies) && plan.dependencies.length > 0) {
          addKvRow(kv, 'Add-ons', plan.dependencies.join(', '));
        }
        if (currentState && currentState.registry) {
          addKvRow(kv, 'Registry', currentState.registry);
        }

        $('confirmQuestion').textContent =
          'Can I deploy "' + (plan.appName || $('inAppName').value || 'app') + '" to IdliStack Cloud now?';
        $('confirmBox').classList.remove('hidden');
      }

      function renderApps(apps) {
        const list = $('appsList');
        list.textContent = '';
        $('appsCount').textContent = String(apps.length);
        if (!apps.length) {
          const empty = document.createElement('div');
          empty.className = 'muted';
          empty.textContent = 'No active deployments yet.';
          list.appendChild(empty);
          return;
        }
        for (const app of apps) {
          const item = document.createElement('div');
          item.className = 'app-item';

          const top = document.createElement('div');
          top.className = 'row between';
          const nameEl = document.createElement('div');
          nameEl.className = 'title';
          nameEl.textContent = app.appName || app.slug;

          const st = document.createElement('span');
          const running = app.state === 'Running';
          st.className = 'badge' + (running ? ' badge-ok' : '');
          st.textContent = (app.state || 'Unknown') + ' ' + (app.readyReplicas ?? 0) + '/' + (app.desiredReplicas ?? 0);
          top.appendChild(nameEl);
          top.appendChild(st);
          item.appendChild(top);

          const meta = document.createElement('div');
          meta.className = 'muted mono app-meta';
          meta.textContent = (app.url || app.namespace || '');
          item.appendChild(meta);

          const acts = document.createElement('div');
          acts.className = 'row';

          if (app.url) {
            const bOpen = document.createElement('button');
            bOpen.type = 'button';
            bOpen.className = 'sm';
            bOpen.textContent = 'Open';
            bOpen.addEventListener('click', () => vscode.postMessage({ type: 'openUrl', url: app.url }));
            acts.appendChild(bOpen);
          }

          const bLogs = document.createElement('button');
          bLogs.type = 'button';
          bLogs.className = 'sec sm';
          bLogs.textContent = 'Logs';
          bLogs.addEventListener('click', () => vscode.postMessage({ type: 'viewLogs', app }));
          acts.appendChild(bLogs);

          const bEnv = document.createElement('button');
          bEnv.type = 'button';
          bEnv.className = 'sec sm';
          bEnv.textContent = 'Env';
          bEnv.addEventListener('click', () => vscode.postMessage({ type: 'manageEnv', app }));
          acts.appendChild(bEnv);

          const bDel = document.createElement('button');
          bDel.type = 'button';
          bDel.className = 'danger sm';
          bDel.textContent = 'Destroy';
          bDel.addEventListener('click', () => vscode.postMessage({
            type: 'deleteApp',
            slug: app.slug,
            appName: app.appName || app.slug
          }));
          acts.appendChild(bDel);

          item.appendChild(acts);
          list.appendChild(item);
        }
      }

      window.addEventListener('message', (event) => {
        const msg = event.data;
        if (!msg || typeof msg !== 'object') return;

        if (msg.type === 'state') {
          currentState = msg;
          $('inlineErr').classList.add('hidden');
          $('cloudHost').textContent = (msg.cloudUrl || msg.portalUrl || '').replace(/^https?:\\/\\//, '').replace(/\\?.*$/, '');

          if (msg.authNotice) {
            $('authNoticeCard').textContent = msg.authNotice;
            $('authNoticeCard').classList.remove('hidden');
          } else {
            $('authNoticeCard').classList.add('hidden');
          }

          $('authCard').classList.toggle('hidden', msg.authenticated);
          $('accountCard').classList.toggle('hidden', !msg.authenticated);
          $('deployCard').classList.toggle('hidden', !msg.authenticated);
          $('appsCard').classList.toggle('hidden', !msg.authenticated);

          if (msg.authenticated) {
            $('accEmail').textContent = msg.email || 'Connected';
            $('accMeta').textContent =
              String(msg.activeApps ?? 0) + '/' + String(msg.maxApps ?? 5) + ' apps' +
              (msg.registry ? ' • ' + msg.registry : '');

            const hasWs = Boolean(msg.workspacePath);
            $('noWorkspaceMsg').classList.toggle('hidden', hasWs);
            $('workspaceForm').classList.toggle('hidden', !hasWs);
            if (hasWs && !$('inAppName').value) {
              $('inAppName').value = msg.defaultAppName || 'app';
            }
            renderApps(msg.apps || []);
          } else {
            isDeploying = false;
            latestUrl = '';
            $('inAppName').value = '';
            $('confirmBox').classList.add('hidden');
            $('progressBox').classList.add('hidden');
            $('resultBox').classList.add('hidden');
            $('deployErrorBox').classList.add('hidden');
            $('tierBadge').classList.add('hidden');
          }
          return;
        }

        if (msg.type === 'authError') {
          setAuthPending(false);
          $('authErr').textContent = msg.message || 'Authentication failed';
          return;
        }

        if (msg.type === 'authSuccess') {
          setAuthPending(false);
          $('inName').value = '';
          $('inEmail').value = '';
          $('inPassword').value = '';
          $('authErr').textContent = '';
          setAuthTab('login');
          return;
        }

        if (msg.type === 'busy') {
          $('btnInspect').disabled = true;
          $('btnPrepareDeploy').disabled = true;
          $('btnCancelRun').classList.add('hidden');
          $('deployErrorBox').classList.add('hidden');
          $('progressLabel').textContent = msg.message || 'Inspecting project...';
          $('progressStage').textContent = msg.stage || 'Packing & inspecting workspace...';
          $('progressBox').classList.remove('hidden');
          return;
        }

        if (msg.type === 'inspectResult') {
          $('btnInspect').disabled = false;
          $('btnPrepareDeploy').disabled = false;
          $('progressBox').classList.add('hidden');
          renderInspect(msg.inspect);
          return;
        }

        if (msg.type === 'deployStart') {
          isDeploying = true;
          $('btnInspect').disabled = true;
          $('btnPrepareDeploy').disabled = true;
          $('btnCancelRun').classList.remove('hidden');
          $('resultBox').classList.add('hidden');
          $('deployErrorBox').classList.add('hidden');
          $('progressLabel').textContent = 'Deploying ' + (msg.appName || 'app');
          $('progressStage').textContent = msg.stage || 'Packing workspace...';
          $('progressBox').classList.remove('hidden');
          return;
        }

        if (msg.type === 'deployStage') {
          $('progressStage').textContent = msg.stage || 'Deploying...';
          return;
        }

        if (msg.type === 'deployDone') {
          isDeploying = false;
          $('btnInspect').disabled = false;
          $('btnPrepareDeploy').disabled = false;
          $('btnCancelRun').classList.add('hidden');
          $('progressStage').textContent = 'Deployed!';
          $('progressBox').classList.add('hidden');
          latestUrl = msg.url || '';
          $('resultUrl').textContent = latestUrl;
          $('resultImg').textContent = msg.app && msg.app.image ? 'OCI: ' + msg.app.image : '';
          $('resultBox').classList.remove('hidden');
          return;
        }

        if (msg.type === 'deployCancelled') {
          isDeploying = false;
          $('btnInspect').disabled = false;
          $('btnPrepareDeploy').disabled = false;
          $('btnCancelRun').classList.add('hidden');
          $('progressBox').classList.add('hidden');
          $('deployErrorTitle').textContent = 'Deployment Cancelled';
          $('deployErrorMsg').textContent = msg.message || 'Deployment cancelled.';
          $('deployErrorBox').classList.remove('hidden');
          return;
        }

        if (msg.type === 'deployError') {
          isDeploying = false;
          $('btnInspect').disabled = false;
          $('btnPrepareDeploy').disabled = false;
          $('btnCancelRun').classList.add('hidden');
          $('progressBox').classList.add('hidden');
          $('deployErrorTitle').textContent = 'Deployment Failed';
          $('deployErrorMsg').textContent = msg.message || 'Unknown error';
          $('deployErrorBox').classList.remove('hidden');
          return;
        }

        if (msg.type === 'error') {
          setAuthPending(false);
          isDeploying = false;
          $('btnInspect').disabled = false;
          $('btnPrepareDeploy').disabled = false;
          $('btnCancelRun').classList.add('hidden');
          $('progressBox').classList.add('hidden');
          $('inlineErr').textContent = msg.message || 'Request failed';
          $('inlineErr').classList.remove('hidden');
        }
      });

      vscode.postMessage({ type: 'ready' });
    })();
  </script>
</body>
</html>`;
    }
}

module.exports = { CloudSidebarProvider, mapDeployStage, DEPLOY_STAGES };
