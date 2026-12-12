import assert from 'node:assert/strict'
import test from 'node:test'
import type { ServerView } from '../src/api/types'
import { buildSections, visibleServers } from '../src/features/overview/sections.ts'

const api: ServerView = {
  name: 'api', group: 'Shop', dir: '/code/shop', dirDisplay: '~/shop', cmd: 'run api',
  port: 3321, url: 'http://localhost:53679', alias: 'http://api.orion.localhost:8031',
  status: 'running', display: 'running', restart: 'no', mem: 0, cpu: 0,
  enabled: true, listening: true, hasIcon: false, wanted: true, hasProcess: true, isUp: true,
  canStart: false, canStop: true, canRestart: true, heldWhileRetrying: false,
}
const worker: ServerView = {
  ...api, name: 'worker', cmd: 'run worker', port: 0, url: undefined, alias: undefined,
  display: 'unready', listenPorts: [4443, 4444],
}
const other = { ...worker, name: 'other', group: '' }

test('filter on the original port, forwarded address, alias or a listening port', () => {
  for (const q of ['3321', '53679', ' API.ORION ', 'localhost:53679']) {
    const sections = buildSections([worker, api], [], q)
    assert.deepEqual(visibleServers(sections), [api])
    assert.deepEqual(sections[0]?.all, [worker, api])
  }
  assert.deepEqual(visibleServers(buildSections([api, worker], [], '4444', 'unready')), [worker])
  assert.deepEqual(buildSections([api, worker], [], '4444', 'running'), [])
})

test('navigation follows group order, skips folded matches and keeps ungrouped servers accessible', () => {
  const blog = { ...api, name: 'blog', group: 'Studio' }
  const all = [other, api, blog, worker]
  const groups = ['Empty', 'Studio', 'Studio']
  assert.deepEqual(visibleServers(buildSections(all, groups)), [blog, api, worker, other])
  const folded = new Set(['Shop', ''])
  assert.deepEqual(visibleServers(buildSections(all, groups, 'run', null, folded)), [blog])
  assert.deepEqual(visibleServers(buildSections([other], groups, '', null, folded)), [other])
})
