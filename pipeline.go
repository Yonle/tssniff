package main

import (
	"errors"
	"log"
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

	closing atomic.Bool

	/*
		Only used for fallback senders created when writes is full.
	*/
	submitWG sync.WaitGroup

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

func (p *WritePipeline) SubmitWrite(
	ev WriteEvent,
) error {
	if p.closing.Load() {
		return syscall.EIO
	}

	select {
	case p.writes <- ev:
		return nil

	default:
	}

	/*
		The FUSE Write() MUST NOT wait for the pipeline.

		Move the blocking send to another goroutine.
	*/
	p.submitWG.Add(1)

	go func() {
		defer p.submitWG.Done()

		p.writes <- ev
	}()

	return nil
}

func (p *WritePipeline) Sync(
	targetSeq uint64,
) error {
	/*
		Ensure every fallback Write() sender has entered p.writes.
	*/
	p.submitWG.Wait()

	done := make(chan error, 1)

	p.barriers <- barrierRequest{
		TargetSeq: targetSeq,
		Done:      done,
	}

	return <-done
}

func (p *WritePipeline) CloseWrites() {
	/*
		Call only after FUSE has been unmounted.
	*/
	p.closing.Store(true)

	p.submitWG.Wait()

	close(p.writes)
}

func (p *WritePipeline) Wait() {
	p.wg.Wait()
}

func (p *WritePipeline) run() {
	defer p.wg.Done()
	defer close(p.observed)

	pending := make(
		map[uint64]WriteEvent,
	)

	pendingBarriers := make(
		[]barrierRequest,
		0,
		pipelineBarrierDepth,
	)

	var nextSeq uint64 = 1
	var classifiedSeq uint64

	writesOpen := true
	snifferOutputOpen := true
	snifferInputClosed := false

	/*
		Send all consecutive writes to the sniffer.
	*/
	dispatchWrite := func(ev WriteEvent) {
		p.sniffer.Input() <- ev
	}

	acceptWrite := func(ev WriteEvent) {
		if ev.Seq < nextSeq {
			return
		}

		if ev.Seq > nextSeq {
			pending[ev.Seq] = ev
			return
		}

		for {
			dispatchWrite(ev)

			nextSeq++

			next, ok := pending[nextSeq]
			if !ok {
				return
			}

			delete(
				pending,
				nextSeq,
			)

			ev = next
		}
	}

	/*
		Submit barriers once every write up to their target sequence
		has been classified and forwarded to Writer.
	*/
	flushBarriers := func() {
		for i := 0; i < len(pendingBarriers); {
			req := pendingBarriers[i]

			if classifiedSeq < req.TargetSeq {
				i++
				continue
			}

			p.writer.SubmitBarrier(
				req.Done,
			)

			copy(
				pendingBarriers[i:],
				pendingBarriers[i+1:],
			)

			pendingBarriers =
				pendingBarriers[:len(pendingBarriers)-1]
		}
	}

	for writesOpen ||
		snifferOutputOpen {

		/*
			Once FUSE writes are closed, close the sniffer input.
			The sniffer will then drain all dispatched writes and
			close its output.
		*/
		if !writesOpen &&
			!snifferInputClosed {

			close(
				p.sniffer.Input(),
			)

			snifferInputClosed = true
		}

		select {
		case ev, ok := <-p.writes:
			if !ok {
				writesOpen = false
				continue
			}

			acceptWrite(ev)

		case ev, ok := <-p.sniffer.Output():
			if !ok {
				snifferOutputOpen = false
				continue
			}

			p.writer.SubmitWrite(ev)

			p.observed <- ev

			classifiedSeq = ev.Event.Seq

			flushBarriers()

		case req := <-p.barriers:
			pendingBarriers = append(
				pendingBarriers,
				req,
			)

			flushBarriers()
		}
	}

	if !snifferInputClosed {
		close(
			p.sniffer.Input(),
		)
	}

	if len(pending) != 0 {
		log.Printf(
			"write pipeline stopped with %d pending out-of-order writes",
			len(pending),
		)
	}

	/*
		Normally this is empty because Flush/Fsync barriers are
		fulfilled before shutdown. Do not leave callers blocked if
		the pipeline terminates unexpectedly.
	*/
	for _, req := range pendingBarriers {
		req.Done <- errors.New(
			"write pipeline closed before barrier target was classified",
		)

		close(req.Done)
	}

	/*
		All ObservedWrite values have now been emitted.

		The writer may still be physically draining its own queue,
		which is why writer.Wait() remains a separate shutdown step.
	*/
	p.writer.CloseInput()
}
