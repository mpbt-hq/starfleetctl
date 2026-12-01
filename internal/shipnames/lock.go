// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package shipnames

import (
	"path/filepath"
	"time"

	"github.com/metux/starfleetctl/internal/flock"
)

// assignLock mirrors bash's `flock -w 10 9` — a fixed 10s wait, not
// configurable (unlike LOCK_WAIT elsewhere), matching scripts/ship-names.
// Assignment, reservation, release, garbage collection, and PID handoff use
// this shared lock. Read-only list/flagship operations do not need it.
func (r *Registry) assignLock() (*flock.Handle, error) {
	path := filepath.Join(r.ShipsDir, ".assign.lock")
	return flock.Lock(path, flock.Options{Timeout: 10 * time.Second})
}
