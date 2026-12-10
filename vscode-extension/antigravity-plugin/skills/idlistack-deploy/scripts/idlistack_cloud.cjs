#!/usr/bin/env node
'use strict';

const fs = require('fs');
const path = require('path');
const os = require('os');
const http = require('http');
const https = require('https');
const zlib = require('zlib');

const DEFAULT_CLOUD_URL = 'https://16.179.218.223.sslip.io';
const MAX_UPLOAD_BYTES = 50 * 1024 * 1024;
const DEFAULT_IGNORE_DIRS = new Set([
    '.git', 'node_modules', '.venv', 'venv', '__pycache__',
    '.next', '.nuxt', 'dist', 'build', 'target', '.idlistack',
    '.vscode-test', '.cache'
]);
const DEFAULT_IGNORE_FILES = new Set(['.DS_Store', 'Thumbs.db']);

function authFilePath() {
    return path.join(os.homedir(), '.idlistack', 'cloud-auth.json');
}

function readAuthFile() {
    const p = authFilePath();
    if (!fs.existsSync(p)) return null;
    try {
        const parsed = JSON.parse(fs.readFileSync(p, 'utf8'));
        if (parsed && parsed.token) return parsed;
    } catch (_) {}
    return null;
}

function writeAuthFile({ token, email, cloudUrl }) {
    const dir = path.join(os.homedir(), '.idlistack');
    fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
    const p = authFilePath();
    const payload = JSON.stringify({
        token,
        email: email || '',
        cloudUrl: (cloudUrl || DEFAULT_CLOUD_URL).replace(/\/+$/, ''),
        updatedAt: new Date().toISOString()
    }, null, 2);
    fs.writeFileSync(p, payload, { mode: 0o600 });
    try { fs.chmodSync(p, 0o600); } catch (_) {}
}

function clearAuthFile() {
    const p = authFilePath();
    if (fs.existsSync(p)) {
        try { fs.unlinkSync(p); } catch (_) {}
    }
}

function getCloudUrl(stored) {
    const raw = process.env.IDLISTACK_CLOUD_URL || (stored && stored.cloudUrl) || DEFAULT_CLOUD_URL;
    return String(raw).replace(/\/+$/, '');
}

function sanitizeAppName(raw) {
    let s = String(raw || 'app').toLowerCase()
        .replace(/_/g, '-')
        .replace(/[^a-z0-9-]+/g, '-')
        .replace(/-+/g, '-')
        .replace(/^-+|-+$/g, '');
    if (s.length > 26) s = s.slice(0, 26).replace(/-+$/, '');
    if (!s) s = 'app';
    if (s[0] >= '0' && s[0] <= '9') s = ('a-' + s).slice(0, 26).replace(/-+$/, '');
    return s;
}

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
    buf.fill(0x20, 148, 156);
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
    const absRoot = path.resolve(rootDir);
    if (!fs.existsSync(absRoot) || !fs.statSync(absRoot).isDirectory()) {
        throw new Error(`Project directory not found: ${absRoot}`);
    }
    const customIgnores = loadIgnoreMatchers(absRoot);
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

    walk(absRoot, '');
    if (fileCount === 0) {
        throw new Error('Workspace has no deployable files.');
    }
    chunks.push(Buffer.alloc(1024, 0));
    const gz = zlib.gzipSync(Buffer.concat(chunks), { level: 6 });
    if (gz.length > MAX_UPLOAD_BYTES) {
        throw new Error(`Compressed workspace (${(gz.length / 1048576).toFixed(1)} MB) exceeds 50 MB limit.`);
    }
    return { archive: gz, fileCount };
}

function requestJSON(baseUrl, method, apiPath, token, bodyObj) {
    return new Promise((resolve, reject) => {
        const url = new URL(apiPath, baseUrl);
        const mod = url.protocol === 'https:' ? https : http;
        const payload = bodyObj !== undefined ? Buffer.from(JSON.stringify(bodyObj), 'utf8') : null;
        const headers = { Accept: 'application/json' };
        if (token) headers.Authorization = `Bearer ${token}`;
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
        req.setTimeout(30000, () => req.destroy(new Error('Request timed out')));
        req.on('error', reject);
        if (payload) req.write(payload);
        req.end();
    });
}

