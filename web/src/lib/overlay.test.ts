import { describe, expect, it } from 'vitest'
import { overlayLinksOf, overlayNodeState, overlayPairState, overlayRangeProblem } from './overlay'
import type { OverlayPair } from '../types'

const pair = (a: string, b: string, state: OverlayPair['state']): OverlayPair =>
  ({ a, b, a_name: `node-${a}`, b_name: `node-${b}`, state, last_handshake: null, rx_bytes: 0, tx_bytes: 0 })

describe('overlay wording', () => {
  it('shows an old agent as needing an update, not as a failure', () => {
    expect(overlayNodeState({ status: 'needs_update' }).word).toBe('Needs an agent update')
    expect(overlayNodeState({ status: 'ok' }).word).toBe('In the mesh')
    expect(overlayNodeState({ status: 'problem' }).word).toBe('Needs attention')
  })

  it('does not call a link down before it can be judged', () => {
    expect(overlayPairState({ state: 'starting' }).word).toBe('Starting')
    expect(overlayPairState({ state: 'unknown' }).word).toBe('No recent report')
    expect(overlayPairState({ state: 'down' }).word).toBe('Down')
    expect(overlayPairState({ state: 'up' }).word).toBe('Up')
  })
})

describe('overlayLinksOf', () => {
  it("lists a node's links from its own side", () => {
    const links = overlayLinksOf({ pairs: [pair('1', '2', 'up'), pair('2', '3', 'down'), pair('1', '3', 'up')] }, '2')
    expect(links.map((l) => [l.peerId, l.peerName, l.pair.state])).toEqual([['1', 'node-1', 'up'], ['3', 'node-3', 'down']])
  })
})

describe('overlayRangeProblem', () => {
  it('accepts a range in the overlay space', () => {
    expect(overlayRangeProblem('100.96.0.0/24')).toBe('')
    expect(overlayRangeProblem(' 100.127.0.0/28 ')).toBe('')
  })

  it('refuses customer, public and malformed ranges', () => {
    for (const r of ['10.0.0.0/24', '192.168.0.0/24', '203.0.113.0/24', '100.128.0.0/24', '100.96.0.0/30', '100.64.0.0/10', '100.96.0.0', 'fd00::/64', '100.999.0.0/24']) {
      expect(overlayRangeProblem(r), r).not.toBe('')
    }
  })
})
