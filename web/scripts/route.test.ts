import assert from 'node:assert/strict'
import test from 'node:test'

test('a server history entry belongs to the computer that opened it', async () => {
  const location = new URL('http://localhost/#/api/terminal')
  const window = new EventTarget()
  function navigate(state: unknown, _title: string, url?: string) {
    history.state = state
    if (url) location.href = new URL(url, location).href
  }
  const history: { state: unknown; replaceState: typeof navigate; pushState: typeof navigate } = {
    state: null, replaceState: navigate, pushState: navigate,
  }
  Object.assign(globalThis, { location, window, history, HashChangeEvent: Event })
  const route = await import('../src/state/route.ts')

  // The initial peer is known only after the daemon answers.
  assert.ok(route.takeTerminalLink())
  route.setRouteMachine('orion')
  assert.ok(route.isSelected('api'))
  route.setRouteMachine('')
  assert.equal(location.hash, '')

  route.selectServer('api')
  const local = history.state
  route.openContainers()
  route.setRouteMachine('orion')
  assert.ok(route.onContainersPage())
  navigate(local, '', '#/api')
  window.dispatchEvent(new Event('popstate'))
  assert.equal(location.hash, '')

  route.selectServer('api')
  window.dispatchEvent(new Event('popstate'))
  assert.ok(route.isSelected('api'))

  // The app has already disconnected. Its web view still shows the peer.
  Object.assign(window, { appBridge: {} })
  navigate(null, '', '#/api/terminal')
  window.dispatchEvent(new Event('popstate'))
  assert.ok(route.takeTerminalLink())
  assert.ok(!route.isSelected('api'))
  route.setRouteMachine('')
  assert.ok(route.isSelected('api'))
})