function requestText(baseUrl, method, apiPath, token) {
    return new Promise((resolve, reject) => {
        const url = new URL(apiPath, baseUrl);
        const mod = url.protocol === 'https:' ? https : http;
        const headers = {};
        if (token) headers.Authorization = `Bearer ${token}`;
        const req = mod.request(url, { method, headers }, (res) => {
            const parts = [];
            res.on('data', (c) => parts.push(c));
            res.on('end', () => {
                const raw = Buffer.concat(parts).toString('utf8');
                if (res.statusCode >= 200 && res.statusCode < 300) resolve(raw);
                else reject(new Error(raw || `HTTP ${res.statusCode}`));
            });
        });
        req.setTimeout(30000, () => req.destroy(new Error('Request timed out')));
        req.on('error', reject);
        req.end();
    });
}

function uploadArchiveJSON(baseUrl, apiPath, token, archiveBuf) {
    return new Promise((resolve, reject) => {
        const url = new URL(apiPath, baseUrl);
        const mod = url.protocol === 'https:' ? https : http;
        const headers = {
            Authorization: `Bearer ${token}`,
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
        req.setTimeout(60000, () => req.destroy(new Error('Inspect request timed out')));
        req.on('error', reject);
        req.write(archiveBuf);
        req.end();
    });
}

function streamDeploySSE(baseUrl, apiPath, token, archiveBuf, onEvent) {
    return new Promise((resolve, reject) => {
        const url = new URL(apiPath, baseUrl);
        const mod = url.protocol === 'https:' ? https : http;
        const headers = {
            Authorization: `Bearer ${token}`,
            'Content-Type': 'application/gzip',
            'Content-Length': archiveBuf.length,
            Accept: 'text/event-stream'
        };
        const req = mod.request(url, { method: 'POST', headers }, (res) => {
            if (res.statusCode < 200 || res.statusCode >= 300) {
                const errParts = [];
                res.on('data', (c) => errParts.push(c));
                res.on('end', () => {
                    const raw = Buffer.concat(errParts).toString('utf8');
                    let parsed = {};
                    try { parsed = JSON.parse(raw); } catch (_) {}
                    reject(new Error(parsed.error || raw || `HTTP ${res.statusCode}`));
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
                    for (const line of frame.split('\n')) {
                        if (!line.startsWith('data:')) continue;
                        try {
                            const ev = JSON.parse(line.slice(5).trim());
                            if (onEvent) onEvent(ev);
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
            res.on('error', (err) => {
                if (!settled) { settled = true; reject(err); }
            });
        });
        req.setTimeout(10 * 60 * 1000, () => req.destroy(new Error('Deployment timed out')));
        req.on('error', reject);
        req.write(archiveBuf);
        req.end();
    });
}

function parseFlags(argv) {
    const positional = [];
    const flags = {};
    for (let i = 0; i < argv.length; i++) {
        const a = argv[i];
        if (a.startsWith('--')) {
            const eq = a.indexOf('=');
            if (eq !== -1) {
                flags[a.slice(2, eq)] = a.slice(eq + 1);
            } else {
                const key = a.slice(2);
                const next = argv[i + 1];
                if (next !== undefined && !next.startsWith('--')) {
                    flags[key] = next;
                    i++;
                } else {
                    flags[key] = 'true';
                }
            }
        } else {
            positional.push(a);
        }
    }
    return { positional, flags };
}

function requireAuthOrExit() {
    const stored = readAuthFile();
    const cloudUrl = getCloudUrl(stored);
    if (!stored || !stored.token) {
        console.log(JSON.stringify({ authenticated: false, cloudUrl, error: 'Not logged in to IdliStack Cloud.' }));
        process.exit(2);
    }
    return { token: stored.token, email: stored.email, cloudUrl };
}

async function main() {
    const { positional, flags } = parseFlags(process.argv.slice(2));
    const cmd = positional[0] || '';

    if (cmd === 'auth-status') {
        const stored = readAuthFile();
        const cloudUrl = getCloudUrl(stored);
        if (!stored || !stored.token) {
            console.log(JSON.stringify({ authenticated: false, cloudUrl }, null, 2));
            return;
        }
        try {
            const me = await requestJSON(cloudUrl, 'GET', '/api/v1/auth/me', stored.token);
            console.log(JSON.stringify({
                authenticated: true,
                cloudUrl,
                userId: me.userId,
                email: me.email,
                activeApps: me.activeApps,
                maxApps: me.maxApps
            }, null, 2));
        } catch (err) {
            if (err.statusCode === 401 || err.statusCode === 403) {
                clearAuthFile();
                console.log(JSON.stringify({ authenticated: false, cloudUrl, reason: err.message }, null, 2));
                return;
            }
            console.error(JSON.stringify({ authenticated: false, cloudUrl, error: err.message }));
            process.exit(1);
        }
        return;
    }

    if (cmd === 'login' || cmd === 'register') {
        const cloudUrl = getCloudUrl(null);
        const email = (flags.email || '').trim();
        const password = flags.password || '';
        const fullName = (flags.name || '').trim();
        if (!email || !password) {
            console.error('Missing --email or --password');
            process.exit(1);
        }
        const endpoint = cmd === 'register' ? '/api/v1/auth/register' : '/api/v1/auth/login';
        const body = cmd === 'register' ? { email, password, fullName } : { email, password };
        const res = await requestJSON(cloudUrl, 'POST', endpoint, null, body);
        writeAuthFile({ token: res.token, email: res.email || email, cloudUrl });
        const me = await requestJSON(cloudUrl, 'GET', '/api/v1/auth/me', res.token).catch(() => ({}));
        console.log(JSON.stringify({
            authenticated: true,
            cloudUrl,
            userId: res.userId || me.userId,
            email: res.email || email,
            activeApps: me.activeApps ?? 0,
            maxApps: me.maxApps ?? res.maxApps ?? 5
        }, null, 2));
        return;
    }

    if (cmd === 'save-token') {
        const cloudUrl = getCloudUrl(null);
        const token = (flags.token || '').trim();
        if (!token) {
            console.error('Missing --token');
            process.exit(1);
        }
        const me = await requestJSON(cloudUrl, 'GET', '/api/v1/auth/me', token);
        writeAuthFile({ token, email: me.email, cloudUrl });
        console.log(JSON.stringify({
            authenticated: true,
            cloudUrl,
            userId: me.userId,
            email: me.email,
            activeApps: me.activeApps,
            maxApps: me.maxApps
        }, null, 2));
        return;
    }

    if (cmd === 'logout') {
        clearAuthFile();
        console.log(JSON.stringify({ authenticated: false, loggedOut: true }));
        return;
    }

    if (cmd === 'inspect') {
        const { token, cloudUrl } = requireAuthOrExit();
        const dir = positional[1] || process.cwd();
        const defaultName = sanitizeAppName(path.basename(path.resolve(dir)));
        const { archive, fileCount } = packWorkspaceTarGz(dir);
        const plan = await uploadArchiveJSON(cloudUrl, '/api/v1/inspect', token, archive);
        console.log(JSON.stringify({
            suggestedAppName: defaultName,
            fileCount,
            archiveBytes: archive.length,
            ...plan
        }, null, 2));
        return;
    }

    if (cmd === 'deploy') {
        const { token, cloudUrl } = requireAuthOrExit();
        const dir = positional[1] || process.cwd();
        const rawName = positional[2] || path.basename(path.resolve(dir));
        const appName = sanitizeAppName(rawName);
        const { archive, fileCount } = packWorkspaceTarGz(dir);
        console.log(`[idlistack] Packed ${fileCount} files (${(archive.length / 1024).toFixed(1)} KB). Uploading ${appName} to ${cloudUrl}...`);
        const portSuffix = flags.port ? `&port=${encodeURIComponent(flags.port)}` : '';
        const result = await streamDeploySSE(
            cloudUrl,
            `/api/v1/deploy?name=${encodeURIComponent(appName)}${portSuffix}`,
            token,
            archive,
            (ev) => {
                if (ev.type === 'log' && ev.text) console.log(ev.text);
            }
        );
        let live = null;
        if (result.app && result.app.slug) {
            live = await requestJSON(cloudUrl, 'GET', `/api/v1/apps/${encodeURIComponent(result.app.slug)}`, token).catch(() => null);
        }
        console.log('DEPLOY_RESULT_JSON: ' + JSON.stringify({
            url: result.url,
            app: result.app,
            live
        }, null, 2));
        return;
    }

    if (cmd === 'apps') {
        const { token, cloudUrl } = requireAuthOrExit();
        const res = await requestJSON(cloudUrl, 'GET', '/api/v1/apps', token);
        console.log(JSON.stringify(res, null, 2));
        return;
    }

    if (cmd === 'status') {
        const { token, cloudUrl } = requireAuthOrExit();
        const slug = sanitizeAppName(positional[1] || '');
        const res = await requestJSON(cloudUrl, 'GET', `/api/v1/apps/${encodeURIComponent(slug)}`, token);
        console.log(JSON.stringify(res, null, 2));
        return;
    }

    if (cmd === 'logs') {
        const { token, cloudUrl } = requireAuthOrExit();
        const slug = sanitizeAppName(positional[1] || '');
        const tail = Number(flags.tail || 150);
        const txt = await requestText(cloudUrl, 'GET', `/api/v1/apps/${encodeURIComponent(slug)}/logs?tail=${tail}&follow=0`, token);
        process.stdout.write(txt);
        return;
    }

    if (cmd === 'env-list') {
        const { token, cloudUrl } = requireAuthOrExit();
        const slug = sanitizeAppName(positional[1] || '');
        const res = await requestJSON(cloudUrl, 'GET', `/api/v1/apps/${encodeURIComponent(slug)}/env`, token);
        console.log(JSON.stringify(res, null, 2));
        return;
    }

    if (cmd === 'env-set' || cmd === 'env-del') {
        const { token, cloudUrl } = requireAuthOrExit();
        const slug = sanitizeAppName(positional[1] || '');
        const key = (positional[2] || '').trim();
        if (!key) {
            console.error('Missing env var key');
            process.exit(1);
        }
        const cur = await requestJSON(cloudUrl, 'GET', `/api/v1/apps/${encodeURIComponent(slug)}/env`, token);
        const envMap = Object.assign({}, cur.env || {});
        if (cmd === 'env-set') envMap[key] = positional[3] ?? '';
        else delete envMap[key];
        const updated = await requestJSON(cloudUrl, 'PUT', `/api/v1/apps/${encodeURIComponent(slug)}/env`, token, { env: envMap });
        console.log(JSON.stringify(updated, null, 2));
        return;
    }

    if (cmd === 'destroy') {
        const { token, cloudUrl } = requireAuthOrExit();
        const slug = sanitizeAppName(positional[1] || '');
        const res = await requestJSON(cloudUrl, 'DELETE', `/api/v1/apps/${encodeURIComponent(slug)}`, token);
        console.log(JSON.stringify(res, null, 2));
        return;
    }

    console.error('Usage: idlistack_cloud.mjs <auth-status|login|register|save-token|logout|inspect|deploy|apps|status|logs|env-list|env-set|env-del|destroy> ...');
    process.exit(1);
}

main().catch((err) => {
    console.error(err && err.message ? err.message : String(err));
    process.exit(1);
});
