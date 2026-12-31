# comms

Cross-session messaging and status board for coordinating ships.

## Synopsis

```
starfleetctl comms <command> [args...]
```

## How It Works

Each ship writes a heartbeat file and reads messages from a shared
state directory underneath `.starfleet-ai/var/...`.

## Message Format

Messages are JSON files stored in `msgs/<target>/unseen/`:

```json
{
  "id": "m0042",
  "epoch": 1753190400,
  "iso": "2026-07-21T12:00:00Z",
  "from": "Enterprise",
  "target": "Voyager",
  "text": "model gpt-4o",
  "type": "command"
}
```

**Fields:**

| Field | Required | Description |
|-------|----------|-------------|
| `id` | yes | Unique message ID (`m0001`, `m0002`, …) |
| `epoch` | yes | Unix timestamp |
| `iso` | yes | ISO 8601 timestamp |
| `from` | yes | Sender ship ID |
| `target` | yes | Recipient ship ID or `all` for broadcast |
| `text` | yes | Message body |
| `type` | yes | Message type (see below) |
| `reply_to` | no | ID of message being replied to |
| `attach` | no | Attachment filename if present |

**Message types (`type` field):**

| Type | Plugin behavior | CLI command |
|------|-----------------|-------------|
| `ship` | Injected as system prompt (directive) | `tell`, `broadcast` |
| `user` | Injected as system prompt (directive) | `tell`, `broadcast` |
| `control` | Injected as system prompt (directive) | `tell`, `broadcast` |
| `command` | Executed locally by plugin, NOT injected | `cmd` |

**Commands** (`type=command`) — executed by opencode plugin's `handleMessage()`:

| Verb | Args | Effect |
|------|------|--------|
| `model` | `<model-name>` | Switch session model (e.g. `model gpt-4o`) |
| `quit` | — | Gracefully shut down the session |
| `reset` | — | Clear session conversation |
| `status` | — | Report status back to sender |

```sh
# Commands (executed, not injected as text)
starfleetctl comms cmd Voyager model gpt-4o
starfleetctl comms cmd Voyager quit
starfleetctl comms cmd Voyager reset

# Directives (injected as system prompt)
starfleetctl comms tell Voyager "run tests"
starfleetctl comms broadcast "roll call"
```

## Environment Variables

| Variable | Default | Description |
|---|---|---|
| `STARFLEET_SHIP_ID` | `anon-<pid>` when unset | Unique ship identifier (launchers normally set it explicitly) |
| `STARFLEET_BUS_DIR` | `.starfleet-ai/var/comms` | Storage directory |
| `STARFLEET_BUS_TTL` | `900` (15 min) | Heartbeat time-to-live |
| `PROJECT` | — | Project label on the board |
| `AGENT_CONTROLLER` | `control` | Control agent for `ask`/`reply` |

## Commands

### Status and Heartbeat

```sh
# Post/update your status
starfleetctl comms status working "building feature X"
starfleetctl comms status idle
starfleetctl comms status blocked "waiting for review"

# Refresh heartbeat without changing state (for monitor loops)
starfleetctl comms touch

# Remove your heartbeat (call on session exit)
starfleetctl comms clear
```

