package store

import (
	"log"
	"runtime/debug"
	"sync"
)

// bodyQueueMax bounds the request bodies that wait to be stored, in bytes.
// More than that means the disk cannot keep up; further bodies are not kept.
var bodyQueueMax = 64 << 20

// bodyQueue stores captured request bodies behind the requests. Searching a
// large body for secrets, compressing and writing it takes a second and more,
// and the request must not wait for that.
type bodyQueue struct {
	mu      sync.Mutex
	changed *sync.Cond // on mu: a body was stored
	jobs    []bodyJob
	bytes   int
	running bool
	queued  int64 // bodies ever queued, and
	done    int64 // how many of them are stored or dropped
}

type bodyJob struct {
	rec     BodyRecord
	prepare func(*BodyRecord)
}

func newBodyQueue() *bodyQueue {
	q := &bodyQueue{}
	q.changed = sync.NewCond(&q.mu)
	return q
}

// QueueBody stores a captured request body in the background, after prepare
// (may be nil) has worked on it. The caller must not change rec.RequestJSON any
// more. It returns false when the body is not kept, because too much waits.
// Everything that reads bodies waits for those queued before.
func (s *Store) QueueBody(rec BodyRecord, prepare func(*BodyRecord)) bool {
	if s.Bodies == nil {
		return false
	}
	q := s.bodyQ
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.bytes+len(rec.RequestJSON) > bodyQueueMax {
		log.Printf("store: request body not kept (%d bytes): %d are still being stored", len(rec.RequestJSON), len(q.jobs))
		return false
	}
	q.jobs = append(q.jobs, bodyJob{rec, prepare})
	q.bytes += len(rec.RequestJSON)
	q.queued++
	if !q.running {
		q.running = true
		go s.storeBodies()
	}
	return true
}

// storeBodies works through the queue and ends when it is empty.
func (s *Store) storeBodies() {
	q := s.bodyQ
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.jobs) > 0 {
		job := q.jobs[0]
		q.jobs[0] = bodyJob{}
		q.jobs = q.jobs[1:]
		size := len(job.rec.RequestJSON)
		q.mu.Unlock()
		s.storeBody(job)
		q.mu.Lock()
		q.bytes -= size
		q.done++
		q.changed.Broadcast()
	}
	q.jobs, q.running = nil, false
}

func (s *Store) storeBody(job bodyJob) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("store: request body not kept: panic: %v\n%s", p, debug.Stack())
		}
	}()
	if job.prepare != nil {
		job.prepare(&job.rec)
	}
	if err := s.AppendBody(job.rec); err != nil {
		log.Printf("store: capture request body: %v", err)
	}
}

// wait returns when every body queued so far is stored.
func (q *bodyQueue) wait() {
	q.mu.Lock()
	defer q.mu.Unlock()
	for upTo := q.queued; q.done < upTo; {
		q.changed.Wait()
	}
}

// drop forgets the bodies that wait, and returns when none is being stored.
func (q *bodyQueue) drop() {
	q.mu.Lock()
	for _, j := range q.jobs {
		q.bytes -= len(j.rec.RequestJSON)
	}
	q.done += int64(len(q.jobs))
	q.jobs = nil
	q.changed.Broadcast()
	q.mu.Unlock()
	q.wait()
}

// RecentBodies returns the newest n captured bodies (0 = all), newest first.
func (s *Store) RecentBodies(n int) ([]map[string]any, error) {
	s.bodyQ.wait()
	return s.Bodies.RecentRaw(n)
}
