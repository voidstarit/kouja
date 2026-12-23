package operations

import (
	"context"
	"sync"
)

type lockTable struct {
	mu      sync.Mutex
	entries map[string]*lockEntry
}

type lockEntry struct {
	token chan struct{}
	refs  int
}

func newLockTable() *lockTable {
	return &lockTable{entries: make(map[string]*lockEntry)}
}

// Lock acquires the keyed lock or returns the context error while waiting.
// A canceled waiter must not keep holding a reference to the entry or block
// another operation for the same key.
func (table *lockTable) Lock(ctx context.Context, key string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	table.mu.Lock()
	entry := table.entries[key]
	if entry == nil {
		entry = &lockEntry{token: make(chan struct{}, 1)}
		entry.token <- struct{}{}
		table.entries[key] = entry
	}
	entry.refs++
	table.mu.Unlock()

	drop := func() {
		table.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(table.entries, key)
		}
		table.mu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		drop()
		return nil, err
	}

	select {
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	case <-entry.token:
		var once sync.Once
		return func() {
			once.Do(func() {
				entry.token <- struct{}{}
				drop()
			})
		}, nil
	}
}
