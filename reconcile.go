package main

import (
	"log"
	"sync"
)

type PendingTSJournal struct {
	items []PendingTSWrite
}

type Reconciler struct {
	in <-chan ObservedWrite

	ntfs *NTFS
	shm  *SHMDisk

	pending PendingTSJournal

	wg sync.WaitGroup
}

func NewReconciler(
	in <-chan ObservedWrite,
	ntfs *NTFS,
	shm *SHMDisk,
) *Reconciler {
	return &Reconciler{
		in: in,

		ntfs: ntfs,

		shm: shm,

		pending: PendingTSJournal{
			items: make(
				[]PendingTSWrite,
				0,
				65536,
			),
		},
	}
}

func (r *Reconciler) Start() {
	r.wg.Add(1)

	go r.run()
}

func (r *Reconciler) Wait() {
	r.wg.Wait()
}

func (r *Reconciler) run() {
	defer r.wg.Done()

	for ev := range r.in {
		write := ev.Event

		/*
			An MFT write is a reconciliation point.

			NTFS reads through SHM, so ObserveMFTWrite() sees the
			acknowledged MFT bytes even when the physical writer has
			not persisted them yet.
		*/
		writeEnd := write.Offset + uint64(len(write.Data))
		if write.TouchesMFT || r.ntfs.TouchesMFT(write.Offset, writeEnd) {
			newRanges := r.ntfs.ObserveMFTWrite(
				write.Offset,
				writeEnd,
			)

			if verbLog {
				for _, dataRange := range newRanges {
					log.Printf(
						"NTFS new data range phys=[%d,%d)",
						dataRange.Start,
						dataRange.End,
					)
				}
			}
		}

		/*
			MPEG-TS is never persisted by Writer.

			Keep the exact SHM generation alive until NTFS confirms
			that the physical write belongs to a normal file DATA
			extent.
		*/
		if ev.MPEGTS {
			r.pending.items = append(
				r.pending.items,
				PendingTSWrite{
					Seq: write.Seq,

					Start: write.Offset,

					End: write.Offset +
						uint64(len(write.Data)),

					Staged: write.Staged,
				},
			)

			if verbLog {
				log.Printf(
					"pending MPEG-TS seq=%d phys=[%d,%d)",
					write.Seq,
					write.Offset,
					write.Offset+
						uint64(len(write.Data)),
				)
			}
		}

		r.reconcilePending()
	}
}

func (r *Reconciler) reconcilePending() {
	if len(r.pending.items) == 0 {
		return
	}
	dataRanges := r.ntfs.DataRanges()
	if len(dataRanges) == 0 {
		return
	}

	remaining := make([]PendingTSWrite, 0, len(r.pending.items))
	for _, pending := range r.pending.items {
		cursor := pending.Start
		for _, dataRange := range dataRanges {
			if dataRange.End <= cursor {
				continue
			}
			if dataRange.Start >= pending.End {
				break
			}
			if dataRange.Start > cursor {
				gapEnd := minU64(dataRange.Start, pending.End)
				if gapEnd > cursor {
					remaining = append(remaining, pendingPart(pending, cursor, gapEnd))
					cursor = gapEnd
				}
			}
			if cursor >= pending.End {
				break
			}
			a := maxU64(cursor, dataRange.Start)
			b := minU64(pending.End, dataRange.End)
			if b <= a {
				continue
			}
			part := pendingPart(pending, a, b)
			if err := r.shm.ReleaseIfCurrent([]ShmExtent{part.Staged}); err != nil {
				log.Printf("SHM release TS seq=%d phys=[%d,%d): %v", part.Seq, part.Start, part.End, err)
				remaining = append(remaining, part)
			}
			cursor = b
			if cursor >= pending.End {
				break
			}
		}
		if cursor < pending.End {
			remaining = append(remaining, pendingPart(pending, cursor, pending.End))
		}
	}
	r.pending.items = remaining
}

func pendingPart(p PendingTSWrite, start, end uint64) PendingTSWrite {
	p.Start = start
	p.End = end
	p.Staged.Start = start
	p.Staged.End = end
	return p
}
