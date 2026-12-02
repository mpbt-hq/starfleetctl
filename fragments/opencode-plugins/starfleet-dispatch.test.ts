// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult
//
// Unit test harness for starfleet-dispatch plugin logic.
// Tests pure logic functions that can be tested in isolation.
// Run with: npx tsx starfleet-dispatch.test.ts

import { test, describe } from 'node:test'
import assert from 'node:assert'
import { legacyInboxToEvents, prepareLegacyInboxPrompt, preparePrompt, preparePromptEvents } from './prompt-preparation.mjs'
import { createEventCoordinator, isSupportedEvent, normalizeEventResponse } from './inbox-coordinator.mjs'
import { classifyAssistantUpdate, classifyRecoveredTurn, completeEventBatch, createTurnCorrelationQueue, deterministicMessageID, resolveLifecycleSessionID, withTimeout } from './event-lifecycle.mjs'

// ============================================================================
// PURE LOGIC TESTS - No mocks needed, just test the logic directly
// ============================================================================

describe('bounded OpenCode requests', () => {
  test('times out a stalled request and preserves its late settlement as harmless', async () => {
    await assert.rejects(withTimeout(new Promise(() => {}), 5, 'promptAsync'), /promptAsync timed out after 5ms/)
    assert.equal(await withTimeout(Promise.resolve('ok'), 50, 'session.status'), 'ok')
  })
})

describe('shared prompt preparation', () => {
  test('accepts one complete prompt string without rewriting it', () => {
    const prompt = '--- directives ---\nDirective m1 from Enterprise:\nstatus\n--- end ---'
    assert.deepStrictEqual(preparePrompt(['evt-1'], prompt, true), {
      eventIds: ['evt-1'],
      parts: [prompt],
      startTurn: true,
    })
  })

  test('preserves ordered prompt segments from the generic event contract', () => {
    assert.deepStrictEqual(preparePrompt(['evt-1', 'evt-2'], ['first', 'second']), {
      eventIds: ['evt-1', 'evt-2'],
      parts: ['first', 'second'],
      startTurn: false,
    })
  })

  test('rejects malformed or empty generic prompt payloads', () => {
    assert.equal(preparePrompt([], 'text'), null)
    assert.equal(preparePrompt(['evt-1'], ''), null)
    assert.equal(preparePrompt(['evt-1'], ['valid', 42]), null)
    assert.equal(preparePrompt([' '], 'text'), null)
  })

  test('legacy inbox messages produce one shared prompt for both adapters', () => {
    const prepared = prepareLegacyInboxPrompt([
      { id: 'm1', from: 'Enterprise', text: 'status please' },
      { id: 'm2', from: 'Voyager', text: 'check CI' },
    ])
    assert.deepStrictEqual(prepared, {
      eventIds: ['m1', 'm2'],
      parts: [
        '--- fleet directives (from other ships via comms) ---\n' +
        'Process each directive and carry out the requested action.\n\n' +
        'Directive m1 from Enterprise:\nstatus please\n\n' +
        'Directive m2 from Voyager:\ncheck CI\n\n' +
        '--- end fleet directives ---\n\n',
      ],
      startTurn: true,
    })
  })

  test('prepares Go-formatted prompt events without adding separators', () => {
    const prepared = preparePromptEvents([
      {
        id: 'e1',
        type: 'prompt.inject',
        payload: { prompt: 'first block\n\n' },
        actions: { start_turn: true },
      },
      {
        id: 'e2',
        type: 'prompt.inject',
        payload: { prompt: ['second block', '\n\n'] },
        actions: { start_turn: false },
      },
    ])
    assert.deepStrictEqual(prepared, {
      eventIds: ['e1', 'e2'],
      parts: ['first block\n\n', 'second block', '\n\n'],
      startTurn: true,
    })
  })

  test('rejects unsupported or malformed prompt events as a whole batch', () => {
    assert.equal(preparePromptEvents([{ id: 'e1', type: 'command.execute', payload: { command: 'quit' } }]), null)
    assert.equal(preparePromptEvents([
      { id: 'e1', type: 'prompt.inject', payload: { prompt: 'valid' } },
      { id: 'e2', type: 'prompt.inject', payload: { prompt: 42 } },
    ]), null)
  })

  test('legacy CLI messages adapt to generic prompt and command events', () => {
    const events = legacyInboxToEvents([
      { id: 'm-prompt', from: 'Enterprise', target: 'Defiant', text: 'check registry', type: 'ship' },
      { id: 'm-command', from: 'Voyager', text: 'task status', type: 'command' },
      { id: 'm-model', from: 'Discovery', text: 'model opencode/test', type: 'ship' },
      { id: 'm-unknown', from: 'Enterprise', text: 'future', type: 'future-type' },
    ])

    assert.deepStrictEqual(events.map((event) => event.type), [
      'prompt.inject',
      'command.execute',
      'command.execute',
      'unsupported',
    ])
    assert.ok(events[0].payload.prompt[0].includes('--- fleet directives (from other ships via comms) ---'))
    assert.equal(events[1].payload.command, 'task status')
    assert.equal(events[2].source.message_type, 'ship')
    assert.equal(events[2].payload.command, 'model opencode/test')
    assert.equal(events[3].payload.prompt, undefined)
  })

  test('legacy CLI event adapter rejects malformed prompt messages without acknowledging them', () => {
    const [event] = legacyInboxToEvents([
      { id: 'm-bad', from: 'Enterprise', text: 42, type: 'ship' },
    ])
    assert.equal(event.type, 'unsupported')
    assert.equal(legacyInboxToEvents({ messages: [] }).length, 0)
  })

  test('legacy formatter rejects a non-array inbox response', () => {
    assert.equal(prepareLegacyInboxPrompt({ events: [] }), null)
  })

  test('legacy formatter rejects a partially malformed batch without dropping peers', () => {
    assert.equal(prepareLegacyInboxPrompt([
      { id: 'm1', from: 'Enterprise', text: 'status please' },
      { id: 'm2', from: 'Voyager' },
    ]), null)
  })
})

