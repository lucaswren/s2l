import test from 'node:test';
import assert from 'node:assert/strict';
import { mappingState } from '../src/utils/mapping-state.js';
import { api } from '../src/api/client.js';

test('desired running state never overrides incomplete startup, failure or stale samples', () => {
  const mapping = {id:'m', tun_name:'tun101', status:'running'};
  const runtime = {startup_complete:false};
  assert.equal(mappingState(mapping, runtime), 'pending');
  runtime.startup_complete = true;
  assert.equal(mappingState(mapping, runtime), 'dormant');
  runtime.upstream_health = {m:{state:'healthy'}};
  assert.equal(mappingState(mapping, runtime), 'unavailable');
  runtime.singbox_pids = {tun101:123};
  assert.equal(mappingState(mapping, runtime), 'healthy');
  assert.equal(mappingState(mapping, runtime, true), 'stale');
  for (const state of ['recovering','unavailable','circuit-open','unstable']) {
    runtime.upstream_health.m.local_state = state;
    assert.equal(mappingState(mapping, runtime), state);
  }
  assert.equal(mappingState({...mapping,status:'stopped'}, runtime), 'stopped');
});

test('deletion forwards the exact confirmed version and running state', async t => {
  const calls = [];
  t.mock.method(globalThis, 'fetch', async (url, options) => {
    calls.push({url, options});
    return Response.json({id:'m',status:'running'}, {headers:{ETag:'"v1"'}});
  });
  assert.throws(() => api.deleteConfirmed('mappings', {id:'m'}));
  assert.equal(calls.length, 0);
  const current = await api.deletionTarget('mappings','m');
  await api.deleteConfirmed('mappings', current);
  assert.equal(calls[0].url,'/api/mappings/m?confirm-delete=1');
  assert.equal(calls[1].options.method,'DELETE');
  assert.equal(calls[1].options.headers['If-Match'],'"v1"');
  assert.equal(calls[1].options.headers['X-Expected-Status'],'running');
});
