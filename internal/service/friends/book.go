package friends

import (
	"sync"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Lists caches the stored friends lists of accounts signed in to friends on
// any title sharing it (one per store), so every title sees each change.
type Lists struct {
	mu       sync.Mutex
	accounts map[string]*account
}

// account is one account's entry in Lists, guarded by Lists.mu except write.
type account struct {
	// write serializes the account's list reads and writes with their
	// publication, so the cache follows storage commit order.
	write sync.Mutex
	// users hold or wait for write; refs are runtimes with its friends channel.
	users, refs int
	// friends is the cached list (friend key -> entry) while refs > 0.
	friends map[string]storage.Friend
}

// NewLists returns an empty cache; give one to every title on the same store.
func NewLists() *Lists { return &Lists{accounts: map[string]*account{}} }

// entry returns key's account, creating it; b.mu is held.
func (b *Lists) entry(key string) *account {
	a := b.accounts[key]
	if a == nil {
		a = &account{}
		b.accounts[key] = a
	}
	return a
}

// tidy drops an account nobody uses; b.mu is held.
func (b *Lists) tidy(key string, a *account) {
	if a.users == 0 && a.refs == 0 && b.accounts[key] == a {
		delete(b.accounts, key)
	}
}

// acquire keeps key's list cached for one more runtime's friends channel.
func (b *Lists) acquire(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entry(key).refs++
}

// release undoes acquire; the last release drops the cached list.
func (b *Lists) release(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.accounts[key]
	if a == nil || a.refs == 0 {
		return
	}
	if a.refs--; a.refs == 0 {
		a.friends = nil
	}
	b.tidy(key, a)
}

// serialize runs op, a read or write of key's stored list followed by its
// publication, after every earlier one for key has finished.
func (b *Lists) serialize(key string, op func() error) error {
	b.mu.Lock()
	a := b.entry(key)
	a.users++
	b.mu.Unlock()
	a.write.Lock()
	defer func() {
		a.write.Unlock()
		b.mu.Lock()
		a.users--
		b.tidy(key, a)
		b.mu.Unlock()
	}()
	return op()
}

// edit applies change to key's cached list, if any; call it within serialize.
func (b *Lists) edit(key string, change func(map[string]storage.Friend)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if a := b.accounts[key]; a != nil && a.refs > 0 {
		if a.friends == nil {
			a.friends = map[string]storage.Friend{}
		}
		change(a.friends)
	}
}

// load replaces key's cached list, if any, with a stored one read within
// serialize.
func (b *Lists) load(key string, listed []storage.Friend) {
	b.edit(key, func(friends map[string]storage.Friend) {
		clear(friends)
		for _, friend := range listed {
			friends[storage.Fold(friend.Name)] = storage.Friend{Name: friend.Name, Group: friend.Group}
		}
	})
}

// friend is target's entry in owner's cached list.
func (b *Lists) friend(owner, target string) (storage.Friend, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := b.accounts[owner]
	if a == nil {
		return storage.Friend{}, false
	}
	entry, ok := a.friends[target]
	return entry, ok
}