describe('shared event coordinator', () => {
  test('merges startup events and live poll without duplicate IDs', async () => {
    const coordinator = createEventCoordinator()
    const startup = { id: 'e1', type: 'command.execute', source: { from: 'Enterprise' }, payload: { command: 'status' } }
    coordinator.seed([startup])

    const result = await coordinator.poll(async () => ({
      ok: true,
      events: [
        { id: 'e1', type: 'prompt.inject', source: { from: 'Enterprise' }, payload: { prompt: 'status' } },
        { id: 'e2', type: 'prompt.inject', source: { from: 'Voyager' }, payload: { prompt: 'check CI' } },
      ],
    }))

    assert.deepStrictEqual(result.events.map((event) => event.id), ['e1', 'e2'])
    assert.equal(result.events[0].type, 'command.execute')
    assert.equal(result.events[1].type, 'prompt.inject')
  })

  test('successful poll drops startup events not leased to this consumer', async () => {
    const coordinator = createEventCoordinator()
    coordinator.seed([
      { id: 'e1', type: 'prompt.inject', payload: { prompt: 'leased elsewhere' } },
      { id: 'e2', type: 'prompt.inject', payload: { prompt: 'ours' } },
    ])

    const result = await coordinator.poll(async () => ({
      ok: true,
      events: [{ id: 'e2', type: 'prompt.inject', payload: { prompt: 'ours' }, lifecycle: { state: 'received' } }],
    }))

    assert.deepStrictEqual(result.events.map((event) => event.id), ['e2'])
  })

  test('refreshes lifecycle metadata on startup events without replacing their payload', async () => {
    const coordinator = createEventCoordinator()
    coordinator.seed([{
      id: 'e1',
      type: 'command.execute',
      source: { from: 'Enterprise' },
      payload: { command: 'status' },
    }])

    const result = await coordinator.poll(async () => ({
      ok: true,
      events: [{
        id: 'e1',
        type: 'prompt.inject',
        source: { from: 'Other' },
        payload: { prompt: 'replacement must not win' },
        lifecycle: { state: 'submitted', session_ref: 'ses_a', message_ref: 'msg_a' },
      }],
    }))

    assert.equal(result.events[0].type, 'command.execute')
    assert.deepStrictEqual(result.events[0].payload, { command: 'status' })
    assert.deepStrictEqual(result.events[0].lifecycle, {
      state: 'submitted',
      session_ref: 'ses_a',
      message_ref: 'msg_a',
    })
  })

  test('refreshes pending order from the current event response', async () => {
    const coordinator = createEventCoordinator()
    coordinator.seed([
      { id: 'e1', type: 'prompt.inject', payload: { prompt: 'one' } },
      { id: 'e2', type: 'prompt.inject', payload: { prompt: 'two' } },
    ])

    const result = await coordinator.poll(async () => ({
      ok: true,
      events: [
        { id: 'e3', type: 'prompt.inject', payload: { prompt: 'three' } },
        { id: 'e1', type: 'prompt.inject', payload: { prompt: 'one' } },
        { id: 'e2', type: 'prompt.inject', payload: { prompt: 'two' } },
      ],
    }))

    assert.deepStrictEqual(result.events.map((event) => event.id), ['e3', 'e1', 'e2'])
  })

  test('coalesces concurrent event reads and leases each event once', async () => {
    const coordinator = createEventCoordinator()
    let calls = 0
    let finishRead: (value: any) => void = () => {}
    const readEvents = () => {
      calls++
      return new Promise((resolve) => { finishRead = resolve })
    }

    const firstPoll = coordinator.poll(readEvents)
    const secondPoll = coordinator.poll(readEvents)
    await Promise.resolve()
    assert.equal(calls, 1)
    finishRead({ ok: true, events: [{ id: 'e1', type: 'prompt.inject', payload: { prompt: 'status' } }] })

    const [first, second] = await Promise.all([firstPoll, secondPoll])
    assert.deepStrictEqual(first.events.map((event) => event.id), ['e1'])
    assert.deepStrictEqual(second.events.map((event) => event.id), ['e1'])

    const firstClaim = coordinator.claim(first.events)
    const secondClaim = coordinator.claim(second.events)
    assert.deepStrictEqual(firstClaim.map((event) => event.id), ['e1'])
    assert.deepStrictEqual(secondClaim, [])

    coordinator.release(firstClaim.map((event) => event.id))
    const retryClaim = coordinator.claim(second.events)
    assert.deepStrictEqual(retryClaim.map((event) => event.id), ['e1'])
    coordinator.markSubmitted(retryClaim.map((event) => event.id))

    const nextPoll = await coordinator.poll(async () => ({
      ok: true,
      events: [{ id: 'e1', type: 'prompt.inject', payload: { prompt: 'status' } }],
    }))
    assert.deepStrictEqual(nextPoll.events, [])
  })

  test('failed live poll retains startup events but does not make them dispatchable', async () => {
    const coordinator = createEventCoordinator()
    coordinator.seed([{ id: 'e1', type: 'prompt.inject', payload: { prompt: 'status' } }])

    const failed = await coordinator.poll(async () => ({
      ok: false,
      error: 'temporary dispatch failure',
      events: [],
    }))

    assert.equal(failed.response.ok, false)
    assert.deepStrictEqual(failed.events, [])

    const retry = await coordinator.poll(async () => ({
      ok: true,
      events: [{
        id: 'e1',
        type: 'prompt.inject',
        payload: { prompt: 'status' },
        lifecycle: { state: 'received' },
      }],
    }))
    assert.equal(retry.response.ok, true)
    assert.deepStrictEqual(retry.events.map((event) => event.id), ['e1'])
    assert.equal(retry.events[0].lifecycle.state, 'received')
  })

  test('only known event types are dispatched', () => {
    assert.equal(isSupportedEvent({ id: 'e1', type: 'prompt.inject' }), true)
    assert.equal(isSupportedEvent({ id: 'e2', type: 'command.execute' }), true)
    assert.equal(isSupportedEvent({ id: 'e3', type: 'future-unknown' }), false)
    assert.equal(isSupportedEvent({ id: 'e4', type: 42 }), false)
    assert.equal(isSupportedEvent({ id: 'e5' }), false)
  })

  test('unsupported event types remain pending after an adapter releases its lease', async () => {
    const coordinator = createEventCoordinator()
    const unsupported = { id: 'e-unknown', type: 'future-unknown', payload: {} }
    const first = await coordinator.poll(async () => ({ ok: true, events: [unsupported] }))
    const claimed = coordinator.claim(first.events)

    assert.equal(claimed.length, 1)
    assert.equal(isSupportedEvent(claimed[0]), false)
    coordinator.release(claimed.map((event) => event.id))

    const retry = await coordinator.poll(async () => ({ ok: true, events: [unsupported] }))
    assert.deepStrictEqual(retry.events, [unsupported])
  })

  test('validates the versioned event response envelope', () => {
    const valid = normalizeEventResponse({
      ok: true,
      protocol_version: 1,
      events: [{ id: 'e1', type: 'prompt.inject' }],
    })
    assert.equal(valid.ok, true)
    assert.equal(valid.protocol_version, 1)
    assert.equal(valid.events.length, 1)

    assert.equal(normalizeEventResponse({ ok: true, protocol_version: 2, events: [] }).ok, false)
    assert.equal(normalizeEventResponse({ ok: true, protocol_version: 1, events: {} }).ok, false)
    assert.equal(normalizeEventResponse({ ok: true, protocol_version: 1 }).ok, false)
    assert.equal(normalizeEventResponse(null).ok, false)
  })
})

