package admission

import (
	"sync"
	"time"
)

// Buffer holds a resizable reservation. Resize is atomic with the existing
// input and prior attempts. Close can run on the transport goroutine.
type Buffer struct {
	ticket *Ticket
	bytes  int64
	once   sync.Once
	closed bool
}

func (t *Ticket) NewBuffer(n int64) (*Buffer, error) {
	b := &Buffer{ticket: t}
	if err := b.Resize(n); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Buffer) Resize(n int64) error {
	if n < 0 {
		return ErrTooLarge
	}
	t := b.ticket
	if t == nil || t.s == nil {
		return nil
	}
	s := t.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.closed || b.closed {
		return ErrCapacity
	}
	if b.bytes == n {
		return nil
	}
	u := t.state()
	u.copies += n - b.bytes
	if u.copies < 0 {
		return ErrTooLarge
	}
	u.size = n
	if err := t.change(u); err != nil {
		return err
	}
	b.bytes = n
	s.dispatch(time.Now())
	return nil
}
func (b *Buffer) Close() {
	if b == nil {
		return
	}
	b.once.Do(func() {
		t := b.ticket
		if t == nil || t.s == nil {
			return
		}
		s := t.s
		s.mu.Lock()
		defer s.mu.Unlock()
		b.closed = true
		u := t.state()
		u.copies -= b.bytes
		_ = t.change(u)
		b.bytes = 0
		s.dispatch(time.Now())
	})
}
