package main

import (
	"log"
	"os"
	"sync"
)

const writerQueueDepth = 2048

type writerCommandKind uint8

const (
	writerWrite writerCommandKind = iota
	writerBarrier
)

type writerCommand struct {
	kind writerCommandKind

	write   ObservedWrite
	barrier chan error
}

type Writer struct {
	disk *os.File
	shm  *SHMDisk

	in        chan writerCommand
	stickyErr error // owned exclusively by run goroutine

	wg sync.WaitGroup
}

func NewWriter(
	disk *os.File,
	shm *SHMDisk,
) *Writer {
	return &Writer{
		disk: disk,
		shm:  shm,

		in: make(
			chan writerCommand,
			writerQueueDepth,
		),
	}
}

func (w *Writer) Start() {
	w.wg.Add(1)

	go w.run()
}

func (w *Writer) SubmitWrite(
	ev ObservedWrite,
) {
	w.in <- writerCommand{
		kind:  writerWrite,
		write: ev,
	}
}

func (w *Writer) SubmitBarrier(
	done chan error,
) {
	w.in <- writerCommand{
		kind:    writerBarrier,
		barrier: done,
	}
}

func (w *Writer) CloseInput() {
	close(w.in)
}

func (w *Writer) Wait() {
	w.wg.Wait()
}

// Err is safe to call after Wait has returned.
func (w *Writer) Err() error {
	return w.stickyErr
}

func (w *Writer) run() {
	defer w.wg.Done()

	for cmd := range w.in {
		w.processCommand(cmd)
	}
}

func (w *Writer) processCommand(cmd writerCommand) {
	switch cmd.kind {
	case writerWrite:
		w.processWrite(cmd.write)
	case writerBarrier:
		syncErr := w.disk.Sync()
		barrierErr := w.stickyErr
		if syncErr != nil {
			if barrierErr != nil {
				log.Printf("backing Sync also failed after an earlier write error: %v", syncErr)
			} else {
				barrierErr = syncErr
			}
		}
		cmd.barrier <- barrierErr
		close(cmd.barrier)
	}
}

func (w *Writer) processWrite(ev ObservedWrite) {
	write := ev.Event
	if ev.MPEGTS {
		// Intentional capture-only discard. Do not turn this into a host I/O
		// error: tssniff captures the stream and deliberately does not store it.
		return
	}
	if err := w.shm.PersistWrite(w.disk, write.Data, int64(write.Offset), write.Staged); err != nil {
		if w.stickyErr == nil {
			w.stickyErr = err
		}
		log.Printf("physical write failed seq=%d off=%d len=%d: %v", write.Seq, write.Offset, len(write.Data), err)
	}
}
