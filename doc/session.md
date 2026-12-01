# session

Agent session management using termctl terminals.

## Synopsis

```
starfleetctl session <command> [args...]
```

## Commands

### attach

```sh
# Attach to a running terminal (shared read-write)
starfleetctl session attach Enterprise

# List running terminals
starfleetctl session attach --list
```

Resolves agent IDs, ship names, bus handles, or unique substrings.

### run

```sh
# Launch a new agent session
starfleetctl session run 25.2 --client opencode --name Voyager

# With additional options
starfleetctl session run 25.2 \
  --client claude \
  --name Enterprise \
  --tier standard \
  --supervisor admin \
  --permission-mode controlled

# Print launch variables instead of starting
starfleetctl session run 25.2 --print
```

### ship-run

```sh
# Start a background ship (detached termctl terminal)
starfleetctl session ship-run --name Voyager

# With specific model
starfleetctl session ship-run --name Voyager --model opencode/big-pickle
```

Launches an opencode control-agent session in a detached terminal. The ship
appears on the fleet board and participates in comms communication.


### Restart (PTY-preserving)

```sh
# Restart the OpenCode child in place; optionally select a replacement model
starfleetctl session restart Voyager
starfleetctl session restart Voyager --model nvidia/nemotron-3-ultra-550b-a55b
```

For PTY-backed ships, restart is handled by the in-PTY supervisor. The existing
`termctl-run` owner, `TermHandle`, PTY, control FIFO, terminal screen and
scrollback remain alive. Only the OpenCode child process group is replaced.
The supervisor transfers the PTY foreground process group to the child while
it runs and restores itself after the child exits, so keyboard input and
Ctrl-C continue to target the foreground OpenCode process.

Before stopping the old child, the supervisor validates the replacement model
and writes a separate configuration file for the new child generation. It
resumes the exact confirmed OpenCode session ID; it never resends the initial
prompt to a new session as a fallback. A successful restart acknowledgement
requires a fresh plugin-start event correlated to the new PID, a fresh plugin
heartbeat, the effective model and a session ID. Missing or stale readiness
data fails closed, and a failed replacement is rolled back to the previous
model when possible.

API-mode and legacy sessions without the in-PTY supervisor do not support this
restart operation and are rejected explicitly. Do not implement restart by
sending `stop` through the termctl control FIFO: that command stops the whole
PTY session and is reserved for an explicit ship stop.

### stop

```sh
# Stop a session
starfleetctl session stop Voyager
```

Kills the terminal, clears the comms heartbeat, and releases the ship name.

Only detached ships may be stopped this way — check the launch type with
`starfleetctl session list` first. Ships launched with launch type `terminal`
have a human at that console; leave them running and ask the praetor to stop
them by hand.

### autoscale

```sh
# Show fleet size and capacity
starfleetctl session autoscale status
starfleetctl session autoscale status --max 8

# Spawn additional agents as needed
starfleetctl session autoscale need 3 \
  --reason "heavy PR backlog" \
  --client opencode \
  --dry-run
```

## Startup tracing

Ship startup writes timestamped `starfleet-startup` records to standard error.
The records include a shared `start_id`, ship identity, PID, phase, event and
elapsed time. The same identifier is propagated from the launcher through
`termctl-run`, the in-PTY supervisor and the OpenCode child, so output from
different processes can be correlated.

The trace covers terminal-run preparation, model-proxy configuration,
per-provider catalog discovery, model validation, generated config, client
environment construction, client dispatch, termctl command construction and
each termctl spawn step (pipe directory, executable lookup, child identity,
log open, process start, PID file, Comms initialization and initial heartbeat),
followed by supervisor control-socket publication, OpenCode exec and
plugin/model readiness. Provider records include the provider ID, request
duration and number of discovered models; they never include API keys.

The launcher-side records are written to the invoking console. The detached
`termctl-run` process and its supervisor write to the per-ship log/PTY; inspect
`.starfleet-ai/var/ships/<ship>.log` (or the configured ship log) while a launch is
still preparing. A missing `run_client_env` end event localizes a stall to
client environment construction; after that, the last `termctl_*` phase
identifies the exact spawn/Comms operation that has not returned.

For an interactive launch, pre-spawn records are printed on the invoking
console and supervisor records are also visible on the ship's PTY. Detached
ships capture child stdout/stderr in their per-ship log. Search those streams
for `starfleet-startup` and group records by `start_id`.

## Ship Names

```sh
# Assign the next available ship name
starfleetctl ship-names assign

# Assign as flagship (control agent)
starfleetctl ship-names assign flagship

# List assigned names
starfleetctl ship-names list
starfleetctl ship-names list --json

# Release a name
starfleetctl ship-names release Voyager

# Garbage-collect stale names
starfleetctl ship-names gc

# Get shell environment (PS1 prefix, EXIT trap)
eval "$(starfleetctl ship-names shell-env)"
```

### Automatic allocation

When a session is started without an explicit name, starfleetctl normally
takes the first available name from the configured ship-name list. The list
is processed in order: with the built-in defaults, worker names start with
`Defiant`, `Voyager`, `Discovery`, `Excelsior`, and so on. Thus, when all
these names are free, the first automatically named worker gets `Defiant`,
the next gets `Voyager`, and the next gets `Discovery`. The flagship name
(default `Enterprise`) is excluded from the worker pool.

The order can be customized with `fleet.ship_names` in
`.starfleet-ai/conf/fleet.yaml`. The legacy
`.starfleet-ai/conf/ship-names.yaml` is also supported when no list is
configured in `fleet.yaml`.

Before scanning the list, the allocator makes a best-effort attempt to reuse
a stale reservation recorded for the current TTY. This is only a restart
convenience, not a persistent TTY-to-ship assignment. In the usual case,
automatic allocation follows the configured list order; it does not bind a
ship name permanently to a terminal.

### Explicit names and reservations

Use the launch command's `--name` option when a particular identity is
required, for example:

```sh
./run-opencode.ship --name Voyager
```

A name can be owned by only one live runner/OpenCode session at a time.
Starting another session with an already-used name is rejected rather than
sharing the existing ship identity or OpenCode session. A reservation remains
in use while either its runner process or its recorded OpenCode process is
alive. Once both have exited, the stale reservation can be reclaimed by a
later allocation or by `starfleetctl ship-names gc`.

## Worktrees

```sh
# Create a throwaway worktree
starfleetctl worktree add

# List worktrees
starfleetctl worktree list

# Remove a worktree
starfleetctl worktree remove <branch>
```