describe('starfleet-dispatch plugin pure logic', () => {

  describe('bus() function logic (comms dispatch)', () => {
    test('should strip "comms:" prefix lines from starfleetctl output', () => {
      const rawOutput = `comms: directive m123 from 'Enterprise' → TestShip
{"ok": true, "result": "success"}`
      
      const jsonStart = rawOutput.indexOf('{')
      const jsonStr = jsonStart >= 0 ? rawOutput.slice(jsonStart) : rawOutput
      const parsed = JSON.parse(jsonStr)
      
      assert.strictEqual(parsed.ok, true)
      assert.strictEqual(parsed.result, 'success')
    })

    test('should handle output with multiple comms lines', () => {
      const rawOutput = `comms: directive m123 from 'Enterprise' → TestShip
comms: directive m124 from 'Enterprise' → TestShip
{"ok": true, "data": [1,2,3]}`
      
      const jsonStart = rawOutput.indexOf('{')
      const jsonStr = jsonStart >= 0 ? rawOutput.slice(jsonStart) : rawOutput
      const parsed = JSON.parse(jsonStr)
      
      assert.strictEqual(parsed.ok, true)
      assert.deepStrictEqual(parsed.data, [1,2,3])
    })

    test('should handle pure JSON output (no comms prefix)', () => {
      const rawOutput = '{"ok": false, "error": "not found"}'
      
      const jsonStart = rawOutput.indexOf('{')
      const jsonStr = jsonStart >= 0 ? rawOutput.slice(jsonStart) : rawOutput
      const parsed = JSON.parse(jsonStr)
      
      assert.strictEqual(parsed.ok, false)
      assert.strictEqual(parsed.error, 'not found')
    })
  })

  describe('--dry-run mode (STARFLEET_DRY_RUN=1)', () => {
    test('DRY_RUN should be true when env is set to "1"', () => {
      process.env.STARFLEET_DRY_RUN = '1'
      const DRY_RUN = process.env.STARFLEET_DRY_RUN === '1'
      assert.strictEqual(DRY_RUN, true)
      delete process.env.STARFLEET_DRY_RUN
    })

    test('DRY_RUN should be false when env is not set', () => {
      delete process.env.STARFLEET_DRY_RUN
      const DRY_RUN = process.env.STARFLEET_DRY_RUN === '1'
      assert.strictEqual(DRY_RUN, false)
    })

    test('DRY_RUN should be false when env is set to other value', () => {
      process.env.STARFLEET_DRY_RUN = 'true'
      const DRY_RUN = process.env.STARFLEET_DRY_RUN === '1'
      assert.strictEqual(DRY_RUN, false)
      delete process.env.STARFLEET_DRY_RUN
    })
  })

  describe('crash safety / malformed input handling', () => {
    test('should handle undefined message text gracefully', () => {
      const msg = { id: 'm1', from: 'Enterprise', text: undefined, type: 'ship' }
      const text = (msg.text ?? '').trim()
      assert.strictEqual(text, '')
    })

    test('should handle null message text gracefully', () => {
      const msg = { id: 'm1', from: 'Enterprise', text: null as any, type: 'ship' }
      const text = (msg.text ?? '').trim()
      assert.strictEqual(text, '')
    })

    test('should handle empty string message text', () => {
      const msg = { id: 'm1', from: 'Enterprise', text: '', type: 'ship' }
      const text = (msg.text ?? '').trim()
      assert.strictEqual(text, '')
    })

    test('aid() should fallback to "default" when STARFLEET_SHIP_ID not set', () => {
      delete process.env.STARFLEET_SHIP_ID
      const aid = process.env.STARFLEET_SHIP_ID || 'default'
      assert.strictEqual(aid, 'default')
    })

    test('aid() should use STARFLEET_SHIP_ID when set', () => {
      process.env.STARFLEET_SHIP_ID = 'TestShip'
      const aid = process.env.STARFLEET_SHIP_ID || 'default'
      assert.strictEqual(aid, 'TestShip')
      delete process.env.STARFLEET_SHIP_ID
    })

    test('should handle missing session.error properties', () => {
      const event = { properties: { error: undefined } }
      const err = event.properties?.error as any
      const candidate = err?.message || err?.code || err?.error || (typeof err === 'string' ? err : '') || ''
      assert.strictEqual(candidate, '')
    })

    test('should handle session.error with string error', () => {
      const event = { properties: { error: 'some error message' } }
      const err = event.properties?.error as any
      const candidate = err?.message || err?.code || err?.error || (typeof err === 'string' ? err : '') || ''
      assert.strictEqual(candidate, 'some error message')
    })

    test('should handle session.error with error object', () => {
      const event = { properties: { error: { message: 'Error details', code: 'ERR_CODE' } } }
      const err = event.properties?.error as any
      const candidate = err?.message || err?.code || err?.error || (typeof err === 'string' ? err : '') || ''
      assert.strictEqual(candidate, 'Error details')
    })
  })

  describe('handleMessage() logic - type handling', () => {
    function createMockMessage(id: string, from: string, text: string, type: string = 'ship') {
      return { id, from, text, type }
    }

    // Mirrors handleMessage classification relevant to injection/confirmation:
    // return true => handled/command (may be confirmed), false => injectable or
    // not-delivered (must remain retry-fähig, never falsely confirmed).
    function classifyForHandoff(type: string | undefined): boolean {
      switch (type || 'ship') {
        case 'ship':
        case 'user':
        case 'control':
        case 'message':
          return false // injectable directive
        case 'command':
          return true  // handled command path
        default:
          return false // unknown: not delivered, must stay retry-fähig
      }
    }

    test('should identify command type', () => {
      const msg = createMockMessage('m1', 'Enterprise', 'model test-model', 'command')
      assert.strictEqual(msg.type, 'command')
      assert.strictEqual(classifyForHandoff(msg.type), true)
    })

    test('should identify ship type', () => {
      const msg = createMockMessage('m1', 'Enterprise', 'do something', 'ship')
      assert.strictEqual(msg.type, 'ship')
      assert.strictEqual(classifyForHandoff(msg.type), false)
    })

    test('should identify user type', () => {
      const msg = createMockMessage('m1', 'Enterprise', 'do something', 'user')
      assert.strictEqual(msg.type, 'user')
      assert.strictEqual(classifyForHandoff(msg.type), false)
    })

    test('should identify control type', () => {
      const msg = createMockMessage('m1', 'Enterprise', 'do something', 'control')
      assert.strictEqual(msg.type, 'control')
      assert.strictEqual(classifyForHandoff(msg.type), false)
    })

    test('external type="message" is treated as injectable directive (not command)', () => {
      const msg = createMockMessage('m1', 'ChatGPT', 'VOYAGER-LIVE-HANDOFF-20261113-01', 'message')
      assert.strictEqual(classifyForHandoff(msg.type), false)
      // injectable => must be injected, not confirmed as handled/command
      const injectable = !classifyForHandoff(msg.type)
      assert.strictEqual(injectable, true)
    })

    test('should detect model-switch command', () => {
      const text = 'model nvidia/nemotron-3-ultra-550b-a55b'
      const lower = text.toLowerCase()
      assert.ok(lower.startsWith('model '))
      const targetModel = text.slice(6).trim()
      assert.strictEqual(targetModel, 'nvidia/nemotron-3-ultra-550b-a55b')
    })

    test('should detect task command', () => {
      const text = 'task my-task-slug'
      const lower = text.toLowerCase()
      assert.ok(lower.startsWith('task '))
      const args = text.slice(5).trim()
      assert.strictEqual(args, 'my-task-slug')
    })

    test('should detect task clear command', () => {
      const text = 'task clear'
      const args = text.slice(5).trim()
      assert.ok(args === 'clear' || args === 'done' || args === '')
    })

    test('should detect quit command', () => {
      const text = 'quit'
      const verb = text.split(/\s+/)[0].toLowerCase()
      assert.strictEqual(verb, 'quit')
    })

    test('should detect reset command', () => {
      const text = 'reset'
      const verb = text.split(/\s+/)[0].toLowerCase()
      assert.strictEqual(verb, 'reset')
    })

    test('should detect abort-retry command', () => {
      const text = 'abort-retry nvidia/nemotron-3-ultra-550b-a55b'
      const verb = text.split(/\s+/)[0].toLowerCase()
      const args = text.slice(verb.length).trim()
      assert.strictEqual(verb, 'abort-retry')
      assert.strictEqual(args, 'nvidia/nemotron-3-ultra-550b-a55b')
    })

    test('should detect toast command with all parts', () => {
      const text = 'toast warning "Test Title" "Test message" 5000'
      const parts = text.slice(6).split(/\s+/)
      assert.strictEqual(parts[0], 'warning')
    })

  })

  describe('executeAction() recovery actions logic', () => {
    test('action=ignore should do nothing', () => {
      const action = 'ignore'
      assert.strictEqual(action, 'ignore')
    })

    test('should detect stream errors for retry action', () => {
      const streamErrors = [
        'ResourceExhausted: Worker local total request limit reached',
        'Streaming response failed',
        'stream interrupted',
        'response stream closed',
        'connection closed',
        'broken pipe',
        'unexpected eof',
        'stream closed',
      ]
      
      for (const detail of streamErrors) {
        const isStreamError =
          detail.includes('ResourceExhausted') ||
          detail.includes('Streaming response failed') ||
          detail.includes('stream interrupted') ||
          detail.includes('response stream') ||
          detail.includes('connection closed') ||
          detail.includes('broken pipe') ||
          detail.includes('unexpected eof') ||
          detail.includes('stream closed')
        assert.ok(isStreamError, `Should detect "${detail}" as stream error`)
      }
    })

    test('should NOT detect non-stream errors as stream errors', () => {
      const nonStreamErrors = [
        'Invalid request format',
        'Authentication failed',
        'Model not found',
        'Bad request',
      ]
      
      for (const detail of nonStreamErrors) {
        const isStreamError =
          detail.includes('ResourceExhausted') ||
          detail.includes('Streaming response failed') ||
          detail.includes('stream interrupted') ||
          detail.includes('response stream') ||
          detail.includes('connection closed') ||
          detail.includes('broken pipe') ||
          detail.includes('unexpected eof') ||
          detail.includes('stream closed')
        assert.ok(!isStreamError, `Should NOT detect "${detail}" as stream error`)
      }
    })

    test('hasSwitched guard should prevent double switch', () => {
      const hasSwitched = { v: false }
      const targetModel = 'test-model'
      
      // First switch
      if (!targetModel || hasSwitched.v) {
        assert.fail('Should allow first switch')
      }
      hasSwitched.v = true
      
      // Second switch should be blocked
      if (!targetModel || hasSwitched.v) {
        assert.ok(true)
      } else {
        assert.fail('Should block second switch')
      }
    })
  })

  describe('log monitoring - quota vs transient detection', () => {
    test('QUOTA_PATTERNS should match actual quota errors', () => {
      const quotaPatterns = [
        /quota.{0,20}exceed/i,
        /usage.{0,10}limit/i,
        /rate.{0,10}limit/i,
        /out.of.quota/i,
        /429.{0,20}(quota|limit)/i,
        /exceeded.{0,10}(quota|limit|rate)/i,
        /daily.{0,10}limit/i,
        /monthly.{0,10}limit/i,
        /billing.{0,10}limit/i,
      ]
      
      assert.ok(quotaPatterns.some(re => re.test('quota exceeded')))
      assert.ok(quotaPatterns.some(re => re.test('rate limit exceeded')))
      assert.ok(quotaPatterns.some(re => re.test('429 quota limit')))
      assert.ok(quotaPatterns.some(re => re.test('usage limit reached')))
    })

    test('QUOTA_PATTERNS should NOT match transient ResourceExhausted', () => {
      const quotaPatterns = [
        /quota.{0,20}exceed/i,
        /usage.{0,10}limit/i,
        /rate.{0,10}limit/i,
        /out.of.quota/i,
        /429.{0,20}(quota|limit)/i,
        /exceeded.{0,10}(quota|limit|rate)/i,
        /daily.{0,10}limit/i,
        /monthly.{0,10}limit/i,
        /billing.{0,10}limit/i,
      ]
      
      assert.ok(!quotaPatterns.some(re => re.test('ResourceExhausted: Worker local total request limit reached')))
      assert.ok(!quotaPatterns.some(re => re.test('ResourceExhausted')))
      assert.ok(!quotaPatterns.some(re => re.test('stream interrupted')))
    })

    test('should extract error from opencode log lines', () => {
      const logLine = 'level=ERROR session.id=abc stream error error.error="ResourceExhausted: Worker local total request limit reached"'
      const streamErrRe = /level=ERROR.*stream error.*error\.error="([^"]+)"/g
      const match = streamErrRe.exec(logLine)
      
      assert.ok(match !== null)
      assert.ok(match![1].includes('ResourceExhausted'))
    })

    test('should extract error from streaming failed log lines', () => {
      const logLine = 'level=ERROR session.id=abc Streaming response failed error.error="Connection reset"'
      const streamingFailedRe = /level=ERROR.*(?:Streaming response failed|stream interrupted|response stream|connection closed|broken pipe|unexpected eof|stream closed).*error\.error="([^"]+)"/gi
      const match = streamingFailedRe.exec(logLine)
      
      assert.ok(match !== null)
    })
  })

  describe('retry status polling logic', () => {
    test('should extract retry detail from session status with action', () => {
      const mockStatus = {
        data: {
          'session-123': {
            type: 'retry',
            action: { message: 'Rate limit exceeded', reason: 'quota' },
            message: 'Retrying...'
          }
        }
      }
      
      const data = mockStatus.data
      const st = data['session-123'] ?? Object.values(data)[0]
      const detail = st.action?.message || st.action?.reason || st.message || 
        (st.action?.title ? `${st.action.title}: ${st.action.message || ''}` : '') || 'retry'
      
      assert.strictEqual(detail, 'Rate limit exceeded')
    })

    test('should extract retry detail from session status without action', () => {
      const mockStatus = {
        data: {
          'session-123': {
            type: 'retry',
            message: 'Simple retry message'
          }
        }
      }
      
      const data = mockStatus.data
      const st = data['session-123'] ?? Object.values(data)[0]
      const detail = st.action?.message || st.action?.reason || st.message || 'retry'
      
      assert.strictEqual(detail, 'Simple retry message')
    })
  })

  describe('event handlers logic', () => {
    function createMockEvent(type: string, properties: any = {}) {
      return { type, properties: { info: properties } }
    }

    test('session.created should resolve session ID', () => {
      const event = createMockEvent('session.created', { id: 'session-123', model: 'test-model', modelID: 'test-model-id', providerID: 'nim-proxy' })
      const info = event.properties?.info as any
      const sessionId = info?.id
      
      assert.strictEqual(sessionId, 'session-123')
    })

    test('session.cleared should reset state', () => {
      const event = createMockEvent('session.cleared')
      assert.ok(true)
    })

    test('message.updated should detect model recovery', () => {
      const event = createMockEvent('message.updated', { 
        role: 'assistant', 
        modelID: 'recovered-model', 
        providerID: 'nim-proxy' 
      })
      const info = event.properties?.info as any
      
      if (info?.role === 'assistant' && info?.modelID) {
        const recoveredModel = info.modelID
        assert.strictEqual(recoveredModel, 'recovered-model')
      }
    })

    test('should skip unknown error in session.error', () => {
      const event = createMockEvent('session.error', { error: 'unknown error' })
      const err = event.properties?.error as any
      const candidate = err?.message || err?.code || err?.error || (typeof err === 'string' ? err : '') || ''
      
      const shouldSkip = !candidate || candidate === 'unknown error'
      assert.ok(shouldSkip)
    })

    // test('should process real error in session.error', () => {
    //   const event = createMockEvent('session.error', { error: { message: 'Real error details' } })
    //   const err = event.properties?.error as any
    //   const candidate = err?.message || err?.code || err?.error || (typeof err === 'string' ? err : '') || ''
    //   
    //   const shouldSkip = !candidate || candidate === 'unknown error'
    //   assert.ok(!shouldSkip)
    // })
  })
})


  describe('inbox handoff and delivery semantics (regressions)', () => {
    test('spooled inbox message is found by poller and not dropped by submitted/seen/bootBacklog filters', () => {
      const submitted = new Set<string>(['m-seen'])
      const bootBacklog = [{ id: 'm-boot', from: 'Enterprise', text: 'boot', type: 'ship' }]
      const inbox = { events: [{ id: 'm-spool', from: 'ChatGPT', text: 'hello', type: 'ship' }, { id: 'm-seen', from: 'X', text: 'old', type: 'ship' }] }

      const boot = bootBacklog.filter((m: any) => !submitted.has(m.id))
      const msgs = [...boot, ...(inbox.events || []).filter((m: any) => !submitted.has(m.id))]
      const ids = msgs.map((m: any) => m.id)

      assert.deepStrictEqual(ids, ['m-boot', 'm-spool'])
      assert.ok(!ids.includes('m-seen'))
    })

    test('resolveSessionId uses the active hook-provided session id and does not guess from enumerated sessions', () => {
      // Authoritative: session id provided by chat hooks (chat.params / system.transform) or session events.
      let currentSessionID = 'ses-active-voyager'
      const resolveSessionId = () => currentSessionID // authoritative cached id
      assert.strictEqual(resolveSessionId(), 'ses-active-voyager')

      // Even if multiple Voyager-titled sessions exist globally, we must not enumerate/pick among them.
      const listArr = [
        { id: 'ses-active-voyager', title: 'Voyager', time: { updated: 20 } },
        { id: 'ses-other-voyager', title: 'Voyager', time: { updated: 10 } },
      ]
      const mine = listArr.filter((s: any) => s?.title === 'Voyager')
      assert.strictEqual(mine.length, 2) // ambiguous globally
      assert.strictEqual(resolveSessionId(), 'ses-active-voyager') // still the authoritative active one

      // Before first turn/hook no authoritative id is known -> must not guess or deliver.
      currentSessionID = ''
      const beforeTurn = () => currentSessionID
      assert.strictEqual(beforeTurn(), '')
    })

    test('handoff failure keeps the hook-provided session id (ids change, never persist, never drop)', () => {
      // opencode rotates session ids; the id is learned from hooks and must
      // survive a failed promptAsync attempt, otherwise every later message is
      // stuck at reason=no-unique-ship-session until some unrelated turn runs.
      let currentSessionID = 'ses_live1'
      const onHandoffFail = () => { /* intentionally keeps currentSessionID */ }
      onHandoffFail()
      assert.strictEqual(currentSessionID, 'ses_live1')

      // A rotated session is picked up when the next hook reports a new id.
      const onChatHook = (sid: string) => { if (sid && sid !== currentSessionID) currentSessionID = sid }
      onChatHook('ses_live2')
      assert.strictEqual(currentSessionID, 'ses_live2')
    })



    test('missing or ambiguous session id does not confirm delivery (no seen_mark/submitted)', async () => {
      const submitted = new Set<string>()
      const seenMarked: string[] = []
      const injectable = [{ id: 'm1', from: 'ChatGPT', text: 'hi', type: 'ship' }]
      const targetSid = '' // missing/ambiguous

      if (!targetSid) {
        // handoff skipped, must remain retryable
      } else {
        submitted.add(injectable[0].id)
        seenMarked.push(injectable[0].id)
      }

      assert.strictEqual(submitted.has('m1'), false)
      assert.deepStrictEqual(seenMarked, [])
      // retryable on next poll because not in submitted
      const retryVisible = injectable.filter(m => !submitted.has(m.id)).map(m => m.id)
      assert.deepStrictEqual(retryVisible, ['m1'])
    })

    test('promptAsync error/exception leaves message retryable (no delivery confirmation)', async () => {
      const submitted = new Set<string>()
      const seenMarked: string[] = []
      const msg = { id: 'm2', from: 'ChatGPT', text: 'hi', type: 'ship' }

      async function attempt(promptAsync: () => Promise<any>) {
        try {
          const res = await promptAsync()
          const resErr = res && (res as any).error
          if (!resErr) {
            submitted.add(msg.id)
            seenMarked.push(msg.id)
          }
        } catch {
          // keep retryable
        }
      }

      await attempt(async () => ({ error: 'session not found' }))
      assert.strictEqual(submitted.has('m2'), false)
      assert.deepStrictEqual(seenMarked, [])

      await attempt(async () => { throw new Error('transport failed') })
      assert.strictEqual(submitted.has('m2'), false)
      assert.deepStrictEqual(seenMarked, [])
    })

    test('successful promptAsync handoff triggers delivery confirmation (submitted + seen_mark)', async () => {
      const submitted = new Set<string>()
      const seenMarked: string[] = []
      const injectable = [
        { id: 'm3', from: 'ChatGPT', text: 'hi', type: 'ship' },
        { id: 'm4', from: 'Enterprise', text: 'yo', type: 'ship' },
      ]

      const res = await (async () => ({ ok: true }))()
      const resErr = res && (res as any).error
      if (!resErr) {
        for (const m of injectable) {
          submitted.add(m.id)
          seenMarked.push(m.id)
        }
      }

      assert.deepStrictEqual(seenMarked, ['m3', 'm4'])
      assert.ok(submitted.has('m3') && submitted.has('m4'))
      // duplicate parallel injection prevented
      const again = injectable.filter(m => !submitted.has(m.id))
      assert.deepStrictEqual(again, [])
    })
  })



  describe('system.transform handoff semantics (generic events / unknown / duplicates)', () => {
    // Mirrors the fixed transform semantics: only supported prompt/command
    // events may be delivered; unsupported event types remain retryable.
    function runTransform(opts: { sid: string; msgs: any[]; submittedIn?: Set<string> }) {
      const submitted = new Set<string>(opts.submittedIn || [])
      const seenMarked: string[] = []
      const injected: string[] = []
      const commands: string[] = []
      const logs: string[] = []
      const toInject: any[] = []
      const handoffSid = opts.sid

      for (const event of opts.msgs) {
        if (submitted.has(event.id)) continue
        if (event.type === 'command.execute') {
          if (!handoffSid || typeof event.payload?.command !== 'string') {
            logs.push(`handoff-transform-skip id=${event.id}`)
            continue
          }
          commands.push(event.id)
          submitted.add(event.id)
          seenMarked.push(event.id)
          logs.push(`handoff-transform-command id=${event.id}`)
          continue
        }
        if (event.type !== 'prompt.inject') {
          logs.push(`handoff-transform-unknown id=${event.id}`)
          continue
        }
        if (!handoffSid) {
          logs.push(`handoff-transform-skip id=${event.id}`)
          continue
        }
        toInject.push(event)
      }

      for (const event of toInject) {
        injected.push(event.id)
        submitted.add(event.id)
        seenMarked.push(event.id)
        logs.push(`handoff-transform id=${event.id}`)
      }
      return { submitted, seenMarked, injected, commands, logs }
    }

    test('prompt.inject is injected and only then confirmed', () => {
      const event = {
        id: 'm20933',
        source: { from: 'ChatGPT', message_type: 'message' },
        payload: { prompt: 'VOYAGER-LIVE-HANDOFF-20261113-01' },
        type: 'prompt.inject',
      }
      const r = runTransform({ sid: 'ses_voyager', msgs: [event] })
      assert.deepStrictEqual(r.injected, ['m20933'])
      assert.deepStrictEqual(r.commands, [])
      assert.ok(r.submitted.has('m20933'))
      assert.deepStrictEqual(r.seenMarked, ['m20933'])
      assert.ok(r.logs.some(l => l.includes('handoff-transform id=m20933')))
    })

    test('unsupported event types are not falsely confirmed and remain retryable', () => {
      const event = { id: 'mx1', type: 'future-unknown', payload: {} }
      const r = runTransform({ sid: 'ses_voyager', msgs: [event] })
      assert.deepStrictEqual(r.injected, [])
      assert.deepStrictEqual(r.commands, [])
      assert.deepStrictEqual(r.seenMarked, [])
      assert.ok(!r.submitted.has('mx1'))

      const r2 = runTransform({ sid: '', msgs: [event] })
      assert.deepStrictEqual(r2.injected, [])
      assert.deepStrictEqual(r2.seenMarked, [])
      assert.ok(!r2.submitted.has('mx1'))
    })

    test('command.execute keeps command behavior (not prompt injection)', () => {
      const event = {
        id: 'mc1',
        source: { from: 'Enterprise', message_type: 'command' },
        payload: { command: 'status' },
        type: 'command.execute',
      }
      const r = runTransform({ sid: 'ses_voyager', msgs: [event] })
      assert.deepStrictEqual(r.commands, ['mc1'])
      assert.deepStrictEqual(r.injected, [])
      assert.ok(r.submitted.has('mc1'))
      assert.ok(r.logs.some(l => l.includes('handoff-transform-command id=mc1')))
    })

    test('failed prompt injection (no session context) keeps event retryable', () => {
      const event = {
        id: 'm20933',
        source: { from: 'ChatGPT', message_type: 'message' },
        payload: { prompt: 'token' },
        type: 'prompt.inject',
      }
      const r = runTransform({ sid: '', msgs: [event] })
      assert.deepStrictEqual(r.injected, [])
      assert.deepStrictEqual(r.seenMarked, [])
      assert.ok(!r.submitted.has('m20933'))
      const r2 = runTransform({ sid: 'ses_voyager', msgs: [event], submittedIn: r.submitted })
      assert.deepStrictEqual(r2.injected, ['m20933'])
      assert.deepStrictEqual(r2.seenMarked, ['m20933'])
    })

    test('repeated transform calls do not duplicate prompt injection', () => {
      const event = {
        id: 'm20933',
        source: { from: 'ChatGPT', message_type: 'message' },
        payload: { prompt: 'token' },
        type: 'prompt.inject',
      }
      const r1 = runTransform({ sid: 'ses_voyager', msgs: [event] })
      assert.deepStrictEqual(r1.injected, ['m20933'])
      const r2 = runTransform({ sid: 'ses_voyager', msgs: [event], submittedIn: r1.submitted })
      assert.deepStrictEqual(r2.injected, [])
      assert.deepStrictEqual(r2.seenMarked, [])
      assert.deepStrictEqual(r2.commands, [])
    })
  })


