const vscode = require('vscode');
const path = require('path');
const fs = require('fs');
const os = require('os');
const http = require('http');
const https = require('https');
const zlib = require('zlib');
const { CloudSidebarProvider, mapDeployStage } = require('./sidebarWidget');

const MAX_UPLOAD_BYTES = 50 * 1024 * 1024;
const DEFAULT_IGNORE_DIRS = new Set([
    '.git', 'node_modules', '.venv', 'venv', '__pycache__',
    '.next', '.nuxt', 'dist', 'build', 'target', '.idlistack',
    '.vscode-test', '.cache'
]);
const DEFAULT_IGNORE_FILES = new Set(['.DS_Store', 'Thumbs.db']);

function getConfig() {
    const cfg = vscode.workspace.getConfiguration('idlistack');
    const cloudUrl = String(cfg.get('cloudUrl') || 'https://16.179.218.223.sslip.io').trim().replace(/\/+$/, '');
    const legacyPortal = 'https://16.179.218.223.sslip.io/console';
    const currentDefaultPortal = 'https://16.179.218.223.sslip.io/console?login=1';
    const rawPortal = String(cfg.get('portalUrl') || '').trim().replace(/\/+$/, '');
    const portalUrl = (!rawPortal || rawPortal === legacyPortal || rawPortal === currentDefaultPortal || rawPortal === `${cloudUrl}/console`)
        ? `${cloudUrl}/console?login=1`
        : rawPortal;
    return { cloudUrl, portalUrl };
}

function getWorkspaceRoot() {
    const folders = vscode.workspace.workspaceFolders;
    if (!folders || folders.length === 0) {
        return null;
    }
    return folders[0].uri.fsPath;
}

function sanitizeAppName(raw) {
    let s = String(raw || 'app').toLowerCase().replace(/_/g, '-').replace(/[^a-z0-9-]+/g, '-').replace(/-+/g, '-').replace(/^-+|-+$/g, '');
    if (s.length > 26) s = s.slice(0, 26).replace(/-+$/, '');
    if (!s) s = 'app';
    if (s[0] >= '0' && s[0] <= '9') s = ('a-' + s).slice(0, 26).replace(/-+$/, '');
    return s;
}

// Pure-JS POSIX USTAR tar header builder so packing works identically on Windows, macOS, and Linux.
function createTarHeader(relPosixPath, size, mode, mtimeSec, isDir) {
    const buf = Buffer.alloc(512, 0);
    let name = relPosixPath;
    let prefix = '';
    if (Buffer.byteLength(name) > 100) {
        const idx = name.lastIndexOf('/');
        if (idx > 0 && idx <= 155 && Buffer.byteLength(name.slice(idx + 1)) <= 100) {
            prefix = name.slice(0, idx);
            name = name.slice(idx + 1);
        } else {
            throw new Error(`File path exceeds tar header limit: ${relPosixPath}`);
        }
    }

    const writeStr = (off, str, len) => {
        Buffer.from(str, 'utf8').copy(buf, off, 0, Math.min(Buffer.byteLength(str), len));
    };
    const writeOctal = (off, val, len) => {
        const s = Math.max(0, Math.floor(val)).toString(8).padStart(len - 1, '0') + '\0';
        writeStr(off, s, len);
    };

    writeStr(0, name, 100);
    writeOctal(100, mode & 0o777, 8);
    writeOctal(108, 0, 8);
    writeOctal(116, 0, 8);
    writeOctal(124, isDir ? 0 : size, 12);
    writeOctal(136, mtimeSec, 12);
    buf.fill(0x20, 148, 156); // checksum placeholder
    buf[156] = isDir ? '5'.charCodeAt(0) : '0'.charCodeAt(0);
    writeStr(257, 'ustar\0', 6);
    writeStr(263, '00', 2);
    if (prefix) writeStr(345, prefix, 155);

    let sum = 0;
    for (let i = 0; i < 512; i++) sum += buf[i];
    const chk = sum.toString(8).padStart(6, '0') + '\0 ';
    writeStr(148, chk, 8);
    return buf;
}

function loadIgnoreMatchers(rootDir) {
    const customNames = new Set();
    for (const file of ['.dockerignore', '.gitignore']) {
        const p = path.join(rootDir, file);
        if (!fs.existsSync(p)) continue;
        try {
            const lines = fs.readFileSync(p, 'utf8').split(/\r?\n/);
            for (const raw of lines) {
                const line = raw.trim();
                if (!line || line.startsWith('#') || line.startsWith('!')) continue;
                customNames.add(line.replace(/^\/+|\/+$/g, ''));
            }
        } catch (_) {}
    }
    return customNames;
}

