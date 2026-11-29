'use strict';
// Runs inside the OBD Bridge app process, which MainApp starts with the app's
// generated SOME/IP identity. This is the path the owner's working TASU apps
// use. The root service sends diagnostic frames over a group-restricted Unix
// socket; each frame is executed with the same serialized session logic as
// the legacy standalone helper (tasu-worker.js, kept byte-identical).
// Node 8 compatible: no optional chaining, nullish coalescing or object spread.
const net = require('net');
const fs = require('fs');
const path = require('path');
const { createSession, loadSomeip } = require('./tasu-worker');
const sharedTASU = require('./tasu-lock');

const SOCKET = '/run/mgu-obd-adapter/tasu-relay.sock';
const IFACE_FILE = 'com_harman_infotainment_systemfunctions_tasu_tasu_InternalTasu.json';
const INSTANCE = 'SystemFunctionsInternalTasuInst1';

function findConfig(start, exists) {
    exists = exists || fs.existsSync;
    let dir = start;
    for (let i = 0; i < 6; i++) {
        const file = path.join(dir, 'someipInterfaces', IFACE_FILE);
        if (exists(file)) return file;
        const up = path.dirname(dir);
        if (up === dir) break;
        dir = up;
    }
    return null;
}

function loadBinding(root) {
    try { return require('someip'); } catch (e) { return loadSomeip(root); }
}

// Shared native proxy: built once, one response subscription, replies offered
// to every open session (each ignores replies it does not own).
function createProvider(options) {
    let proxy = null, building = null, available = false;
    const sessions = new Set();
    const tick = fn => new Promise((resolve, reject) => setImmediate(() => {
        try { Promise.resolve(fn()).then(resolve, reject); } catch (e) { reject(e); }
    }));
    function setAvailable(value) {
        available = !!value;
        sessions.forEach(s => s.availability(available));
    }
    function get() {
        if (proxy) return Promise.resolve(proxy);
        if (building) return building;
        building = (async () => {
            const cfgFile = options.configFile || findConfig(options.root || __dirname);
            if (!cfgFile) throw Object.assign(new Error('config'), { code: 'config_missing' });
            let cfg, someip, p;
            try { cfg = JSON.parse(fs.readFileSync(cfgFile, 'utf8')); }
            catch (e) { throw Object.assign(new Error('config'), { code: 'config_invalid' }); }
            try { someip = options.someip || loadBinding(path.dirname(path.dirname(cfgFile))); }
            catch (e) { throw Object.assign(new Error('module'), { code: 'module_load_failed' }); }
            try { p = await tick(() => someip.buildProxy(cfg, INSTANCE).then(px => px.init().then(() => px))); }
            catch (e) { throw Object.assign(new Error('proxy'), { code: 'proxy_init_failed' }); }
            try {
                await tick(() => p.subscribe({ name: 'sendTasuResponse', onReceive: v => sessions.forEach(s => s.reply(v)) }));
                await tick(() => p.subscribeToAvailability(() => {
                    setImmediate(() => setAvailable(typeof p.isAvailable === 'function' ? p.isAvailable() : true));
                }));
            } catch (e) { throw Object.assign(new Error('subscribe'), { code: 'subscribe_failed' }); }
            proxy = p;
            if (typeof p.isAvailable === 'function') setAvailable(p.isAvailable());
            return p;
        })();
        building.catch(() => { building = null; });
        return building;
    }
    return {
        get,
        add(session) { sessions.add(session); if (proxy) session.availability(available); },
        remove(session) { sessions.delete(session); },
        shutdown() {
            sessions.clear();
            const p = proxy; proxy = null;
            if (p && p.shutdown) return tick(() => p.shutdown()).catch(() => {});
            return Promise.resolve();
        },
    };
}

function start(options) {
    options = options || {};
    const log = options.log || { info() {}, warn() {} };
    const provider = options.provider || createProvider(options);
    const connect = options.connect || (() => net.createConnection(options.socket || SOCKET));
    const acquire = options.acquire || (() => sharedTASU.acquire());
    const retryMs = options.retryMs || 3000;
    let socket = null, stopped = false, timer = null, connected = false, warned = false;
    const sessions = new Map();

    function closeAll() {
        sessions.forEach(s => { s.stop(); provider.remove(s); });
        sessions.clear();
    }
    function schedule() {
        if (stopped) return;
        clearTimeout(timer);
        timer = setTimeout(open, retryMs);
    }
    function open() {
        if (stopped) return;
        let text = '';
        const sock = socket = connect();
        const send = value => { if (socket === sock && !sock.destroyed) sock.write(JSON.stringify(value) + '\n'); };
        sock.on('connect', () => {
            connected = true; warned = false;
            log.info('TASU relay connected to OBD Bridge service');
            send({ type: 'hello', rid: 0 });
        });
        sock.on('data', chunk => {
            text += chunk.toString('utf8');
            if (text.length > 4 * 1024 * 1024) { sock.destroy(); return; }
            let i;
            while ((i = text.indexOf('\n')) >= 0) {
                const line = text.slice(0, i); text = text.slice(i + 1);
                let m;
                try { m = JSON.parse(line); } catch (e) { sock.destroy(); return; }
                handle(m, send);
            }
        });
        sock.on('error', e => {
            if (!warned) { log.warn('TASU relay: service socket unavailable (' + (e && e.code || e) + ')'); warned = true; }
        });
        sock.on('close', () => {
            if (socket !== sock) return;
            socket = null;
            if (connected) log.info('TASU relay disconnected');
            connected = false;
            closeAll();
            schedule();
        });
    }
    function handle(m, send) {
        if (!m || typeof m.rid !== 'number' || m.rid < 1) return;
        const rid = m.rid;
        if (m.op === 'open') {
            if (sessions.has(rid)) return;
            const session = createSession({ callMethod: (name, params, timeout) => provider.get().then(p => p.callMethod(name, params, timeout)) },
                value => {
                    send(Object.assign({}, value, { rid }));
                    if (value.type === 'error') { const s = sessions.get(rid); if (s) { s.stop(); provider.remove(s); sessions.delete(rid); } }
                }, { acquire });
            sessions.set(rid, session);
            provider.get().then(() => {
                if (!sessions.has(rid)) return;
                send({ rid, type: 'tasu_trace', stage: 'subscribed' });
                provider.add(session);
            }, e => {
                if (!sessions.has(rid)) return;
                sessions.delete(rid); session.stop();
                send({ rid, type: 'error', code: e && e.code || 'proxy_init_failed' });
            });
        } else if (m.op === 'frame') {
            const s = sessions.get(rid);
            if (s) s.enqueue(m.hex, m.reportComplete === true);
        } else if (m.op === 'close') {
            const s = sessions.get(rid);
            if (s) { s.stop(); provider.remove(s); sessions.delete(rid); }
        }
    }
    open();
    return {
        connected: () => connected,
        stop() {
            stopped = true; clearTimeout(timer); closeAll();
            if (socket) { const s = socket; socket = null; s.destroy(); }
            return provider.shutdown();
        },
    };
}

module.exports = { start, createProvider, findConfig, SOCKET };
