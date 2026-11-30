// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright © 2026 Enrico Weigelt, metux IT consult

package modelproxy

import (
	"context"
	"testing"
	"time"
)

func TestCatalogLoadTimeoutCachesEmptyCatalog(t *testing.T) {
	store := &catalogStore{}
	calls := 0
	run := func(ctx context.Context) ([]byte, error) {
		calls++
		<-ctx.Done()
		return nil, ctx.Err()
	}

	got := store.loadWithRunner(20*time.Millisecond, run)
	if got == nil {
		t.Fatal("timed-out optional catalog should be cached as an empty map")
	}
	if len(got) != 0 {
		t.Fatalf("timed-out catalog has %d entries, want 0", len(got))
	}
	if calls != 1 {
		t.Fatalf("catalog command calls = %d, want 1", calls)
	}

	// A failed catalog lookup is negative-cached for the normal TTL, so
	// concurrent ship startups do not each pay the timeout again.
	got = store.loadWithRunner(20*time.Millisecond, func(context.Context) ([]byte, error) {
		calls++
		return []byte("unexpected retry"), nil
	})
	if got == nil || len(got) != 0 {
		t.Fatalf("cached catalog = %#v, want empty map", got)
	}
	if calls != 1 {
		t.Fatalf("catalog command retried after timeout: calls = %d, want 1", calls)
	}
}
