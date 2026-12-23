// SPDX-License-Identifier: GPL-3.0-or-later
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import { setImmediate as settle } from 'node:timers/promises';
import { runInNewContext } from 'node:vm';

const read = file => readFileSync(new URL(file, import.meta.url), 'utf8');
const script = read('dashboard.js') + '\n' + read('dashboard.html').match(/<script>([\s\S]*?)<\/script>/)[1];

// Run the dashboard with a minimal DOM and control the order of API responses.
function dashboard() {
  const elements = {};
  const get = id => elements[id] ??= {
    style: {}, parentElement: {}, innerHTML: '', textContent: '',
    addEventListener(event, handler) { this[event] = handler; },
  };
  const select = get('window');
  select.options = ['24h', '7d', '1h'].map(value => ({ value, textContent: value }));
  select.value = '24h';
  Object.defineProperty(select, 'selectedOptions', { get: () => select.options.filter(o => o.value === select.value) });
  const requests = {};
  runInNewContext(script, {
    URL, URLSearchParams, location: new URL('http://localhost/'), history: { replaceState() {} },
    document: {
      getElementById: get, querySelectorAll: () => [], addEventListener() {},
      createElement: () => ({ getContext: () => ({}) }),
    },
    addEventListener() {}, setInterval() {}, clearInterval() {},
    fetch(path) {
      const url = new URL(path, 'http://localhost/');
      const window = url.searchParams.get('window');
      const part = url.pathname.split('/').at(-1);
      return new Promise((resolve, reject) => {
        (requests[window] ??= {})[part] = {
          send: data => resolve({ ok: true, json: () => data }),
          fail: () => reject(new Error('timeout')),
        };
      });
    },
  });
  function change(window) {
    select.value = window;
    select.change();
    assert.ok(requests[window]?.overview && requests[window]?.sessions, 'expected both requests for ' + window);
    return requests[window];
  }
  return { get, change, initial: requests['24h'] };
}

const overview = sessions => ({ totals: { sessions, success_rate: 1 }, generated_at: '2026-01-01T00:00:00Z' });
const page = id => ({ offset: 0, total: 50, sessions: [{ session_id: id }] });

test('a late overview and sessions error cannot overwrite a newer window', async () => {
  const { get, change, initial } = dashboard();
  initial.sessions.fail();
  await settle();
  const current = change('1h');
  current.overview.send(overview(123));
  await settle();
  assert.match(get('cards').innerHTML, />123</);
  initial.overview.send(overview(456));
  await settle();
  assert.match(get('cards').innerHTML, />123</);
  assert.equal(get('refresh').disabled, true);
  current.sessions.send(page('current'));
  await settle();
  assert.equal(get('status').textContent, '');
  assert.equal(get('refresh').disabled, false);
});

test('a window change clears both panels even if only one reloads', async () => {
  const { get, change, initial } = dashboard();
  initial.overview.send(overview(456));
  initial.sessions.send(page('previous'));
  await settle();
  assert.match(get('sessions').innerHTML, /previous/);
  assert.equal(get('nextPage').disabled, false);

  const week = change('7d');
  assert.equal(get('cards').innerHTML, '');
  assert.equal(get('updated').innerHTML, '');
  week.overview.send(overview(789));
  week.sessions.fail();
  await settle();
  assert.match(get('cards').innerHTML, />789</);
  assert.match(get('status').textContent, /Could not load sessions/);
  assert.equal(get('sessions').innerHTML, '');
  assert.equal(get('pageInfo').textContent, '');
  assert.equal(get('prevPage').disabled, true);
  assert.equal(get('nextPage').disabled, true);

  const hour = change('1h');
  hour.sessions.send(page('current'));
  hour.overview.fail();
  await settle();
  assert.match(get('sessions').innerHTML, /current/);
  assert.match(get('status').textContent, /Could not load the overview/);
  assert.equal(get('cards').innerHTML, '');
  assert.equal(get('updated').innerHTML, '');
});

test('a late paging failure cannot replace the new window’s status', async () => {
  const { get, change, initial } = dashboard();
  initial.overview.send(overview(50));
  initial.sessions.send(page('previous'));
  await settle();
  const first = initial.sessions;
  get('nextPage').click();
  const next = initial.sessions;
  assert.notEqual(next, first);
  const hour = change('1h');
  hour.overview.send(overview(50));
  hour.sessions.send(page('current'));
  await settle();
  next.fail();
  await settle();
  assert.equal(get('status').textContent, '');
  assert.match(get('sessions').innerHTML, /current/);
});
