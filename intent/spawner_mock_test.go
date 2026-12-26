package intent

import (
	"context"
	"sync"
	"time"

	"github.com/rnixai/rnix/internal/types"
)

type mockIntentSpawnRecord struct {
	nodeID string
	intent string
}

type mockIntentSpawner struct {
	mu       sync.Mutex
	spawned  []mockIntentSpawnRecord
	pidAlloc uint64
	results  map[types.PID]mockIntentExecResult
	spawnErr error
}

type mockIntentExecResult struct {
	code   int
	reason string
	err    error
	delay  time.Duration
}

func newMockIntentSpawner() *mockIntentSpawner {
	return &mockIntentSpawner{
		results: make(map[types.PID]mockIntentExecResult),
	}
}

func (m *mockIntentSpawner) SpawnIntent(ctx context.Context, node *IntentNode) (types.PID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.spawnErr != nil {
		return 0, m.spawnErr
	}
	m.pidAlloc++
	pid := types.PID(m.pidAlloc)
	m.spawned = append(m.spawned, mockIntentSpawnRecord{nodeID: node.ID, intent: node.Intent})
	return pid, nil
}

func (m *mockIntentSpawner) Wait(pid types.PID) (ExitStatus, error) {
	m.mu.Lock()
	result, ok := m.results[pid]
	m.mu.Unlock()

	if ok && result.delay > 0 {
		time.Sleep(result.delay)
	}
	if ok && result.err != nil {
		return ExitStatus{Code: result.code, Reason: result.reason}, result.err
	}
	if ok {
		return ExitStatus{Code: result.code, Reason: result.reason}, nil
	}
	return ExitStatus{Code: 0, Reason: "ok"}, nil
}

func (m *mockIntentSpawner) Kill(pid types.PID) error {
	return nil
}

func (m *mockIntentSpawner) getSpawnOrder() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	order := make([]string, len(m.spawned))
	for i, rec := range m.spawned {
		order[i] = rec.nodeID
	}
	return order
}
