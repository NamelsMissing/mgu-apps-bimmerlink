'use strict';
const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const net = require('node:net');
const os = require('node:os');
const path = require('node:path');
const relay = require('../apps/noahg_obdbridge/tasu-relay');

const app = path.join(__dirname, '..', 'apps', 'noahg_obdbridge');
const native = path.join(__dirname, '..', 'native', 'hu-obd-adapter');

test('app TASU session code is byte-identical to the service helper', () => {
    for (const name of ['tasu-worker.js', 'tasu-lock.js']) {
        assert.equal(fs.readFileSync(path.join(app, name), 'utf8'), fs.readFileSync(path.join(native, name), 'utf8'), name);
    }
});

test('relay finds the installed interface config above the app source', () => {
    const want = '/var/opt/public/oap/oap_12345/someipInterfaces/com_harman_infotainment_systemfunctions_tasu_tasu_InternalTasu.json';
    assert.equal(relay.findConfig('/var/opt/public/oap/oap_12345/source/javascript', f => f === want), want);
    assert.equal(relay.findConfig('/tmp/x', () => false), null);
});

function fakeBinding(onRequest) {
    const proxy = {
        listeners: [], available: [],
        init() { return Promise.resolve(); },
        subscribe(o) { this.listeners.push(o.onReceive); return Promise.resolve(); },
        subscribeToAvailability(fn) { this.available.push(fn); return Promise.resolve(); },
        isAvailable() { return true; },
        callMethod(name, params) { assert.equal(name, 'sendTasuRequest'); setTimeout(() => onRequest(params, proxy), 5); return Promise.resolve('NO_ERROR'); },
        shutdown() { return Promise.resolve(); },
    };
    return { proxy, someip: { buildProxy(cfg, instance) { assert.equal(instance, 'SystemFunctionsInternalTasuInst1'); return Promise.resolve(proxy); } } };
}

function lines(sock, onLine) {
    let text = '';
    sock.on('data', d => { text += d; let i; while ((i = text.indexOf('\n')) >= 0) { onLine(JSON.parse(text.slice(0, i))); text = text.slice(i + 1); } });
}

test('relay executes service frames through the app TASU proxy', async t => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'obd-relay-'));
    const cfgFile = path.join(dir, 'tasu.json');
    fs.writeFileSync(cfgFile, '{}');
    const socket = path.join(dir, 'relay.sock');
    const calls = [];
    const { someip } = fakeBinding((params, proxy) => {
        calls.push(params);
        const header = Buffer.alloc(9); header[6] = 0x12;
        const uds = Buffer.concat([Buffer.from([0x62, 0xf1, 0x90]), Buffer.from('WBA12345678901234')]);
        proxy.listeners.forEach(fn => fn({ errorCode: 0, udsResponse: Buffer.concat([header, uds]) }));
    });
    const received = [];
    let service;
    const server = net.createServer(c => {
        service = c;
        lines(c, m => received.push(m));
    });
    await new Promise(r => server.listen(socket, r));
    const client = relay.start({ socket, configFile: cfgFile, someip, acquire: () => Promise.resolve({ release() {} }), retryMs: 20 });
    t.after(() => { client.stop(); server.close(); fs.rmSync(dir, { recursive: true, force: true }); });
    const until = async predicate => { const end = Date.now() + 2000; while (!predicate()) { if (Date.now() > end) throw new Error('timeout ' + JSON.stringify(received)); await new Promise(r => setTimeout(r, 5)); } };
    await until(() => received.some(m => m.type === 'hello'));
    service.write(JSON.stringify({ op: 'open', rid: 1 }) + '\n');
    await until(() => received.some(m => m.rid === 1 && m.type === 'ready'));
    assert(received.some(m => m.rid === 1 && m.stage === 'subscribed'));
    const req = Buffer.from([0, 0, 0, 5, 0, 1, 0xf4, 0x12, 0x22, 0xf1, 0x90]).toString('hex');
    service.write(JSON.stringify({ op: 'frame', rid: 1, hex: req }) + '\n');
    await until(() => received.filter(m => m.rid === 1 && m.type === 'frame').length >= 2);
    assert.equal(calls.length, 1);
    assert.equal(calls[0].targetAddress, 0x12);
    assert.equal(calls[0].serviceID, 0x22);
    const frames = received.filter(m => m.type === 'frame').map(m => Buffer.from(m.hex, 'hex'));
    assert.equal(frames[0].readUInt16BE(4), 2);
    assert.equal(frames[1].readUInt16BE(4), 1);
    assert.equal(frames[1].slice(11).toString(), 'WBA12345678901234');
    // Reconnects after the service restarts.
    service.destroy();
    received.length = 0;
    await until(() => received.some(m => m.type === 'hello'));
    assert(client.connected());
});

test('relay reports proxy failures to the service', async t => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'obd-relay-'));
    const socket = path.join(dir, 'relay.sock');
    const received = [];
    let service;
    const server = net.createServer(c => { service = c; lines(c, m => received.push(m)); });
    await new Promise(r => server.listen(socket, r));
    const client = relay.start({ socket, configFile: path.join(dir, 'missing.json'), retryMs: 20 });
    t.after(() => { client.stop(); server.close(); fs.rmSync(dir, { recursive: true, force: true }); });
    const end = Date.now() + 2000;
    while (!service || !received.length) { if (Date.now() > end) throw new Error('no connect'); await new Promise(r => setTimeout(r, 5)); }
    service.write(JSON.stringify({ op: 'open', rid: 7 }) + '\n');
    while (!received.some(m => m.rid === 7)) { if (Date.now() > end) throw new Error('no reply'); await new Promise(r => setTimeout(r, 5)); }
    assert.deepEqual(received.find(m => m.rid === 7), { rid: 7, type: 'error', code: 'config_invalid' });
});

test('app warns against the service version it requires', () => {
    const manifest = require('../apps/noahg_obdbridge/app.json');
    const main = fs.readFileSync(path.join(app, 'main.js'), 'utf8');
    assert.equal(main.match(/const SERVICE_VERSION = '([^']+)'/)[1], manifest.requires['mgu-obd-adapter']);
    assert.equal(manifest.mguAppStartType, 'autostart');
});
