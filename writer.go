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

	in chan writerCommand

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

func (w *Writer) run() {
	defer w.wg.Done()

	for cmd := range w.in {
		w.processCommand(cmd)
	}
}

func (w *Writer) processCommand(
	cmd writerCommand,
) {
	switch cmd.kind {
	case writerWrite:
		w.processWrite(
			cmd.write,
		)

	case writerBarrier:
		err := w.disk.Sync()

		cmd.barrier <- err
		close(cmd.barrier)
	}
}

func (w *Writer) processWrite(
	ev ObservedWrite,
) {
	write := ev.Event

	if ev.MPEGTS {
		/*
			MPEG-TS is intentionally NOT materialized in the
			sparse backing image.

			The SHM generation remains alive until the reconciler
			knows that this write belongs to an NTFS file extent.
		*/
		return
	}

	n, err := w.disk.WriteAt(
		write.Data,
		int64(write.Offset),
	)
	if err != nil {
		log.Printf(
			"physical write failed seq=%d off=%d len=%d: %v",
			write.Seq,
			write.Offset,
			len(write.Data),
			err,
		)

		return
	}

	if n != len(write.Data) {
		log.Printf(
			"short physical write seq=%d off=%d n=%d want=%d",
			write.Seq,
			write.Offset,
			n,
			len(write.Data),
		)

		return
	}

	if err := w.shm.ReleaseIfCurrent(
		[]ShmExtent{
			write.Staged,
		},
	); err != nil {
		log.Printf(
			"SHM release seq=%d: %v",
			write.Seq,
			err,
		)
	}
}