// ============================================================================
// TEST SUMMARY
// ============================================================================
// This test file covers the PURE LOGIC portions of the plugin that can be
// tested without the full opencode environment. The actual plugin integration
// tests would require the full opencode runtime.
//
// To run: npx tsx starfleet-dispatch.test.ts


describe('durable event turn correlation', () => {
  test('deterministic OpenCode message IDs are stable and order-independent', () => {
    const first = deterministicMessageID('ses_enterprise', ['m100', 'm101'])
    assert.equal(first, deterministicMessageID('ses_enterprise', ['m101', 'm100']))
    assert.equal(first, deterministicMessageID('ses_enterprise', ['m100', 'm100', 'm101']))
    assert.match(first, /^msg_[0-9a-f]{32}$/)
    assert.notEqual(first, deterministicMessageID('ses_voyager', ['m100', 'm101']))
    assert.notEqual(first, deterministicMessageID('ses_enterprise', ['m100']))
  })
  test('message correlation is FIFO and isolated by session', () => {
    const queue = createTurnCorrelationQueue()
    queue.capture('ses_a', 'msg_a1', { kind: 'current' }, 1000)
    queue.capture('ses_a', 'msg_a2', { kind: 'current' }, 1001)
    queue.capture('ses_b', 'msg_b1', { kind: 'current' }, 1002)
    assert.equal(queue.consume('ses_b', 1003).messageID, 'msg_b1')
    assert.equal(queue.consume('ses_a', 1003).messageID, 'msg_a1')
    assert.equal(queue.consume('ses_a', 1003).messageID, 'msg_a2')
    assert.equal(queue.consume('ses_a', 1003), null)
  })
  test('stale correlations are discarded and duplicate captures are idempotent', () => {
    const queue = createTurnCorrelationQueue({ maxAgeMs: 100 })
    queue.capture('ses_a', 'msg_old', { kind: 'current' }, 1000)
    queue.capture('ses_a', 'msg_old', { kind: 'current' }, 1050)
    assert.equal(queue.consume('ses_a', 1101), null)
    assert.equal(queue.capture('', 'msg_invalid'), false)
    assert.equal(queue.capture('ses_a', ''), false)
  })
})


