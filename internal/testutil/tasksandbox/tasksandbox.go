// Package tasksandbox is a runtime.TaskSandboxStore in memory, for tests that drive
// TaskSandboxes without a database. Production keeps task sandboxes in the runtime schema.
package tasksandbox

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/upmo-ai/upmo/internal/runtime"
)

// Memory is a TaskSandboxStore in memory with the rules of the runtime schema:
// Fill and DropClaim match the claim's hash, MarkReady needs the sandbox, and
// a row never ready and past its expiry is stale. The zero value is ready.
type Memory struct {
	mu   sync.Mutex
	rows map[string]*row
}

// row is one task sandbox. An empty sandbox id is a pending task sandbox.
type row struct {
	sandbox string
	hash    []byte
	expires time.Time
	ready   bool
}

var _ runtime.TaskSandboxStore = (*Memory)(nil)

// Claim records a pending task sandbox, or answers runtime.ErrAlreadyHeld.
func (m *Memory) Claim(_ context.Context, taskID string, ttl time.Duration, secretHash []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, taken := m.rows[taskID]; taken {
		return runtime.ErrAlreadyHeld
	}
	if m.rows == nil {
		m.rows = map[string]*row{}
	}
	m.rows[taskID] = &row{hash: bytes.Clone(secretHash), expires: time.Now().Add(ttl)}
	return nil
}

// Fill records sandboxID on this claim's pending task sandbox.
func (m *Memory) Fill(_ context.Context, taskID, sandboxID string, expires time.Time, secretHash []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[taskID]
	if !ok || !bytes.Equal(r.hash, secretHash) || (r.sandbox != "" && r.sandbox != sandboxID) {
		return false, nil
	}
	r.sandbox = sandboxID
	if !expires.IsZero() {
		r.expires = expires
	}
	return true, nil
}

// Lookup returns the sandbox id taskID holds.
func (m *Memory) Lookup(_ context.Context, taskID string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[taskID]
	if !ok {
		return "", false, nil
	}
	return r.sandbox, true, nil
}

// Drop forgets the row if it still holds sandboxID.
func (m *Memory) Drop(_ context.Context, taskID, sandboxID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rows[taskID]; ok && r.sandbox == sandboxID {
		delete(m.rows, taskID)
	}
	return nil
}

// DropClaim forgets the row while it is pending and this claim's.
func (m *Memory) DropClaim(_ context.Context, taskID string, secretHash []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rows[taskID]; ok && r.sandbox == "" && bytes.Equal(r.hash, secretHash) {
		delete(m.rows, taskID)
	}
	return nil
}

// DropHeld forgets the row only while it holds sandboxID.
func (m *Memory) DropHeld(_ context.Context, taskID, sandboxID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.rows[taskID]; ok && sandboxID != "" && r.sandbox == sandboxID {
		delete(m.rows, taskID)
		return true, nil
	}
	return false, nil
}

// MarkReady marks the row ready while it holds sandboxID.
func (m *Memory) MarkReady(_ context.Context, taskID, sandboxID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[taskID]
	if !ok || sandboxID == "" || r.sandbox != sandboxID {
		return false, nil
	}
	r.ready = true
	return true, nil
}

// State reads the row.
func (m *Memory) State(_ context.Context, taskID string) (runtime.TaskSandboxState, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[taskID]
	if !ok {
		return runtime.TaskSandboxState{}, false, nil
	}
	return runtime.TaskSandboxState{SandboxID: r.sandbox, Ready: r.ready, Stale: r.stale()}, true, nil
}

// DropStale forgets the row when it is stale and returns its sandbox id.
func (m *Memory) DropStale(_ context.Context, taskID string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[taskID]
	if !ok || !r.stale() {
		return "", false, nil
	}
	delete(m.rows, taskID)
	return r.sandbox, true, nil
}

// Len is how many task sandboxes are recorded, pending ones included.
func (m *Memory) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rows)
}

func (r *row) stale() bool { return !r.ready && r.expires.Before(time.Now()) }