function shouldIgnore(relPosix, baseName, isDir, customIgnores) {
    if (isDir && DEFAULT_IGNORE_DIRS.has(baseName)) return true;
    if (!isDir && (DEFAULT_IGNORE_FILES.has(baseName) || baseName.endsWith('.vsix'))) return true;
    if (customIgnores.has(baseName) || customIgnores.has(relPosix)) return true;
    return false;
}

function packWorkspaceTarGz(rootDir) {
    const customIgnores = loadIgnoreMatchers(rootDir);
    const chunks = [];
    let fileCount = 0;

    function walk(absDir, relDir) {
        const entries = fs.readdirSync(absDir, { withFileTypes: true });
        for (const ent of entries) {
            if (ent.isSymbolicLink()) continue;
            const relPosix = relDir ? `${relDir}/${ent.name}` : ent.name;
            if (shouldIgnore(relPosix, ent.name, ent.isDirectory(), customIgnores)) continue;
            const absPath = path.join(absDir, ent.name);
            if (ent.isDirectory()) {
                const st = fs.statSync(absPath);
                chunks.push(createTarHeader(relPosix + '/', 0, st.mode || 0o755, Math.floor(st.mtimeMs / 1000), true));
                walk(absPath, relPosix);
            } else if (ent.isFile()) {
                const data = fs.readFileSync(absPath);
                const st = fs.statSync(absPath);
                chunks.push(createTarHeader(relPosix, data.length, st.mode || 0o644, Math.floor(st.mtimeMs / 1000), false));
                chunks.push(data);
                const rem = data.length % 512;
                if (rem !== 0) chunks.push(Buffer.alloc(512 - rem, 0));
                fileCount++;
            }
        }
    }

    walk(rootDir, '');
    if (fileCount === 0) {
        throw new Error('Workspace has no deployable files.');
    }
    chunks.push(Buffer.alloc(1024, 0));
    const gz = zlib.gzipSync(Buffer.concat(chunks), { level: 6 });
    if (gz.length > MAX_UPLOAD_BYTES) {
        throw new Error(`Compressed workspace (${(gz.length / 1048576).toFixed(1)} MB) exceeds 50 MB limit. Add large assets to .dockerignore.`);
    }
    return { archive: gz, fileCount };
}

function requestJSON(baseUrl, method, apiPath, token, bodyObj) {
    return new Promise((resolve, reject) => {
        const url = new URL(apiPath, baseUrl);
        const mod = url.protocol === 'https:' ? https : http;
        const payload = bodyObj !== undefined ? Buffer.from(JSON.stringify(bodyObj), 'utf8') : null;
        const headers = { 'Accept': 'application/json' };
        if (token) headers['Authorization'] = `Bearer ${token}`;
        if (payload) {
            headers['Content-Type'] = 'application/json';
            headers['Content-Length'] = payload.length;
        }
        const req = mod.request(url, { method, headers }, (res) => {
            const parts = [];
            res.on('data', (c) => parts.push(c));
            res.on('end', () => {
                const raw = Buffer.concat(parts).toString('utf8');
                let parsed = {};
                try { parsed = raw ? JSON.parse(raw) : {}; } catch (_) {}
                if (res.statusCode >= 200 && res.statusCode < 300) {
                    resolve(parsed);
                } else {
                    const err = new Error(parsed.error || raw || `HTTP ${res.statusCode}`);
                    err.statusCode = res.statusCode;
                    reject(err);
                }
            });
        });
        req.on('error', reject);
        if (payload) req.write(payload);
        req.end();
    });
}

function uploadArchiveJSON(baseUrl, apiPath, token, archiveBuf) {
    return new Promise((resolve, reject) => {
        const url = new URL(apiPath, baseUrl);
        const mod = url.protocol === 'https:' ? https : http;
        const headers = {
            'Authorization': `Bearer ${token}`,
            'Content-Type': 'application/gzip',
            'Content-Length': archiveBuf.length
        };
        const req = mod.request(url, { method: 'POST', headers }, (res) => {
            const parts = [];
            res.on('data', (c) => parts.push(c));
            res.on('end', () => {
                const raw = Buffer.concat(parts).toString('utf8');
                let parsed = {};
                try { parsed = raw ? JSON.parse(raw) : {}; } catch (_) {}
                if (res.statusCode >= 200 && res.statusCode < 300) {
                    resolve(parsed);
                } else {
                    const err = new Error(parsed.error || raw || `HTTP ${res.statusCode}`);
                    err.statusCode = res.statusCode;
                    reject(err);
                }
            });
        });
        req.on('error', reject);
        req.write(archiveBuf);
        req.end();
    });
}