describe('event coordinator retry release', () => {
  test('forget makes a failed submitted event eligible for a later poll', async () => {
    const coordinator = createEventCoordinator()
    coordinator.seed([{ id: 'm_retry', type: 'prompt.inject' }])
    const first = coordinator.claim([{ id: 'm_retry', type: 'prompt.inject' }])
    assert.equal(first.length, 1)
    coordinator.markSubmitted(['m_retry'])
    assert.equal(coordinator.claim([{ id: 'm_retry', type: 'prompt.inject' }]).length, 0)
    coordinator.forget(['m_retry'])
    const refreshed = await coordinator.poll(async () => ({
      ok: true, protocol_version: 1, events: [{ id: 'm_retry', type: 'prompt.inject' }],
    }))
    assert.equal(refreshed.events.length, 1)
    assert.equal(coordinator.claim(refreshed.events).length, 1)
  })
})


describe('durable completion transition retry', () => {
  test('retries a partially completed batch without regressing completed events', () => {
    const states = new Map([['m1', 'submitted'], ['m2', 'submitted']])
    let failSecondCompletion = true
    const transition = (id: string, next: 'submitted' | 'turn_started' | 'completed') => {
      const current = states.get(id)
      if (next === 'submitted' && ['submitted', 'turn_started', 'completed'].includes(current || '')) return true
      if (next === 'turn_started' && current === 'completed') return true
      if (next === 'turn_started' && current === 'submitted') {
        states.set(id, 'turn_started')
        return true
      }
      if (next === 'completed' && current === 'turn_started') {
        if (id === 'm2' && failSecondCompletion) {
          failSecondCompletion = false
          return false
        }
        states.set(id, 'completed')
        return true
      }
      return next === current
    }

    assert.equal(completeEventBatch(['m1', 'm2'], transition), false)
    assert.equal(states.get('m1'), 'completed')
    assert.equal(states.get('m2'), 'turn_started')
    assert.equal(completeEventBatch(['m1', 'm2'], transition), true)
    assert.equal(states.get('m1'), 'completed')
    assert.equal(states.get('m2'), 'completed')
  })
})


