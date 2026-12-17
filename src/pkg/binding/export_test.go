package binding

// TrackedSourceCount returns the number of sources whose access time is
// currently tracked. It is test-only.
func (m *Manager) TrackedSourceCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sourceAccessTimes)
}
