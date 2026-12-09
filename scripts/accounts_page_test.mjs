import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { runInNewContext } from 'node:vm';

const html = readFileSync(new URL('../internal/agy/assets/accounts_page.html', import.meta.url), 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
const origin = 'http://localhost:8317';
const host = new URL(origin).host;
const userAgent = 'test-browser';
const managementKey = 'fixture-management-key';

function rememberedLogin(apiBase) {
  const json = JSON.stringify({ state: { apiBase, managementKey, rememberPassword: true }, version: 0 });
  const salt = Buffer.from(`cli-proxy-api-webui::secure-storage|${host}`);
  const bytes = Buffer.from(json);
  for (let i = 0; i < bytes.length; i++) bytes[i] ^= salt[i % salt.length];
  return `enc::v2::${bytes.toString('base64')}`;
}

async function accountsPageRequests(login) {
  const requests = [];
  const element = {
    classList: { add() {}, toggle() {} },
    addEventListener() {}, removeAttribute() {}, setAttribute() {}, replaceChildren() {}, append() {},
  };
  const window = {};
  window.parent = window;
  runInNewContext(script, {
    window, TextEncoder, TextDecoder, atob, URL,
    document: { getElementById: () => element, createElement: () => element, createTextNode: (text) => text },
    location: { host, origin }, navigator: { userAgent },
    localStorage: { getItem: (key) => key === 'cli-proxy-auth' ? login : null },
    fetch: async (url, { headers }) => {
      requests.push({ url, authorization: headers.Authorization });
      return { ok: true, json: async () => ({ accounts: [] }) };
    },
  });
  await new Promise(setImmediate);
  return requests;
}

test('reuses a same-origin CPAMC v2 remembered login', async () => {
  assert.deepEqual(await accountsPageRequests(rememberedLogin(origin)), [
    { url: '/v0/management/agy/accounts', authorization: `Bearer ${managementKey}` },
  ]);
});

test('does not send a remembered key for a different origin', async () => {
  assert.deepEqual(await accountsPageRequests(rememberedLogin('http://127.0.0.1:8317')), []);
});

test('shows and copies the raw sign-in URL and clears it on cancel', async () => {
  const signInUrl = 'https://accounts.google.com/o/oauth2/v2/auth?client_id=test&state=abc123';
  const elements = new Map();
  const makeEl = (id = '') => {
    const classes = new Set();
    const listeners = new Map();
    return {
      id,
      value: '',
      href: '',
      textContent: '',
      disabled: false,
      checked: false,
      open: false,
      className: '',
      classList: {
        add: (...names) => names.forEach((n) => classes.add(n)),
        remove: (...names) => names.forEach((n) => classes.delete(n)),
        toggle: (name, force) => (force === undefined ? (classes.has(name) ? classes.delete(name) : classes.add(name)) : (force ? classes.add(name) : classes.delete(name))),
        contains: (name) => classes.has(name),
      },
      addEventListener: (type, fn) => {
        if (!listeners.has(type)) listeners.set(type, []);
        listeners.get(type).push(fn);
      },
      dispatch: async (type, ev = { preventDefault() {} }) => {
        for (const fn of listeners.get(type) || []) await fn(ev);
      },
      removeAttribute(attr) { if (attr === 'href') this.href = ''; },
      setAttribute() {},
      replaceChildren() {},
      append() {},
      focus() {},
      select() {},
      close() {},
    };
  };
  const getElementById = (id) => {
    if (!elements.has(id)) elements.set(id, makeEl(id));
    return elements.get(id);
  };
  const copied = [];
  const window = {};
  window.parent = window;
  runInNewContext(script, {
    window, TextEncoder, TextDecoder, atob, URL, setTimeout, clearTimeout,
    document: { getElementById, createElement: () => makeEl(), createTextNode: (text) => text },
    location: { host, origin },
    navigator: {
      userAgent,
      clipboard: { writeText: async (text) => { copied.push(text); } },
    },
    localStorage: { getItem: (key) => (key === 'cli-proxy-auth' ? rememberedLogin(origin) : null) },
    fetch: async (url) => {
      if (url === '/v0/management/agy/accounts') return { ok: true, json: async () => ({ accounts: [] }) };
      if (url === '/v8/management/oauth/auth-url?provider=agy') {
        return { ok: true, json: async () => ({ url: signInUrl, state: 'st-1' }) };
      }
      if (url.startsWith('/v8/management/oauth/session?state=')) return { ok: true, json: async () => ({ ok: true }) };
      throw new Error(`unexpected fetch: ${url}`);
    },
  });
  await new Promise(setImmediate);

  await getElementById('addBtn').dispatch('click');
  assert.equal(getElementById('loginUrlInput').value, signInUrl);
  assert.equal(getElementById('loginLink').href, signInUrl);
  assert.equal(getElementById('loginUrlRow').classList.contains('hidden'), false);

  await getElementById('copyLoginUrlBtn').dispatch('click');
  assert.deepEqual(copied, [signInUrl]);
  assert.equal(getElementById('copyLoginUrlBtn').textContent, 'Copied');

  await getElementById('cancelBtn').dispatch('click');
  assert.equal(getElementById('loginUrlInput').value, '');
  assert.equal(getElementById('loginLink').href, '');
  assert.equal(getElementById('loginUrlRow').classList.contains('hidden'), true);
  assert.equal(getElementById('copyLoginUrlBtn').textContent, 'Copy URL');
});

test('ignores stale copy completion after cancel and restart', async () => {
  const urls = [
    'https://accounts.google.com/o/oauth2/v2/auth?client_id=test&state=first',
    'https://accounts.google.com/o/oauth2/v2/auth?client_id=test&state=second',
  ];
  let loginCall = 0;
  let resolveCopy;
  let execCommandCalls = 0;
  const elements = new Map();
  const makeEl = (id = '') => {
    const classes = new Set();
    const listeners = new Map();
    return {
      id,
      value: '',
      href: '',
      textContent: '',
      disabled: false,
      checked: false,
      open: false,
      className: '',
      classList: {
        add: (...names) => names.forEach((n) => classes.add(n)),
        remove: (...names) => names.forEach((n) => classes.delete(n)),
        toggle: (name, force) => (force === undefined ? (classes.has(name) ? classes.delete(name) : classes.add(name)) : (force ? classes.add(name) : classes.delete(name))),
        contains: (name) => classes.has(name),
      },
      addEventListener: (type, fn) => {
        if (!listeners.has(type)) listeners.set(type, []);
        listeners.get(type).push(fn);
      },
      dispatch: async (type, ev = { preventDefault() {} }) => {
        for (const fn of listeners.get(type) || []) await fn(ev);
      },
      removeAttribute(attr) { if (attr === 'href') this.href = ''; },
      setAttribute() {},
      replaceChildren() {},
      append() {},
      focus() {},
      select() {},
      close() {},
    };
  };
  const getElementById = (id) => {
    if (!elements.has(id)) elements.set(id, makeEl(id));
    return elements.get(id);
  };
  const window = {};
  window.parent = window;
  runInNewContext(script, {
    window, TextEncoder, TextDecoder, atob, URL, setTimeout, clearTimeout,
    document: {
      getElementById,
      createElement: () => makeEl(),
      createTextNode: (text) => text,
      execCommand: () => { execCommandCalls += 1; return true; },
    },
    location: { host, origin },
    navigator: {
      userAgent,
      clipboard: { writeText: () => new Promise((resolve) => { resolveCopy = resolve; }) },
    },
    localStorage: { getItem: (key) => (key === 'cli-proxy-auth' ? rememberedLogin(origin) : null) },
    fetch: async (url) => {
      if (url === '/v0/management/agy/accounts') return { ok: true, json: async () => ({ accounts: [] }) };
      if (url === '/v8/management/oauth/auth-url?provider=agy') {
        const nextUrl = urls[loginCall];
        loginCall += 1;
        return { ok: true, json: async () => ({ url: nextUrl, state: `st-${loginCall}` }) };
      }
      if (url.startsWith('/v8/management/oauth/session?state=')) return { ok: true, json: async () => ({ ok: true }) };
      throw new Error(`unexpected fetch: ${url}`);
    },
  });
  await new Promise(setImmediate);

  await getElementById('addBtn').dispatch('click');
  const pendingCopy = getElementById('copyLoginUrlBtn').dispatch('click');
  await getElementById('cancelBtn').dispatch('click');
  await getElementById('addBtn').dispatch('click');
  assert.equal(getElementById('loginUrlInput').value, urls[1]);
  assert.equal(getElementById('copyLoginUrlBtn').textContent, 'Copy URL');

  resolveCopy();
  await pendingCopy;
  assert.equal(getElementById('copyLoginUrlBtn').textContent, 'Copy URL');
  assert.equal(execCommandCalls, 0);
});

test('renders runtime cooldown/ToS badges, models count, and resets cooldown', async () => {
  const elements = new Map();
  const makeEl = (tag = '', id = '') => {
    const classes = new Set();
    const listeners = new Map();
    const attrs = new Map();
    const children = [];
    return {
      tag, id, value: '', href: '', textContent: '', disabled: false, checked: false, open: false, className: '',
      children,
      attrs,
      classList: {
        add: (...names) => names.forEach((n) => classes.add(n)),
        remove: (...names) => names.forEach((n) => classes.delete(n)),
        toggle: (name, force) => (force === undefined ? (classes.has(name) ? classes.delete(name) : classes.add(name)) : (force ? classes.add(name) : classes.delete(name))),
        contains: (name) => classes.has(name),
      },
      addEventListener: (type, fn) => {
        if (!listeners.has(type)) listeners.set(type, []);
        listeners.get(type).push(fn);
      },
      dispatch: async (type, ev = { preventDefault() {} }) => {
        for (const fn of listeners.get(type) || []) await fn(ev);
      },
      removeAttribute(attr) { attrs.delete(attr); if (attr === 'href') this.href = ''; },
      setAttribute(k, v) { attrs.set(k, v); },
      replaceChildren(...nodes) { children.length = 0; children.push(...nodes); },
      append(...nodes) { children.push(...nodes); },
      focus() {}, select() {}, close() {},
    };
  };
  const getElementById = (id) => {
    if (!elements.has(id)) elements.set(id, makeEl('div', id));
    return elements.get(id);
  };
  const collectText = (node) => {
    if (typeof node === 'string') return node;
    if (!node) return '';
    return [node.textContent || '', ...(node.children || []).map(collectText)].filter(Boolean).join(' ');
  };
  const findButton = (node, label) => {
    if (!node || typeof node === 'string') return null;
    if (node.tag === 'button' && collectText(node).trim() === label) return node;
    for (const c of node.children || []) {
      const found = findButton(c, label);
      if (found) return found;
    }
    return null;
  };

  const calls = [];
  let resetDone = false;
  const window = {};
  window.parent = window;
  runInNewContext(script, {
    window, TextEncoder, TextDecoder, atob, URL, setTimeout, clearTimeout, Date,
    document: {
      getElementById,
      createElement: (tag) => makeEl(tag),
      createTextNode: (text) => text,
    },
    location: { host, origin },
    navigator: { userAgent },
    localStorage: { getItem: (key) => (key === 'cli-proxy-auth' ? rememberedLogin(origin) : null) },
    fetch: async (url, init = {}) => {
      calls.push({ url, method: init.method || 'GET', body: init.body ? JSON.parse(init.body) : null });
      if (url === '/v0/management/agy/accounts') {
        return {
          ok: true,
          json: async () => ({
            tracking: true,
            accounts: [
              {
                auth_index: 'idx-cool',
                file: 'antigravity-cool.json',
                email: 'cool@example.com',
                signed_in: true,
                disabled: false,
                unavailable: !resetDone,
                status: resetDone ? 'active' : 'cooldown',
                status_message: resetDone ? '' : 'quota exhausted',
                next_retry_after: resetDone ? '' : '2099-01-01T00:00:00Z',
                models: ['agy/gemini-4-neon', 'agy/claude-opus-5-5'],
                groups: [],
              },
              {
                auth_index: 'idx-tos',
                file: 'antigravity-tos.json',
                email: 'tos@example.com',
                signed_in: true,
                disabled: true,
                status: 'disabled',
                status_message: 'tos_violation: This service has been disabled in this account',
                groups: [],
              },
            ],
          }),
        };
      }
      if (url === '/v0/management/agy/accounts/reset-cooldown' && init.method === 'POST') {
        resetDone = true;
        return { ok: true, json: async () => ({ status: 'ok', auth_index: 'idx-cool', host_reset: true, local_cleared: 1 }) };
      }
      throw new Error(`unexpected fetch: ${init.method} ${url}`);
    },
  });
  await new Promise(setImmediate);

  const list = getElementById('accounts');
  const rendered = collectText(list);
  assert.match(rendered, /Cooldown/);
  assert.match(rendered, /2 registered models/);
  assert.match(rendered, /quota exhausted/);
  assert.match(rendered, /ToS disabled/);

  const resetBtn = findButton(list, 'Reset cooldown');
  assert.ok(resetBtn, 'expected Reset cooldown button on cooling account');
  await resetBtn.dispatch('click');
  await new Promise(setImmediate);

  const postCall = calls.find((c) => c.url === '/v0/management/agy/accounts/reset-cooldown');
  assert.deepEqual(postCall, {
    url: '/v0/management/agy/accounts/reset-cooldown',
    method: 'POST',
    body: { auth_index: 'idx-cool', file: 'antigravity-cool.json' },
  });
  assert.equal(findButton(getElementById('accounts'), 'Reset cooldown'), null);
});

test('renders Verification required badge and Verify account link while respecting hideEmail', async () => {
  const verifyUrl = 'https://accounts.google.com/v3/signin/continue?plt=panel-plt';
  const elements = new Map();
  const makeEl = (tag = '', id = '') => {
    const classes = new Set();
    const listeners = new Map();
    const attrs = new Map();
    const children = [];
    return {
      tag, id, value: '', href: '', textContent: '', disabled: false, checked: false, open: false, className: '',
      children, attrs,
      classList: {
        add: (...names) => names.forEach((n) => classes.add(n)),
        remove: (...names) => names.forEach((n) => classes.delete(n)),
        toggle: (name, force) => (force === undefined ? (classes.has(name) ? classes.delete(name) : classes.add(name)) : (force ? classes.add(name) : classes.delete(name))),
        contains: (name) => classes.has(name),
      },
      addEventListener: (type, fn) => {
        if (!listeners.has(type)) listeners.set(type, []);
        listeners.get(type).push(fn);
      },
      dispatch: async (type, ev = { preventDefault() {} }) => {
        for (const fn of listeners.get(type) || []) await fn(ev);
      },
      removeAttribute(attr) { attrs.delete(attr); if (attr === 'href') this.href = ''; },
      setAttribute(k, v) { attrs.set(k, v); },
      replaceChildren(...nodes) { children.length = 0; children.push(...nodes); },
      append(...nodes) { children.push(...nodes); },
      focus() {}, select() {}, close() {},
    };
  };
  const getElementById = (id) => {
    if (!elements.has(id)) elements.set(id, makeEl('div', id));
    return elements.get(id);
  };
  const collectText = (node) => {
    if (typeof node === 'string') return node;
    if (!node) return '';
    return [node.textContent || '', ...(node.children || []).map(collectText)].filter(Boolean).join(' ');
  };
  const findLink = (node, label) => {
    if (!node || typeof node === 'string') return null;
    if (node.tag === 'a' && collectText(node).trim() === label) return node;
    for (const c of node.children || []) {
      const found = findLink(c, label);
      if (found) return found;
    }
    return null;
  };
  const window = {};
  window.parent = window;
  runInNewContext(script, {
    window, TextEncoder, TextDecoder, atob, URL, setTimeout, clearTimeout, Date,
    document: {
      getElementById,
      createElement: (tag) => makeEl(tag),
      createTextNode: (text) => text,
    },
    location: { host, origin },
    navigator: { userAgent },
    localStorage: { getItem: (key) => (key === 'cli-proxy-auth' ? rememberedLogin(origin) : null) },
    fetch: async (url) => {
      if (url === '/v0/management/agy/accounts') {
        return {
          ok: true,
          json: async () => ({
            tracking: true,
            accounts: [
              {
                auth_index: 'idx-verify',
                file: 'antigravity-verify.json',
                email: 'verify@example.com',
                signed_in: true,
                disabled: false,
                unavailable: true,
                status: 'cooldown',
                status_message: `Account verification required: Please verify your account in your browser to continue: ${verifyUrl}`,
                groups: [],
              },
            ],
          }),
        };
      }
      throw new Error(`unexpected fetch: ${url}`);
    },
  });
  await new Promise(setImmediate);

  const list = getElementById('accounts');
  assert.match(collectText(list), /Verification required/);
  const link = findLink(list, 'Verify account');
  assert.ok(link, 'expected Verify account link');
  assert.equal(link.attrs.get('href'), verifyUrl);

  getElementById('privacyToggle').checked = true;
  await getElementById('privacyToggle').dispatch('change');
  assert.equal(findLink(getElementById('accounts'), 'Verify account'), null);
});

test('surfaces quota verification challenge from Show limits without disconnecting', async () => {
  const verifyUrl = 'https://accounts.google.com/v3/signin/continue?plt=limits-plt';
  const elements = new Map();
  const makeEl = (tag = '', id = '') => {
    const classes = new Set();
    const listeners = new Map();
    const attrs = new Map();
    const children = [];
    return {
      tag, id, value: '', href: '', textContent: '', disabled: false, checked: false, open: false, className: '',
      children, attrs,
      classList: {
        add: (...names) => names.forEach((n) => classes.add(n)),
        remove: (...names) => names.forEach((n) => classes.delete(n)),
        toggle: (name, force) => (force === undefined ? (classes.has(name) ? classes.delete(name) : classes.add(name)) : (force ? classes.add(name) : classes.delete(name))),
        contains: (name) => classes.has(name),
      },
      addEventListener: (type, fn) => {
        if (!listeners.has(type)) listeners.set(type, []);
        listeners.get(type).push(fn);
      },
      dispatch: async (type, ev = { preventDefault() {} }) => {
        for (const fn of listeners.get(type) || []) await fn(ev);
      },
      removeAttribute(attr) { attrs.delete(attr); if (attr === 'href') this.href = ''; },
      setAttribute(k, v) { attrs.set(k, v); },
      replaceChildren(...nodes) { children.length = 0; children.push(...nodes); },
      append(...nodes) { children.push(...nodes); },
      focus() {}, select() {}, close() {},
    };
  };
  const getElementById = (id) => {
    if (!elements.has(id)) elements.set(id, makeEl('div', id));
    return elements.get(id);
  };
  const collectText = (node) => {
    if (typeof node === 'string') return node;
    if (!node) return '';
    return [node.textContent || '', ...(node.children || []).map(collectText)].filter(Boolean).join(' ');
  };
  const findByTagAndLabel = (node, tag, label) => {
    if (!node || typeof node === 'string') return null;
    if (node.tag === tag && collectText(node).trim() === label) return node;
    for (const c of node.children || []) {
      const found = findByTagAndLabel(c, tag, label);
      if (found) return found;
    }
    return null;
  };
  const window = {};
  window.parent = window;
  runInNewContext(script, {
    window, TextEncoder, TextDecoder, atob, URL, setTimeout, clearTimeout, Date,
    document: {
      getElementById,
      createElement: (tag) => makeEl(tag),
      createTextNode: (text) => text,
    },
    location: { host, origin },
    navigator: { userAgent },
    localStorage: { getItem: (key) => (key === 'cli-proxy-auth' ? rememberedLogin(origin) : null) },
    fetch: async (url) => {
      if (url === '/v0/management/agy/accounts') {
        return {
          ok: true,
          json: async () => ({
            tracking: true,
            accounts: [
              {
                auth_index: 'idx-fresh',
                file: 'antigravity-fresh.json',
                email: 'fresh@example.com',
                signed_in: true,
                disabled: false,
                status: 'active',
                groups: [],
              },
            ],
          }),
        };
      }
      if (url === '/v0/management/agy/limits?file=antigravity-fresh.json') {
        return {
          ok: true,
          json: async () => ({
            provider: 'agy',
            tracking: true,
            groups: [],
            code: 'agy_validation_required',
            verification_url: verifyUrl,
            error: 'Verify your account to continue.',
          }),
        };
      }
      throw new Error(`unexpected fetch: ${url}`);
    },
  });
  await new Promise(setImmediate);

  const showBtn = findByTagAndLabel(getElementById('accounts'), 'button', 'Show limits');
  assert.ok(showBtn, 'expected Show limits button');
  await showBtn.dispatch('click');
  await new Promise(setImmediate);

  const list = getElementById('accounts');
  const rendered = collectText(list);
  assert.match(rendered, /Verification required/);
  assert.match(rendered, /Verify your account to continue/);
  const verifyBtn = findByTagAndLabel(list, 'a', 'Verify account');
  assert.ok(verifyBtn, 'expected Verify account button after limits challenge');
  assert.equal(verifyBtn.attrs.get('href'), verifyUrl);
  const inlineLink = findByTagAndLabel(list, 'a', 'Open verification link');
  assert.ok(inlineLink, 'expected inline verification link');
  assert.equal(inlineLink.attrs.get('href'), verifyUrl);

  getElementById('privacyToggle').checked = true;
  await getElementById('privacyToggle').dispatch('change');
  assert.equal(findByTagAndLabel(getElementById('accounts'), 'a', 'Verify account'), null);
  assert.equal(findByTagAndLabel(getElementById('accounts'), 'a', 'Open verification link'), null);
});

test('filters accounts by email and hides search in privacy mode', async () => {
  const elements = new Map();
  const makeEl = (tag = 'div', id = '') => {
    const classes = new Set();
    const listeners = new Map();
    const children = [];
    const attrs = new Map();
    return {
      tag, id, value: '', href: '', textContent: '', disabled: false, checked: false, open: false, className: '',
      style: {}, children, attrs,
      classList: {
        add: (...names) => names.forEach((n) => classes.add(n)),
        remove: (...names) => names.forEach((n) => classes.delete(n)),
        toggle: (name, force) => (force === undefined ? (classes.has(name) ? classes.delete(name) : classes.add(name)) : (force ? classes.add(name) : classes.delete(name))),
        contains: (name) => classes.has(name),
      },
      addEventListener: (type, fn) => {
        if (!listeners.has(type)) listeners.set(type, []);
        listeners.get(type).push(fn);
      },
      dispatch: async (type, ev = { preventDefault() {} }) => {
        for (const fn of listeners.get(type) || []) await fn(ev);
      },
      removeAttribute(attr) { attrs.delete(attr); if (attr === 'href') this.href = ''; },
      setAttribute(k, v) { attrs.set(k, v); },
      replaceChildren(...nodes) { children.length = 0; children.push(...nodes); },
      append(...nodes) { children.push(...nodes); },
      focus() {}, select() {}, close() {},
    };
  };
  const getElementById = (id) => {
    if (!elements.has(id)) elements.set(id, makeEl('div', id));
    return elements.get(id);
  };
  const collectText = (node) => {
    if (typeof node === 'string') return node;
    if (!node) return '';
    return [node.textContent || '', ...(node.children || []).map(collectText)].filter(Boolean).join(' ');
  };
  const window = {};
  window.parent = window;
  runInNewContext(script, {
    window, TextEncoder, TextDecoder, atob, URL, setTimeout, clearTimeout, Date,
    document: { getElementById, createElement: (tag) => makeEl(tag), createTextNode: (text) => text },
    location: { host, origin },
    navigator: { userAgent },
    localStorage: { getItem: (key) => (key === 'cli-proxy-auth' ? rememberedLogin(origin) : null) },
    fetch: async (url) => {
      if (url === '/v0/management/agy/accounts') {
        return {
          ok: true,
          json: async () => ({
            tracking: true,
            accounts: [
              { file: 'antigravity-alice.json', email: 'alice@example.com', signed_in: true, disabled: false, status: 'active', groups: [] },
              { file: 'antigravity-bob.json', email: 'bob@example.com', signed_in: true, disabled: false, status: 'active', groups: [] },
            ],
          }),
        };
      }
      throw new Error(`unexpected fetch: ${url}`);
    },
  });
  await new Promise(setImmediate);

  assert.equal(getElementById('emailSearchRow').classList.contains('hidden'), false);
  assert.match(collectText(getElementById('accounts')), /alice@example\.com/);
  assert.match(collectText(getElementById('accounts')), /bob@example\.com/);

  getElementById('emailSearch').value = 'BOB';
  await getElementById('emailSearch').dispatch('input');
  assert.doesNotMatch(collectText(getElementById('accounts')), /alice@example\.com/);
  assert.match(collectText(getElementById('accounts')), /bob@example\.com/);

  getElementById('emailSearch').value = 'nobody@example.com';
  await getElementById('emailSearch').dispatch('input');
  assert.match(collectText(getElementById('accounts')), /No accounts match that email\./);

  getElementById('privacyToggle').checked = true;
  await getElementById('privacyToggle').dispatch('change');
  assert.equal(getElementById('emailSearchRow').classList.contains('hidden'), true);
  assert.equal(getElementById('emailSearch').value, '');
  assert.match(collectText(getElementById('accounts')), /Account 1/);
  assert.match(collectText(getElementById('accounts')), /Account 2/);
});