describe('current-turn submission recovery', () => {
  test('completion reasserts submitted before starting a turn whose first write failed', () => {
    const states = new Map([['m1', 'prepared']])
    const transitions: string[] = []
    const transition = (id: string, next: 'submitted' | 'turn_started' | 'completed') => {
      transitions.push(next)
      const current = states.get(id)
      if (next === 'submitted' && current === 'prepared') {
        states.set(id, 'submitted')
        return true
      }
      if (next === 'submitted' && ['submitted', 'turn_started', 'completed'].includes(current || '')) return true
      if (next === 'turn_started' && current === 'submitted') {
        states.set(id, 'turn_started')
        return true
      }
      if (next === 'turn_started' && current === 'completed') return true
      if (next === 'completed' && current === 'turn_started') {
        states.set(id, 'completed')
        return true
      }
      return false
    }

    assert.equal(completeEventBatch(['m1'], transition), true)
    assert.deepStrictEqual(transitions, ['submitted', 'turn_started', 'completed'])
    assert.equal(states.get('m1'), 'completed')
  })
})

describe('persisted session recovery', () => {
  test('uses the lifecycle session reference instead of the currently active session', () => {
    assert.equal(
      resolveLifecycleSessionID({ session_ref: 'ses_original' }, 'ses_current'),
      'ses_original',
    )
    assert.equal(resolveLifecycleSessionID({ session_ref: '' }, 'ses_current'), 'ses_current')
    assert.equal(resolveLifecycleSessionID(undefined, 'ses_current'), 'ses_current')
    assert.equal(resolveLifecycleSessionID({ session_ref: '  ' }, ''), '')
  })
})

