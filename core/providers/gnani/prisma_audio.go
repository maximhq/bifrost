package gnani

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"golang.org/x/sync/semaphore"
)

// Prisma consumes 512 mono int16 samples per frame, at the speed they would
// be captured. Keep the wait off the realtime relay so transcripts can arrive
// while a large client append is still playing.
const prismaFrameBytes = 1024
const maxPrismaQueuedBytes = 1 << 20

type prismaWrite struct {
	kind int
	data []byte
}

type prismaAudioWriter struct {
	schemas.RealtimeUpstream
	ctx       context.Context
	cancel    context.CancelFunc
	queue     chan prismaWrite
	capacity  *semaphore.Weighted
	writeMu   sync.Mutex
	done      chan struct{}
	closeOnce sync.Once
}

func newPrismaAudioWriter(ctx context.Context, socket schemas.RealtimeUpstream, rate int) *prismaAudioWriter {
	ctx, cancel := context.WithCancel(ctx)
	w := &prismaAudioWriter{RealtimeUpstream: socket, ctx: ctx, cancel: cancel, queue: make(chan prismaWrite, 128), capacity: semaphore.NewWeighted(maxPrismaQueuedBytes), done: make(chan struct{})}
	go w.run(time.Second * (prismaFrameBytes / 2) / time.Duration(rate))
	return w
}

func (w *prismaAudioWriter) WriteMessage(kind int, data []byte) error {
	// Keep one append and any following commit in order across a capacity wait.
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if kind != 2 && len(data) > maxPrismaQueuedBytes {
		return errors.New("control message exceeds the Prisma queue limit")
	}
	for {
		n := min(len(data), maxPrismaQueuedBytes)
		if err := w.capacity.Acquire(w.ctx, int64(n)); err != nil {
			return err
		}
		select {
		case w.queue <- prismaWrite{kind, bytes.Clone(data[:n])}:
		case <-w.ctx.Done():
			w.capacity.Release(int64(n))
			return w.ctx.Err()
		}
		data = data[n:]
		if len(data) == 0 {
			return nil
		}
	}
}

func (w *prismaAudioWriter) stop() {
	w.cancel()
	w.closeOnce.Do(func() { _ = w.RealtimeUpstream.Close() })
}

func (w *prismaAudioWriter) Close() error {
	w.stop()
	<-w.done
	return nil
}

func (w *prismaAudioWriter) run(interval time.Duration) {
	defer close(w.done)
	defer w.stop()
	var frame [prismaFrameBytes]byte
	var used int
	var next time.Time
	timer := time.NewTimer(interval)
	defer timer.Stop()
	send := func() error {
		if wait := time.Until(next); wait > 0 {
			timer.Reset(wait)
			select {
			case <-w.ctx.Done():
				return w.ctx.Err()
			case <-timer.C:
			}
		}
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if err := w.RealtimeUpstream.WriteMessage(2, frame[:]); err != nil {
			return err
		}
		next = time.Now().Add(interval)
		used = 0
		return nil
	}
	for {
		select {
		case <-w.ctx.Done():
			return
		case msg := <-w.queue:
			if msg.kind == 2 {
				data := msg.data
				for len(data) > 0 {
					n := copy(frame[used:], data)
					used += n
					data = data[n:]
					if used == len(frame) && send() != nil {
						return
					}
				}
			} else {
				// A commit seals the final short frame with silence before the boundary.
				if bytes.Equal(msg.data, prismaCommit) && used > 0 {
					clear(frame[used:])
					if send() != nil {
						return
					}
				}
				if w.RealtimeUpstream.WriteMessage(msg.kind, msg.data) != nil {
					return
				}
			}
			w.capacity.Release(int64(len(msg.data)))
		}
	}
}
