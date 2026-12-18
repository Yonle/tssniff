package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
)

const (
	pipelineWriteDepth   = 2048
	pipelineBarrierDepth = 8
)

type barrierRequest struct {
	TargetSeq uint64
	Done      chan error
}

type WritePipeline struct {
	writes chan WriteEvent

	barriers chan barrierRequest

	observed chan ObservedWrite

	writer  *Writer
	sniffer *Sniffer

	closing  atomic.Bool
	submitMu sync.RWMutex // excludes SubmitWrite from CloseWrites

	wg sync.WaitGroup
}

func NewWritePipeline(
	writer *Writer,
	sniffer *Sniffer,
) *WritePipeline {
	return &WritePipeline{
		writes: make(
			chan WriteEvent,
			pipelineWriteDepth,
		),

		barriers: make(
			chan barrierRequest,
			pipelineBarrierDepth,
		),

		observed: make(
			chan ObservedWrite,
			pipelineWriteDepth,
		),

		writer: writer,

		sniffer: sniffer,
	}
}

func (p *WritePipeline) Start() {
	p.wg.Add(1)

	go p.run()
}

func (p *WritePipeline) Observed() <-chan ObservedWrite {
	return p.observed
}

func (p *WritePipeline) SubmitWrite(ev WriteEvent) error {
	p.submitMu.RLock()
	defer p.submitMu.RUnlock()
	if p.closing.Load() {
		return syscall.EIO
	}

	// Bounded backpressure is preferable to unbounded goroutines retaining
	// arbitrary write buffers. FUSE writes are serialized by DiskNode.
	p.writes <- ev
	return nil
}

func (p *WritePipeline) Sync(ctx context.Context, targetSeq uint64) error {
	p.submitMu.RLock()
	defer p.submitMu.RUnlock()
	if p.closing.Load() {
		return syscall.EIO
	}

	done := make(chan error, 1)
	select {
	case p.barriers <- barrierRequest{TargetSeq: targetSeq, Done: done}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// The buffered Done channel lets the pipeline complete the barrier
		// later without retaining a blocked waiter goroutine.
		return ctx.Err()
	}
}

func (p *WritePipeline) CloseWrites() {
	// Call only after FUSE unmount. Wait for active senders before closing.
	p.submitMu.Lock()
	defer p.submitMu.Unlock()
	if p.closing.Swap(true) {
		return
	}
	close(p.writes)
}

func (p *WritePipeline) Wait() {
	p.wg.Wait()
}

func (p *WritePipeline) run() {
	defer p.wg.Done()
	defer close(p.observed)

	dispatchQ := make([]WriteEvent, 0, pipelineWriteDepth)
	writesCh := (<-chan WriteEvent)(p.writes)
	writesOpen := true
	snifferOutputOpen := true
	snifferInputClosed := false
	var dispatchedSeq uint64
	pendingBarriers := make([]barrierRequest, 0, pipelineBarrierDepth)

	flushBarriers := func() {
		for i := 0; i < len(pendingBarriers); {
			req := pendingBarriers[i]
			if dispatchedSeq < req.TargetSeq {
				i++
				continue
			}
			// The fence is inserted before any later queued writes.
			marker := WriteEvent{Barrier: req.Done}
			dispatchQ = append(dispatchQ, WriteEvent{})
			copy(dispatchQ[1:], dispatchQ[:len(dispatchQ)-1])
			dispatchQ[0] = marker
			copy(pendingBarriers[i:], pendingBarriers[i+1:])
			pendingBarriers = pendingBarriers[:len(pendingBarriers)-1]
		}
	}

	for writesOpen || snifferOutputOpen || len(dispatchQ) != 0 {
		if !writesOpen && len(dispatchQ) == 0 && !snifferInputClosed {
			close(p.sniffer.Input())
			snifferInputClosed = true
		}

		var sendCh chan<- WriteEvent
		var sendEv WriteEvent
		if len(dispatchQ) != 0 && !snifferInputClosed {
			sendCh = p.sniffer.Input()
			sendEv = dispatchQ[0]
		}
		var outputCh <-chan ObservedWrite
		if snifferOutputOpen {
			outputCh = p.sniffer.Output()
		}
		var inputCh <-chan WriteEvent
		if writesOpen && len(dispatchQ) < pipelineWriteDepth {
			inputCh = writesCh
		}

		select {
		case ev, ok := <-inputCh:
			if !ok {
				writesOpen = false
				writesCh = nil
				continue
			}
			dispatchQ = append(dispatchQ, ev)

		case sendCh <- sendEv:
			dispatchQ[0] = WriteEvent{}
			dispatchQ = dispatchQ[1:]
			if sendEv.Barrier == nil {
				dispatchedSeq = sendEv.Seq
				flushBarriers()
			}

		case ev, ok := <-outputCh:
			if !ok {
				snifferOutputOpen = false
				continue
			}
			if ev.Barrier != nil {
				p.writer.SubmitBarrier(ev.Barrier)
				continue
			}
			p.writer.SubmitWrite(ev)
			p.observed <- ev

		case req := <-p.barriers:
			pendingBarriers = append(pendingBarriers, req)
			flushBarriers()
		}
	}

	for _, req := range pendingBarriers {
		req.Done <- errors.New("write pipeline closed before barrier target was dispatched")
	}
	p.writer.CloseInput()
}