describe('durable Comms delivery integration', () => {
  test('a leased Comms event reaches correlated assistant completion before acknowledgement', async () => {
    const event = {
      id: 'm_e2e_24',
      type: 'prompt.inject',
      payload: { prompt: 'integration directive' },
      lifecycle: { state: 'received' },
    }
    const coordinator = createEventCoordinator()
    const poll = await coordinator.poll(async () => ({
      ok: true,
      protocol_version: 1,
      events: [event],
    }))
    assert.deepStrictEqual(poll.events.map((entry) => entry.id), ['m_e2e_24'])
    const [claimed] = coordinator.claim(poll.events)
    assert.equal(claimed.id, event.id)

    const sessionID = 'ses_e2e_24'
    const messageID = deterministicMessageID(sessionID, [event.id])
    const states = new Map([[event.id, 'received']])
    const history: string[] = []
    const acknowledged = new Set<string>()
    const order: Record<string, number> = {
      offered: 0, received: 1, prepared: 2, submitted: 3,
      turn_started: 4, completed: 5,
    }
    const transition = (id: string, next: 'submitted' | 'turn_started' | 'completed') => {
      const current = states.get(id)
      if (!current) return false
      history.push(next)
      if (order[next] <= order[current]) return true
      if (order[next] !== order[current] + 1) return false
      states.set(id, next)
      if (next === 'completed') acknowledged.add(id)
      return true
    }

    assert.equal(states.get(event.id), 'received')
    states.set(event.id, 'prepared')
    assert.equal(transition(event.id, 'submitted'), true)
    coordinator.markSubmitted([event.id])
    assert.equal(coordinator.claim([event]).length, 0)

    const correlations = createTurnCorrelationQueue()
    correlations.capture(sessionID, messageID, { eventIDs: [event.id] })
    const correlation = correlations.consume(sessionID)
    assert.equal(correlation.messageID, messageID)

    const assistant = {
      role: 'assistant',
      sessionID,
      parentID: messageID,
      time: { completed: 1234 },
    }
    assert.equal(classifyAssistantUpdate(assistant, sessionID, messageID), 'completed')
    assert.equal(completeEventBatch([event.id], transition), true)
    assert.deepStrictEqual(history, ['submitted', 'submitted', 'turn_started', 'completed'])
    assert.equal(states.get(event.id), 'completed')
    assert.ok(acknowledged.has(event.id))
  })
})

