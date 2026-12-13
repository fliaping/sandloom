package runtime

import (
	"sync"
)

// localSandboxLocks provides nanosecond-speed non-blocking shared/exclusive
// locking for local-storage sandboxes (where only this single worker process
// accesses the workspace directory), avoiding 10 filesystem syscalls per call.
type localSandboxLocks struct {
	mu      sync.RWMutex
	entries map[string]*sandboxLockEntry
}

type sandboxLockEntry struct {
	global sync.RWMutex
	mu     sync.RWMutex
	scopes map[string]*sync.Mutex
	paths  map[string]*sync.RWMutex
}

func newLocalSandboxLocks() *localSandboxLocks {
	return &localSandboxLocks{entries: make(map[string]*sandboxLockEntry)}
}

func (l *localSandboxLocks) get(sandboxID string) *sandboxLockEntry {
	l.mu.RLock()
	e := l.entries[sandboxID]
	l.mu.RUnlock()
	if e != nil {
		return e
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e = l.entries[sandboxID]
	if e == nil {
		e = &sandboxLockEntry{
			scopes: make(map[string]*sync.Mutex),
			paths:  make(map[string]*sync.RWMutex),
		}
		l.entries[sandboxID] = e
	}
	return e
}

func (l *localSandboxLocks) delete(sandboxID string) {
	l.mu.Lock()
	delete(l.entries, sandboxID)
	l.mu.Unlock()
}

func (e *sandboxLockEntry) scopeMutex(scope string) *sync.Mutex {
	e.mu.RLock()
	m := e.scopes[scope]
	e.mu.RUnlock()
	if m != nil {
		return m
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m = e.scopes[scope]
	if m == nil {
		m = &sync.Mutex{}
		e.scopes[scope] = m
	}
	return m
}

func (e *sandboxLockEntry) pathRWMutex(canonical string) *sync.RWMutex {
	e.mu.RLock()
	m := e.paths[canonical]
	e.mu.RUnlock()
	if m != nil {
		return m
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m = e.paths[canonical]
	if m == nil {
		m = &sync.RWMutex{}
		e.paths[canonical] = m
	}
	return m
}
