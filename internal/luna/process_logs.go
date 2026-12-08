package luna

import (
	"sync"
	"time"
)

const (
	maxCompletedProcesses = 64
	maxCompletedLogBytes  = 32 << 20
	processHistoryTTL     = 15 * time.Minute
)

type completedProcess struct {
	id       string
	finished time.Time
	retained int
}

// Completion order is also eviction order. Use the allocated log capacity as
// the memory budget, and a single timer so idle, disconnected agents expire logs.
func (r *Runtime) pruneHistoryLocked(now time.Time) {
	for len(r.completed) > 0 {
		oldest := r.completed[0]
		if len(r.completed) <= maxCompletedProcesses && r.historyBytes <= maxCompletedLogBytes && now.Before(oldest.finished.Add(processHistoryTTL)) {
			break
		}
		delete(r.processes, oldest.id)
		r.historyBytes -= oldest.retained
		r.completed[0] = completedProcess{}
		r.completed = r.completed[1:]
	}
	if len(r.completed) == 0 {
		if r.historyTimer != nil {
			r.historyTimer.Stop()
		}
		return
	}
	delay := r.completed[0].finished.Add(processHistoryTTL).Sub(now)
	if r.historyTimer != nil {
		r.historyTimer.Reset(delay)
		return
	}
	r.historyTimer = time.AfterFunc(delay, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !r.closed {
			r.pruneHistoryLocked(time.Now())
		}
	})
}

// end counts all bytes ever written. A byte's absolute cursor determines its
// physical slot, including after wraparound. Short logs allocate on demand.
type ringBuffer struct {
	mu   sync.Mutex
	data []byte
	end  uint64
}

func (b *ringBuffer) Write(input []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(input)
	b.end += uint64(n)
	length := int(min(b.end, uint64(MaxLogBytes)))
	if length > cap(b.data) {
		grown := make([]byte, length, min(MaxLogBytes, max(length, cap(b.data)*2)))
		copy(grown, b.data)
		b.data = grown
	} else {
		b.data = b.data[:length]
	}
	if n > MaxLogBytes {
		input = input[n-MaxLogBytes:]
	}
	position := int((b.end - uint64(len(input))) % MaxLogBytes)
	first := copy(b.data[position:], input)
	copy(b.data, input[first:])
	return n, nil
}

func (b *ringBuffer) read(cursor uint64, limit int) (data []byte, next, first uint64, more bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	first = b.end - uint64(len(b.data))
	cursor = min(max(cursor, first), b.end)
	length := int(min(uint64(limit), b.end-cursor))
	data = make([]byte, length)
	position := int(cursor % MaxLogBytes)
	count := copy(data, b.data[position:])
	copy(data[count:], b.data)
	next = cursor + uint64(length)
	return data, next, first, next < b.end
}