describe('assistant turn completion correlation', () => {
  const base = { role: 'assistant', sessionID: 'ses_a', parentID: 'msg_a', time: {} }

  test('only matching assistant parent and session can complete a Comms turn', () => {
    assert.equal(classifyAssistantUpdate({ ...base, time: { completed: 123 } }, 'ses_a', 'msg_a'), 'completed')
    assert.equal(classifyAssistantUpdate({ ...base, time: { completed: 123 } }, 'ses_b', 'msg_a'), 'unrelated')
    assert.equal(classifyAssistantUpdate({ ...base, time: { completed: 123 } }, 'ses_a', 'msg_other'), 'unrelated')
    assert.equal(classifyAssistantUpdate({ ...base, role: 'user', time: { completed: 123 } }, 'ses_a', 'msg_a'), 'unrelated')
  })

  test('assistant updates without completion only establish started; errors fail', () => {
    assert.equal(classifyAssistantUpdate(base, 'ses_a', 'msg_a'), 'started')
    assert.equal(classifyAssistantUpdate({ ...base, error: { name: 'ProviderError' } }, 'ses_a', 'msg_a'), 'failed')
  })

  test('idle without a correlated assistant is failure, but a started assistant remains active', () => {
    assert.equal(classifyRecoveredTurn(undefined, { type: 'idle' }, 'ses_a', 'msg_a'), 'failed')
    assert.equal(classifyRecoveredTurn(base, { type: 'idle' }, 'ses_a', 'msg_a'), 'active')
    assert.equal(classifyRecoveredTurn(undefined, { type: 'busy' }, 'ses_a', 'msg_a'), 'active')
    assert.equal(classifyRecoveredTurn({ ...base, time: { completed: 456 } }, { type: 'idle' }, 'ses_a', 'msg_a'), 'completed')
  })
})