The unified status record `status/<ship>.json` carries the heartbeat plus the
plugin-liveness fields. Its `pid` field describes the **long-lived ship
process** (the opencode process), not whichever helper wrote the record last:
only the ship process itself may set it, by transmitting it explicitly
(`comms health update --pid`, done by the opencode plugin). All other writers —
`comms status`, the ack path (`comms init`), `comms touch` — run as short-lived
helper processes and preserve a still-alive recorded PID instead of installing
their own, so a running ship does not look dead as soon as a helper exits. A
recorded PID that is no longer alive proves nothing: such a ship counts as
ended (e.g. for `comms health` and for the wormhole daemon's local ship set).

### Board

```sh
# See all ships and their status
starfleetctl comms board

# Machine-readable output
starfleetctl comms board --json
```

Output columns: `AGENT`, `PROJECT`, `STATE`, `AGE`, `INBOX`, `ATTACH`, `NOTE`. Stale entries (older than `STARFLEET_BUS_TTL`) are marked `[STALE]`.

### Directives (Messaging)

```sh
# Send a message to a specific ship
starfleetctl comms tell Voyager "run tests on branch feature-x"

# Ship names with spaces MUST be quoted
starfleetctl comms tell 'Wild Mary' "check status"

# Broadcast to all ships
starfleetctl comms broadcast "build is broken, hold off"

# Send large payloads via stdin (bypasses ARG_MAX limit)
cat report.txt | starfleetctl comms tell Voyager --stdin

# Check your inbox
starfleetctl comms inbox

# Acknowledge a directive (removes from inbox)
starfleetctl comms ack m0042
starfleetctl comms ack m0042 "done"
```

**Note:** `tell` and `cmd` print a warning to stderr when the target ship has no heartbeat on the board (e.g. not running or stale). The message is still delivered — the warning is informational only.

### Ask/Reply (Blocking Questions)

```sh
# Ask the flagship a question (blocks until reply)
starfleetctl comms ask "should I force-push?"

# Custom controller and timeout
starfleetctl comms ask "approve PR?" --to control --timeout 30

# Reply to a pending question (control side)
starfleetctl comms reply m0042 "yes, proceed"

# List pending questions (control side)
starfleetctl comms asks
```

### Large Payloads

Messages over 768 bytes are auto-spilled into attachments:

```sh
# Retrieve a large payload
starfleetctl comms get m0042              # print to stdout
starfleetctl comms get m0042 --out file  # write to file
```

### Maintenance

```sh
# List all directives (control side)
starfleetctl comms msgs

# Show recent events
starfleetctl comms events 20

# Garbage-collect stale entries
starfleetctl comms prune
```

## OpenCode delivery lifecycle

The OpenCode plugin uses a durable lifecycle for injectable Comms events. State
is stored per target ship under `event-lifecycle/<ship>/<event-id>.json` in the
Comms bus directory. Writes use a temporary file, fsync, atomic rename, and the
same bus lock used by message acknowledgement.

The normal path is:

`offered -> received -> prepared -> submitted -> turn_started -> completed`

An event can instead enter `failed`; it becomes pollable again after bounded
exponential backoff. Polling takes a two-minute, exclusive consumer lease.
Expired leases can be recovered after a plugin/process restart. The generic
dispatch API exposes `events.transition` and `events.release`; session and
message correlation values are opaque strings to Go.

OpenCode correlation is adapter-owned:

- New-turn delivery passes a deterministic `msg_...` `messageID` to
  `session.promptAsync`. Retrying the same event batch in the same session
  reuses that ID.

- Current-turn delivery captures `output.message.id` and `sessionID` in the
  awaited `chat.message` hook, then consumes only the matching session's
  pending correlation in `experimental.chat.system.transform`.

OpenCode client calls on the Comms delivery path are bounded to 15 seconds by
default (configurable with `STARFLEET_OPENCODE_REQUEST_TIMEOUT_MS`, capped at 90
seconds). A timeout releases the event for the normal durable retry/backoff
path. Because a timed-out `promptAsync` may still be accepted server-side,
retries reuse the same deterministic message ID and must reconcile the
correlated message before treating delivery as complete.
- A matching assistant `message.updated` with `parentID` equal to the
  correlated user message and `time.completed` present is the completion
  signal. A correlated assistant/session error moves the event to `failed`.
  Session `busy` may establish `turn_started`; `idle` never proves
  completion.
- Only `completed` moves the Comms message to `seen`. The legacy
  `seen_mark` command remains for older plugins and locally handled command
  messages; it is not model-turn completion evidence.

A completed model turn is not the same as a completed agent task. Task status
remains governed by the explicit task lifecycle and its acceptance evidence.

## Interoperability

Reads/writes JSON message format. Go and bash sessions can operate on the same bus concurrently.