function streamDeploySSE(baseUrl, apiPath, token, archiveBuf, onEvent, abortSignal) {
    return new Promise((resolve, reject) => {
        const url = new URL(apiPath, baseUrl);
        const mod = url.protocol === 'https:' ? https : http;
        const headers = {
            'Authorization': `Bearer ${token}`,
            'Content-Type': 'application/gzip',
            'Content-Length': archiveBuf.length,
            'Accept': 'text/event-stream'
        };
        const req = mod.request(url, { method: 'POST', headers }, (res) => {
            if (res.statusCode < 200 || res.statusCode >= 300) {
                const errParts = [];
                res.on('data', (c) => errParts.push(c));
                res.on('end', () => {
                    const raw = Buffer.concat(errParts).toString('utf8');
                    let parsed = {};
                    try { parsed = JSON.parse(raw); } catch (_) {}
                    const err = new Error(parsed.error || raw || `HTTP ${res.statusCode}`);
                    err.statusCode = res.statusCode;
                    reject(err);
                });
                return;
            }
            let buf = '';
            let doneResult = null;
            let settled = false;
            res.setEncoding('utf8');
            res.on('data', (chunk) => {
                buf += chunk;
                let idx;
                while ((idx = buf.indexOf('\n\n')) !== -1) {
                    const frame = buf.slice(0, idx);
                    buf = buf.slice(idx + 2);
                    for (const line of frame.split(/\r?\n/)) {
                        if (!line.startsWith('data:')) continue;
                        try {
                            const ev = JSON.parse(line.slice(5).trim());
                            onEvent(ev);
                            if (ev.type === 'done') doneResult = ev;
                            if (ev.type === 'error' && !settled) {
                                settled = true;
                                reject(new Error(ev.message || 'Deployment failed'));
                            }
                        } catch (_) {}
                    }
                }
            });
            res.on('end', () => {
                if (settled) return;
                settled = true;
                if (doneResult) resolve(doneResult);
                else reject(new Error('Deployment stream ended unexpectedly'));
            });
            res.on('error', (e) => {
                if (!settled) {
                    settled = true;
                    reject(e);
                }
            });
        });
        if (abortSignal) {
            abortSignal.addEventListener('abort', () => req.destroy(new Error('Deployment cancelled')), { once: true });
        }
        req.on('error', reject);
        req.write(archiveBuf);
        req.end();
    });
}

function sharedAuthPath() {
    return path.join(os.homedir(), '.idlistack', 'cloud-auth.json');
}

function readSharedCloudAuth(expectedCloudUrl) {
    try {
        const p = sharedAuthPath();
        if (!fs.existsSync(p)) return null;
        const parsed = JSON.parse(fs.readFileSync(p, 'utf8'));
        if (!parsed || !parsed.token) return null;
        const storedUrl = String(parsed.cloudUrl || '').replace(/\/+$/, '');
        if (storedUrl && expectedCloudUrl && storedUrl !== expectedCloudUrl) return null;
        return { token: String(parsed.token), email: String(parsed.email || '') };
    } catch (_) {
        return null;
    }
}

function writeSharedCloudAuth(token, email, cloudUrl) {
    try {
        const dir = path.join(os.homedir(), '.idlistack');
        fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
        const p = sharedAuthPath();
        const body = JSON.stringify({
            token,
            email: email || '',
            cloudUrl: (cloudUrl || '').replace(/\/+$/, ''),
            updatedAt: new Date().toISOString()
        }, null, 2);
        fs.writeFileSync(p, body, { mode: 0o600 });
        try { fs.chmodSync(p, 0o600); } catch (_) {}
    } catch (_) {}
}

function clearSharedCloudAuth() {
    try {
        const p = sharedAuthPath();
        if (fs.existsSync(p)) fs.unlinkSync(p);
    } catch (_) {}
}

/**
 * @param {vscode.ExtensionContext} context
 */
