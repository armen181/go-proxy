// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package vision

// ReadOrWait returns (ent, isLeader): the leader performs the read and signals
// completion; waiters block on the entry then read its result. Returns
// (nil, false) when a read is already in flight for the key.
func (c *RecordCache) ReadOrWait(engineModel, effort, accountID, imageURL, question string) (*inflightEntry, bool) {
	if c == nil {
		return nil, false
	}
	key := keyFor(engineModel, effort, accountID, imageURL, question)
	c.mu.Lock()
	defer c.mu.Unlock()
	if ent, ok := c.inflight[key]; ok {
		return ent, false
	}
	ent := &inflightEntry{done: make(chan struct{})}
	c.inflight[key] = ent
	return ent, true
}

// WaitResult blocks until the in-flight read completes and returns its result.
// The waiter keeps the entry pointer (result is set before done closes), so it
// works even after Finish removes the entry from the map.
func (c *RecordCache) WaitResult(ent *inflightEntry) string {
	if ent == nil {
		return ""
	}
	<-ent.done
	return ent.result
}

// Finish resolves an in-flight read: the leader records the result (or empty
// on failure), signals waiters, and removes the entry.
func (c *RecordCache) Finish(engineModel, effort, accountID, imageURL, question, evidence string) {
	if c == nil {
		return
	}
	key := keyFor(engineModel, effort, accountID, imageURL, question)
	c.mu.Lock()
	ent, ok := c.inflight[key]
	if ok {
		delete(c.inflight, key)
	}
	if ok {
		ent.result = evidence
		close(ent.done)
	}
	c.mu.Unlock()
}

// Stats returns (entries, bytes) for the admin snapshot.
func (c *RecordCache) Stats() (entries, bytes int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.bytes
}
