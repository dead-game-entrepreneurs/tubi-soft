package storage

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
)

// Memory is an in-process Store for tests and quick local runs. Nothing
// survives a restart.
type Memory struct {
	// mu guards every field below and every value kept through state. Methods
	// in other files of this package (title ladders) must hold mu while they
	// touch Memory, and must not call back into exported Memory methods while
	// holding it (sync.Mutex is not reentrant).
	mu        sync.Mutex
	accounts  map[string]*memoryAccount // by name_key
	friends   map[string]map[string]string
	ignores   map[string]map[string]bool
	countries map[string]string
	routerKey []byte
	states    map[string]any
}

type memoryAccount struct {
	name                 string
	salt, hash           []byte
	createdAt, lastLogin time.Time
}

var _ Store = (*Memory)(nil)

func NewMemory() *Memory {
	return &Memory{
		accounts:  map[string]*memoryAccount{},
		friends:   map[string]map[string]string{},
		ignores:   map[string]map[string]bool{},
		countries: map[string]string{},
		states:    map[string]any{},
	}
}

// state returns the value kept under name, creating it with init on first use.
// The caller must hold m.mu. It lets other files of this package keep their own
// tables on Memory without adding fields here, for example:
//
//	ladder := m.state("r6", func() any { return &r6Memory{} }).(*r6Memory)
func (m *Memory) state(name string, init func() any) any {
	v, ok := m.states[name]
	if !ok {
		v = init()
		m.states[name] = v
	}
	return v
}

func (m *Memory) CreateAccount(ctx context.Context, username, password string) (bool, error) {
	if !validCredentials(username, password, true) {
		return false, ErrInvalidAccount
	}
	salt, hash := newCredentials(password) // outside the lock: scrypt is slow
	m.mu.Lock()
	defer m.mu.Unlock()
	k := Fold(username)
	if _, exists := m.accounts[k]; exists {
		return false, nil
	}
	m.accounts[k] = &memoryAccount{name: username, salt: salt, hash: hash, createdAt: time.Now()}
	return true, nil
}

func (m *Memory) VerifyAccount(ctx context.Context, username, password string) (bool, error) {
	if !validCredentials(username, password, false) {
		return false, nil
	}
	k := Fold(username)
	m.mu.Lock()
	a, found := m.accounts[k]
	var salt, hash []byte
	if found {
		salt, hash = a.salt, a.hash
	}
	m.mu.Unlock()
	if !checkPassword(password, salt, hash, found) {
		return false, nil
	}
	m.mu.Lock()
	if a, ok := m.accounts[k]; ok {
		a.lastLogin = time.Now()
	}
	m.mu.Unlock()
	return true, nil
}

func (m *Memory) FindAccount(ctx context.Context, username string) (string, bool, error) {
	if username == "" || runeLen(username) > maxUsername {
		return "", false, nil
	}
	k, ok := key(username)
	if !ok {
		return "", false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.accounts[k]; ok {
		return a.name, true, nil
	}
	return "", false, nil
}

func (m *Memory) SearchAccounts(ctx context.Context, text string, limit int) ([]string, error) {
	if _, ok := searchPattern(text); !ok {
		return []string{}, nil
	}
	needle := Fold(text)
	m.mu.Lock()
	var keys []string
	for k := range m.accounts {
		if strings.Contains(k, needle) { // LIKE %needle% with wildcards escaped
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if limit >= 0 && len(keys) > limit {
		keys = keys[:limit]
	}
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = m.accounts[k].name
	}
	m.mu.Unlock()
	return names, nil
}

func (m *Memory) Friends(ctx context.Context, owner string) ([]Friend, error) {
	list := []Friend{}
	o, ok := key(owner)
	if !ok {
		return list, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := sortedKeys(m.friends[o])
	for _, k := range keys {
		if a, ok := m.accounts[k]; ok {
			list = append(list, Friend{Name: a.name, Group: m.friends[o][k]})
		}
	}
	return list, nil
}

func (m *Memory) AddFriend(ctx context.Context, owner, friend, group string) (string, bool, error) {
	if friend == "" || Fold(friend) == Fold(owner) || !validGroup(group) {
		return "", false, nil
	}
	o, ok1 := key(owner)
	f, ok2 := key(friend)
	if !ok1 || !ok2 {
		return "", false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accounts[o] == nil || m.accounts[f] == nil {
		return "", false, nil
	}
	list := m.friends[o]
	if list == nil {
		list = map[string]string{}
		m.friends[o] = list
	}
	if _, exists := list[f]; !exists && len(list) >= MaxFriends {
		return "", false, nil
	}
	list[f] = group
	return m.accounts[f].name, true, nil
}

func (m *Memory) RemoveFriend(ctx context.Context, owner, friend string) (bool, error) {
	if friend == "" {
		return false, nil
	}
	o, ok1 := key(owner)
	f, ok2 := key(friend)
	if !ok1 || !ok2 {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.friends[o][f]; !ok {
		return false, nil
	}
	delete(m.friends[o], f)
	return true, nil
}

func (m *Memory) Ignored(ctx context.Context, owner string) ([]string, error) {
	names := []string{}
	o, ok := key(owner)
	if !ok {
		return names, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range sortedKeys(m.ignores[o]) {
		if a, ok := m.accounts[k]; ok {
			names = append(names, a.name)
		}
	}
	return names, nil
}

func (m *Memory) AddIgnored(ctx context.Context, owner, name string) (string, bool, error) {
	if name == "" || runeLen(name) > maxUsername || Fold(name) == Fold(owner) {
		return "", false, nil
	}
	o, ok1 := key(owner)
	n, ok2 := key(name)
	if !ok1 || !ok2 {
		return "", false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accounts[o] == nil || m.accounts[n] == nil {
		return "", false, nil
	}
	list := m.ignores[o]
	if list == nil {
		list = map[string]bool{}
		m.ignores[o] = list
	}
	if !list[n] && len(list) >= MaxIgnored {
		return "", false, nil
	}
	list[n] = true
	return m.accounts[n].name, true, nil
}

func (m *Memory) RemoveIgnored(ctx context.Context, owner, name string) (bool, error) {
	if name == "" || runeLen(name) > maxUsername {
		return false, nil
	}
	o, ok1 := key(owner)
	n, ok2 := key(name)
	if !ok1 || !ok2 {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ignores[o][n] {
		return false, nil
	}
	delete(m.ignores[o], n)
	return true, nil
}

func (m *Memory) Ignoring(ctx context.Context, owner string, names []string) (map[string]bool, error) {
	found := map[string]bool{}
	o, ok := key(owner)
	if !ok {
		return found, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, name := range names {
		if k := Fold(name); m.ignores[o][k] {
			found[k] = true
		}
	}
	return found, nil
}

func (m *Memory) SetCountry(ctx context.Context, owner, code string) (bool, error) {
	if !ValidCountry(code) {
		return false, nil
	}
	o, ok := key(owner)
	if !ok {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accounts[o] == nil {
		return false, nil
	}
	if code == "" {
		delete(m.countries, o)
	} else {
		m.countries[o] = code
	}
	return true, nil
}

func (m *Memory) Country(ctx context.Context, name string) (string, error) {
	k, ok := key(name)
	if !ok {
		return "", nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.countries[k], nil
}

func (m *Memory) RouterKey(ctx context.Context, generate func() ([]byte, error)) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.routerKey == nil {
		pem, err := generate()
		if err != nil {
			return nil, err
		}
		m.routerKey = slices.Clone(pem)
	}
	return slices.Clone(m.routerKey), nil
}

func sortedKeys[V any](set map[string]V) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