function activate(context) {
    const output = vscode.window.createOutputChannel('IdliStack Cloud');
    const statusBar = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Left, 100);
    statusBar.command = 'idlistack.menu';
    let activeLogAbort = null;

    async function getCloudAuth() {
        const { cloudUrl } = getConfig();
        let token = await context.secrets.get('idlistack.cloudToken');
        let email = context.globalState.get('idlistack.cloudEmail') || '';
        if (token) {
            if (!fs.existsSync(sharedAuthPath())) {
                writeSharedCloudAuth(token, email, cloudUrl);
            }
            return { token, email };
        }
        const shared = readSharedCloudAuth(cloudUrl);
        if (shared && shared.token) {
            await context.secrets.store('idlistack.cloudToken', shared.token);
            await context.globalState.update('idlistack.cloudEmail', shared.email || '');
            return shared;
        }
        return null;
    }

    async function saveCloudAuth(token, email, opts = {}) {
        const { cloudUrl } = getConfig();
        await context.secrets.store('idlistack.cloudToken', token);
        await context.globalState.update('idlistack.cloudEmail', email);
        writeSharedCloudAuth(token, email, cloudUrl);
        await refreshStatusBar();
        if (opts.pushSidebar !== false && sidebarProvider) {
            sidebarProvider.pushState().catch(() => {});
        }
    }

    async function clearCloudAuth() {
        await context.secrets.delete('idlistack.cloudToken');
        await context.globalState.update('idlistack.cloudEmail', '');
        clearSharedCloudAuth();
        await refreshStatusBar();
        if (sidebarProvider) sidebarProvider.pushState().catch(() => {});
    }

    function isAuthFailure(err) {
        if (err && err.statusCode === 401) return true;
        const msg = String((err && err.message) || err || '').toLowerCase();
        return msg.includes('token') || msg.includes('session') || msg.includes('expired') || msg.includes('disabled') || msg.includes('unauthorized');
    }

    async function handleCloudCommandError(actionLabel, err) {
        const msg = (err && err.message) ? err.message : String(err);
        output.appendLine(`\n[${actionLabel} ERROR] ${msg}`);
        if (isAuthFailure(err)) {
            await clearCloudAuth();
            const pick = await vscode.window.showErrorMessage(
                `${actionLabel} failed: ${msg}`,
                'Sign In Again'
            );
            if (pick === 'Sign In Again') {
                await vscode.commands.executeCommand('idlistack.login');
            }
            return;
        }
        vscode.window.showErrorMessage(`${actionLabel} failed: ${msg}`);
    }

    async function refreshStatusBar() {
        const { cloudUrl } = getConfig();
        const auth = await getCloudAuth();
        if (auth && auth.token) {
            statusBar.text = `$(cloud) IdliStack (${auth.email || 'Connected'})`;
            statusBar.tooltip = `IdliStack Cloud: ${cloudUrl}\nSigned in as: ${auth.email || 'Cloud user'}\nAuth: Frappe + Teleport M2M (Zero Cluster Access)\nClick for deploy menu`;
        } else {
            statusBar.text = '$(cloud) IdliStack Cloud (Sign In)';
            statusBar.tooltip = `IdliStack Cloud: ${cloudUrl}\nSign in via Frappe + Teleport M2M\nClick to sign in or create an account`;
        }
        statusBar.show();
    }

    async function interactiveCloudLogin() {
        const { cloudUrl, portalUrl } = getConfig();
        const choice = await vscode.window.showQuickPick([
            { label: '$(person-add) Create Cloud Account', id: 'register', detail: `Register in Frappe Auth via ${cloudUrl}` },
            { label: '$(sign-in) Sign In with Email & Password', id: 'login', detail: `Authenticate with Frappe M2M at ${cloudUrl}` },
            { label: '$(link-external) Open Cloud Web Portal', id: 'web', detail: portalUrl }
        ], { placeHolder: 'Authenticate with IdliStack Cloud (Frappe + Teleport M2M)' });
        if (!choice) return null;

        if (choice.id === 'web') {
            await vscode.env.openExternal(vscode.Uri.parse(portalUrl));
            return null;
        }

        let fullName = '';
        if (choice.id === 'register') {
            const nameInput = await vscode.window.showInputBox({
                prompt: 'Full name (optional — saved in Frappe user directory)',
                placeHolder: 'Developer Name',
                ignoreFocusOut: true
            });
            if (nameInput === undefined) return null;
            fullName = nameInput.trim();
        }
        const email = await vscode.window.showInputBox({
            prompt: 'Enter your email address',
            placeHolder: 'developer@example.com',
            ignoreFocusOut: true,
            validateInput: (val) => {
                const v = String(val || '').trim();
                if (!v) return 'Email is required';
                if (choice.id === 'register' && !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(v)) {
                    return 'Enter a valid email address';
                }
                return null;
            }
        });
        if (!email) return null;
        const password = await vscode.window.showInputBox({
            prompt: choice.id === 'register' ? 'Create a password (min 6 chars)' : 'Enter your password',
            password: true,
            ignoreFocusOut: true,
            validateInput: (val) => {
                const v = String(val || '');
                if (!v) return 'Password is required';
                if (choice.id === 'register' && v.length < 6) {
                    return 'Password must be at least 6 characters';
                }
                return null;
            }
        });
        if (!password) return null;

        const endpoint = choice.id === 'register' ? '/api/v1/auth/register' : '/api/v1/auth/login';
        const trimmedEmail = email.trim();
        const body = choice.id === 'register'
            ? { email: trimmedEmail, password, fullName }
            : { email: trimmedEmail, password };
        const res = await requestJSON(cloudUrl, 'POST', endpoint, null, body);
        if (!res || !res.token) {
            throw new Error('Authentication did not return a session token.');
        }
        const signedEmail = res.email || trimmedEmail;
        await saveCloudAuth(res.token, signedEmail);
        vscode.window.showInformationMessage(`Welcome to IdliStack Cloud, ${signedEmail}!`);
        return { token: res.token, email: signedEmail };
    }

    async function ensureCloudAuth() {
        const existing = await getCloudAuth();
        if (existing) return existing;
        return await interactiveCloudLogin();
    }

    async function pickCloudApp(token, cloudUrl, placeholder) {
        const data = await requestJSON(cloudUrl, 'GET', '/api/v1/apps', token);
        const apps = data.apps || [];
        if (apps.length === 0) {
            vscode.window.showInformationMessage('You have no active cloud deployments yet.');
            return null;
        }
        const root = getWorkspaceRoot();
        const currentSlug = root ? sanitizeAppName(path.basename(root)) : '';
        apps.sort((a, b) => (a.slug === currentSlug ? -1 : b.slug === currentSlug ? 1 : 0));
        const pick = await vscode.window.showQuickPick(
            apps.map(a => ({
                label: `${a.appName} (${a.state} ${a.readyReplicas}/${a.desiredReplicas})`,
                description: a.url,
                detail: `${a.stack || 'app'} • ${a.namespace}`,
                app: a
            })),
            { placeHolder: placeholder || 'Select deployment' }
        );
        return pick ? pick.app : null;
    }

    const sidebarProvider = new CloudSidebarProvider({
        getConfig,
        getWorkspaceRoot,
        sanitizeAppName,
        getCloudAuth,
        saveCloudAuth,
        clearCloudAuth,
        isAuthFailure,
        packWorkspaceTarGz,
        uploadArchiveJSON,
        streamDeploySSE,
        requestJSON,
        output
    });

    context.subscriptions.push(
        output,
        statusBar,
        vscode.window.registerWebviewViewProvider(
            'idlistack.cloudWidget',
            sidebarProvider,
            { webviewOptions: { retainContextWhenHidden: true } }
        ),
        vscode.workspace.onDidChangeConfiguration(e => {
            if (e.affectsConfiguration('idlistack')) {
                refreshStatusBar();
                sidebarProvider.pushState().catch(() => {});
            }
        }),
        vscode.window.onDidChangeWindowState(e => {
            if (e.focused) {
                refreshStatusBar();
                sidebarProvider.pushState().catch(() => {});
            }
        }),

        vscode.commands.registerCommand('idlistack.openPanel', async () => {
            await vscode.commands.executeCommand('idlistack.cloudWidget.focus');
        }),

        vscode.commands.registerCommand('idlistack.login', async () => {
            try { await interactiveCloudLogin(); } catch (e) { vscode.window.showErrorMessage(`IdliStack Sign In failed: ${e.message}`); }
        }),

        vscode.commands.registerCommand('idlistack.logout', async () => {
            await clearCloudAuth();
            vscode.window.showInformationMessage('Signed out from IdliStack Cloud.');
        }),

        vscode.commands.registerCommand('idlistack.whoami', async () => {
            const { cloudUrl } = getConfig();
            try {
                const auth = await ensureCloudAuth();
                if (!auth) return;
                const [me, health] = await Promise.all([
                    requestJSON(cloudUrl, 'GET', '/api/v1/auth/me', auth.token),
                    requestJSON(cloudUrl, 'GET', '/healthz', null).catch(() => ({}))
                ]);
                const authMode = health.authMode || 'cloud';
                vscode.window.showInformationMessage(`IdliStack Cloud: ${me.email} (${me.activeApps}/${me.maxApps} apps • ${authMode})`);
            } catch (e) {
                await handleCloudCommandError('Session check', e);
            }
        }),

        vscode.commands.registerCommand('idlistack.admin', async () => {
            const { portalUrl } = getConfig();
            await vscode.env.openExternal(vscode.Uri.parse(portalUrl));
        }),

        vscode.commands.registerCommand('idlistack.inspect', async () => {
            const { cloudUrl } = getConfig();
            const root = getWorkspaceRoot();
            if (!root) return vscode.window.showWarningMessage('Open a project folder first.');
            try {
                const auth = await ensureCloudAuth();
                if (!auth) return;
                const plan = await vscode.window.withProgress({
                    location: vscode.ProgressLocation.Notification,
                    title: 'IdliStack: Inspecting project',
                    cancellable: false
                }, async (progress) => {
                    progress.report({ message: 'Packing workspace...' });
                    const { archive } = packWorkspaceTarGz(root);
                    progress.report({ message: 'Detecting stack & build plan...' });
                    return await uploadArchiveJSON(cloudUrl, '/api/v1/inspect', auth.token, archive);
                });
                const r = plan.resources || {};
                vscode.window.showInformationMessage(`Detected ${plan.stack}${plan.runtime ? ' ' + plan.runtime : ''} (tier: ${r.tier || 'standard'}, port ${plan.port})`);
            } catch (e) {
                await handleCloudCommandError('Inspect', e);
            }
        }),

        vscode.commands.registerCommand('idlistack.up', async () => {
            const { cloudUrl } = getConfig();
            const root = getWorkspaceRoot();
            if (!root) return vscode.window.showWarningMessage('Open a project folder first.');

            try {
                const auth = await ensureCloudAuth();
                if (!auth) return;

                const defaultName = path.basename(root);
                const appName = await vscode.window.showInputBox({
                    prompt: 'Application name for deployment URL',
                    value: sanitizeAppName(defaultName),
                    ignoreFocusOut: true
                });
                if (!appName) return;

                const { archive, plan, health } = await vscode.window.withProgress({
                    location: vscode.ProgressLocation.Notification,
                    title: `IdliStack: Inspecting ${appName}`,
                    cancellable: false
                }, async (progress) => {
                    progress.report({ message: 'Packing workspace...' });
                    const packed = packWorkspaceTarGz(root);
                    progress.report({ message: 'Inspecting project...' });
                    const [inspectPlan, healthData] = await Promise.all([
                        uploadArchiveJSON(cloudUrl, '/api/v1/inspect', auth.token, packed.archive),
                        requestJSON(cloudUrl, 'GET', '/healthz', null).catch(() => ({}))
                    ]);
                    return { archive: packed.archive, plan: inspectPlan, health: healthData };
                });

                const r = plan.resources || {};
                const summaryLines = [
                    `Stack: ${plan.stack || 'auto'}${plan.runtime ? ' (' + plan.runtime + ')' : ''}`,
                    `Tier: ${r.tier || 'standard'} (${r.cpu || '-'} CPU, ${r.memory || '-'} RAM)`,
                    `Port: ${plan.port || 8080}`,
                    health.registry ? `Registry: ${health.registry}` : ''
                ].filter(Boolean).join('\n');

                const confirmDeploy = await vscode.window.showInformationMessage(
                    `Can I deploy "${appName.trim()}" to IdliStack Cloud?\n\n${summaryLines}`,
                    { modal: true },
                    'Yes, Deploy'
                );
                if (confirmDeploy !== 'Yes, Deploy') {
                    return;
                }

                const result = await vscode.window.withProgress({
                    location: vscode.ProgressLocation.Notification,
                    title: `IdliStack: Deploying ${appName}`,
                    cancellable: true
                }, async (progress, cancelToken) => {
                    const ac = new AbortController();
                    cancelToken.onCancellationRequested(() => ac.abort());

                    let stageStep = 2;
                    progress.report({ message: 'Inspecting project...' });
                    const endpoint = `/api/v1/deploy?name=${encodeURIComponent(appName.trim())}`;
                    const done = await streamDeploySSE(cloudUrl, endpoint, auth.token, archive, (ev) => {
                        if (ev.type === 'log' && ev.text) {
                            const next = mapDeployStage(ev.text, stageStep);
                            if (next.step > stageStep) {
                                stageStep = next.step;
                                progress.report({ message: next.label });
                            }
                        }
                    }, ac.signal);
                    progress.report({ message: 'Deployed!' });
                    return done;
                });

                sidebarProvider.pushState().catch(() => {});

                let replicaBadge = '';
                try {
                    if (result.app && result.app.slug) {
                        const live = await requestJSON(cloudUrl, 'GET', `/api/v1/apps/${encodeURIComponent(result.app.slug)}`, auth.token);
                        if (live && live.desiredReplicas) {
                            replicaBadge = ` (${live.readyReplicas}/${live.desiredReplicas} ${live.state})`;
                        }
                    }
                } catch (_) {}
                const action = await vscode.window.showInformationMessage(
                    `Deployed ${appName}${replicaBadge} -> ${result.url}`,
                    'Open App',
                    'Copy URL'
                );
                if (action === 'Open App') await vscode.env.openExternal(vscode.Uri.parse(result.url));
                if (action === 'Copy URL') await vscode.env.clipboard.writeText(result.url);
            } catch (e) {
                await handleCloudCommandError('IdliStack Deploy', e);
            }
        }),

        vscode.commands.registerCommand('idlistack.status', async () => {
            const { cloudUrl } = getConfig();
            try {
                const auth = await ensureCloudAuth();
                if (!auth) return;
                const app = await pickCloudApp(auth.token, cloudUrl, 'Select deployed app to inspect');
                if (!app) return;
                output.show(true);
                output.appendLine(`\n=== Status: ${app.appName} ===`);
                output.appendLine(`URL:       ${app.url}`);
                output.appendLine(`Namespace: ${app.namespace}`);
                if (app.image) {
                    output.appendLine(`Image:     ${app.image}`);
                }
                output.appendLine(`State:     ${app.state} (${app.readyReplicas}/${app.desiredReplicas})`);
                for (const p of (app.pods || [])) {
                    output.appendLine(`  Pod ${p.name}: ${p.phase} (${p.ready}) on ${p.node} age=${p.age}`);
                }
                const act = await vscode.window.showInformationMessage(`${app.appName}: ${app.state} (${app.readyReplicas}/${app.desiredReplicas})`, 'Open App', 'Copy URL');
                if (act === 'Open App') await vscode.env.openExternal(vscode.Uri.parse(app.url));
                if (act === 'Copy URL') await vscode.env.clipboard.writeText(app.url);
            } catch (e) {
                await handleCloudCommandError('Status check', e);
            }
        }),

        vscode.commands.registerCommand('idlistack.logs', async (targetApp) => {
            const { cloudUrl } = getConfig();
            try {
                const auth = await ensureCloudAuth();
                if (!auth) return;
                const app = (targetApp && targetApp.slug)
                    ? targetApp
                    : await pickCloudApp(auth.token, cloudUrl, 'Select deployed app to stream logs');
                if (!app) return;
                if (activeLogAbort) { activeLogAbort.abort(); activeLogAbort = null; }

                output.clear();
                output.show(true);
                output.appendLine(`=== Live Logs: ${app.appName} (${app.url}) ===`);

                const url = new URL(`/api/v1/apps/${encodeURIComponent(app.slug)}/logs?follow=1&tail=150`, cloudUrl);
                const mod = url.protocol === 'https:' ? https : http;
                const ac = new AbortController();
                activeLogAbort = ac;
                const req = mod.request(url, {
                    method: 'GET',
                    headers: { 'Authorization': `Bearer ${auth.token}` }
                }, (res) => {
                    res.setEncoding('utf8');
                    res.on('data', (chunk) => output.append(chunk));
                    res.on('end', () => output.appendLine('\n[log stream closed]'));
                });
                ac.signal.addEventListener('abort', () => req.destroy(), { once: true });
                req.on('error', (err) => {
                    if (ac.signal.aborted) return;
                    output.appendLine(`\n[log error] ${err.message}`);
                });
                req.end();
            } catch (e) {
                await handleCloudCommandError('Logs', e);
            }
        }),

        vscode.commands.registerCommand('idlistack.env', async (targetApp) => {
            const { cloudUrl } = getConfig();
            try {
                const auth = await ensureCloudAuth();
                if (!auth) return;
                const app = (targetApp && targetApp.slug)
                    ? targetApp
                    : await pickCloudApp(auth.token, cloudUrl, 'Select app to manage environment variables');
                if (!app) return;
                const cur = await requestJSON(cloudUrl, 'GET', `/api/v1/apps/${encodeURIComponent(app.slug)}/env`, auth.token);
                const envMap = Object.assign({}, cur.env || {});
                const action = await vscode.window.showQuickPick([
                    { label: '$(add) Set / Update Variable', id: 'set' },
                    { label: '$(trash) Remove Variable', id: 'del' },
                    { label: '$(eye) Print Keys to Output', id: 'list' }
                ], { placeHolder: `Env vars for ${app.appName} (${Object.keys(envMap).length} defined)` });
                if (!action) return;
                if (action.id === 'list') {
                    output.show(true);
                    output.appendLine(`\n=== Env Vars: ${app.appName} ===`);
                    for (const [k, v] of Object.entries(envMap)) output.appendLine(`${k}=${v}`);
                    return;
                }
                if (action.id === 'set') {
                    const key = await vscode.window.showInputBox({ prompt: 'Variable name (e.g. API_KEY)', ignoreFocusOut: true });
                    if (!key) return;
                    const val = await vscode.window.showInputBox({ prompt: `Value for ${key}`, ignoreFocusOut: true });
                    if (val === undefined) return;
                    envMap[key.trim()] = val;
                } else if (action.id === 'del') {
                    const keys = Object.keys(envMap);
                    if (!keys.length) return vscode.window.showInformationMessage('No custom env vars set.');
                    const k = await vscode.window.showQuickPick(keys, { placeHolder: 'Select variable to delete' });
                    if (!k) return;
                    delete envMap[k];
                }
                await requestJSON(cloudUrl, 'PUT', `/api/v1/apps/${encodeURIComponent(app.slug)}/env`, auth.token, { env: envMap });
                vscode.window.showInformationMessage(`Updated env vars for ${app.appName} and triggered rolling restart.`);
            } catch (e) {
                await handleCloudCommandError('Env update', e);
            }
        }),

        vscode.commands.registerCommand('idlistack.down', async () => {
            const { cloudUrl } = getConfig();
            try {
                const auth = await ensureCloudAuth();
                if (!auth) return;
                const app = await pickCloudApp(auth.token, cloudUrl, 'Select deployment to destroy');
                if (!app) return;
                const confirm = await vscode.window.showWarningMessage(
                    `Destroy "${app.appName}" (${app.namespace}) permanently?`,
                    { modal: true },
                    'Destroy'
                );
                if (confirm !== 'Destroy') return;
                await requestJSON(cloudUrl, 'DELETE', `/api/v1/apps/${encodeURIComponent(app.slug)}`, auth.token);
                sidebarProvider.pushState().catch(() => {});
                vscode.window.showInformationMessage(`Destroyed ${app.appName}.`);
            } catch (e) {
                await handleCloudCommandError('Destroy', e);
            }
        }),

        vscode.commands.registerCommand('idlistack.menu', async () => {
            const { cloudUrl, portalUrl } = getConfig();
            const auth = await getCloudAuth();
            const pick = await vscode.window.showQuickPick([
                { label: '$(layout-sidebar-left) Open Cloud Deploy Widget (Sidebar)', description: 'Interactive Yes/Deploy panel & apps view', cmd: 'idlistack.openPanel' },
                { label: '$(cloud-upload) Deploy Workspace to Cloud', description: 'Inspect, confirm Yes & deploy with public URL', cmd: 'idlistack.up' },
                { label: '$(search) Inspect Stack & Build Plan', description: 'Preview detected runtime & port', cmd: 'idlistack.inspect' },
                { label: '$(server-environment) Check Deployments & URLs', description: 'View live pod status & open app', cmd: 'idlistack.status' },
                { label: '$(output) Stream Live Logs', description: 'Tail container output from K3s', cmd: 'idlistack.logs' },
                { label: '$(symbol-variable) Environment Variables', description: 'Manage app secrets & restart', cmd: 'idlistack.env' },
                { label: '$(dashboard) Open Cloud Web Portal', description: portalUrl, cmd: 'idlistack.admin' },
                { label: '$(trash) Destroy Deployment', description: 'Delete cloud namespace & release', cmd: 'idlistack.down' },
                auth
                    ? { label: '$(sign-out) Sign Out', description: auth.email, cmd: 'idlistack.logout' }
                    : { label: '$(account) Sign In / Create Account', description: cloudUrl, cmd: 'idlistack.login' }
            ], {
                placeHolder: auth
                    ? `IdliStack Cloud — Signed in as ${auth.email}`
                    : `IdliStack Cloud (${cloudUrl}) — Sign in or register to deploy`
            });
            if (pick) vscode.commands.executeCommand(pick.cmd);
        })
    );

    refreshStatusBar();
}

function deactivate() {}

module.exports = { activate, deactivate };
