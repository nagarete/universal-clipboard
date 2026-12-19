package iphone

import (
	"encoding/binary"
	"sync"
	"time"
)

const (
	appleCompany       = 0x004c
	handoffType        = 0x0c
	clipboardAvailable = 0x08

	unhelpfulDelay    = 5 * time.Second
	maxUnhelpfulDelay = 2 * time.Minute
	forgetSource      = 30 * time.Minute
)

type handoff struct {
	clipboard bool
	counter   uint16
}

func parseHandoff(data []byte) (handoff, bool) {
	for len(data) >= 2 {
		kind, size := data[0], int(data[1])
		if len(data) < 2+size {
			return handoff{}, false
		}
		if value := data[2 : 2+size]; kind == handoffType && size >= 3 {
			return handoff{value[0]&clipboardAvailable != 0, binary.LittleEndian.Uint16(value[1:])}, true
		}
		data = data[2+size:]
	}
	return handoff{}, false
}

type signalFilter struct {
	ring func()

	mu      sync.Mutex
	sources map[string]*signalSource
	visited string
}

type signalSource struct {
	handoff
	heard     time.Time
	trusted   bool
	misses    int
	scheduled bool
}

func newSignalFilter(ring func()) *signalFilter {
	return &signalFilter{ring: ring, sources: map[string]*signalSource{}}
}

func (f *signalFilter) hear(address string, data []byte) {
	signal, ok := parseHandoff(data)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for known, source := range f.sources {
		if time.Since(source.heard) > forgetSource {
			delete(f.sources, known)
		}
	}
	source := f.sources[address]
	if source == nil {
		source = &signalSource{}
		f.sources[address] = source
	}
	repeated := !source.heard.IsZero() && source.handoff == signal
	source.handoff, source.heard = signal, time.Now()
	if !signal.clipboard {
		source.misses = 0
		return
	}
	if repeated || source.scheduled {
		return
	}
	source.scheduled = true
	time.AfterFunc(source.delay(), func() {
		f.mu.Lock()
		source.scheduled, f.visited = false, address
		f.mu.Unlock()
		f.ring()
	})
}

func (s *signalSource) delay() time.Duration {
	if s.trusted || s.misses == 0 {
		return 0
	}
	return min(unhelpfulDelay<<min(s.misses-1, 10), maxUnhelpfulDelay)
}

func (f *signalFilter) result(foundCopy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	source := f.sources[f.visited]
	if source == nil {
		return
	}
	if foundCopy {
		source.trusted = true
	} else {
		source.misses++
	}
}
