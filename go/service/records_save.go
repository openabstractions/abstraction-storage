package service

import (
	"bytes"
	"errors"
	"sync"

	cas "github.com/openabstractions/abstraction-cas/go"
	casapi "github.com/openabstractions/abstraction-cas/go/api"
)

// recordSaver writes the writer records file. Saves that arrive while a
// write runs become one write of the newest state. Each save answers only
// after a write that contains its state is on disk, or with the error of the
// write that should have contained it. The record store replaces the file
// whole, so a crash between two writes leaves the older file readable.
type recordSaver struct {
	mu   sync.Mutex
	cond *sync.Cond
	// base is the file's content after the last successful write.
	base casapi.Value
	// next is the newest state not yet written, and nextSeq its number.
	next    []byte
	nextSeq uint64
	// writing is the state a running write puts on disk; nil while none runs.
	writing []byte
	// done is the newest state on disk; failedUpto and failed answer the
	// saves whose state a failed write held.
	done       uint64
	failedUpto uint64
	failed     error
	// moved is set once another owner replaced the file.
	moved bool
}

func newRecordSaver(base casapi.Value) *recordSaver {
	s := &recordSaver{base: base}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// offer queues data as the newest state and returns its number.
func (s *recordSaver) offer(data []byte) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.moved {
		return 0, errRecordsChanged
	}
	s.nextSeq++
	s.next = data
	s.cond.Broadcast()
	return s.nextSeq, nil
}

var errRecordsChanged = errors.New("storage: writer records changed")

// wait returns once state seq is on disk, or with the error of the write
// that held it. A caller that finds no write running writes the newest
// state itself.
func (s *recordSaver) wait(store casapi.Store, path string, seq uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		switch {
		case s.done >= seq:
			return nil
		case s.failedUpto >= seq:
			return s.failed
		case s.writing != nil:
			s.cond.Wait()
			continue
		}
		data, upto, base := s.next, s.nextSeq, s.base
		// A state equal to the file on disk needs no write.
		if base.Data != nil && bytes.Equal(data, base.Data) {
			s.done = upto
			s.cond.Broadcast()
			continue
		}
		s.writing = data
		s.mu.Unlock()
		err := store.Write(path, base, data)
		s.mu.Lock()
		s.writing = nil
		if err != nil {
			if errors.Is(err, cas.ErrMoved) {
				s.moved = true
			}
			s.failedUpto, s.failed = upto, err
		} else {
			s.base, s.done = casapi.Value{Data: data}, upto
		}
		s.cond.Broadcast()
	}
}

// current reports whether data is the file this saver last wrote or is
// writing now.
func (s *recordSaver) current(data []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.moved {
		return false
	}
	if s.writing != nil && bytes.Equal(data, s.writing) {
		return true
	}
	return (data == nil) == (s.base.Data == nil) && bytes.Equal(data, s.base.Data)
}

// awaitOffers returns once n more states than base were offered, and
// offered is that count; tests wait on them.
func (s *recordSaver) awaitOffers(base, n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.nextSeq < base+n {
		s.cond.Wait()
	}
}

func (s *recordSaver) offered() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextSeq
}
