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
		if write.TouchesMFT {
			newRanges := r.ntfs.ObserveMFTWrite(
				write.Offset,
				write.Offset+
					uint64(len(write.Data)),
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

	/*
		Keep only entries which still need to be retained in SHM.
	*/
	remaining := r.pending.items[:0]

	for _, pending := range r.pending.items {
		if !r.isFullyCovered(
			pending.Start,
			pending.End,
			dataRanges,
		) {
			remaining = append(
				remaining,
				pending,
			)

			continue
		}

		if err := r.shm.ReleaseIfCurrent(
			[]ShmExtent{
				pending.Staged,
			},
		); err != nil {
			log.Printf(
				"SHM release TS seq=%d phys=[%d,%d): %v",
				pending.Seq,
				pending.Start,
				pending.End,
				err,
			)

			remaining = append(
				remaining,
				pending,
			)

			continue
		}

		if verbLog {
			log.Printf(
				"released MPEG-TS SHM seq=%d phys=[%d,%d)",
				pending.Seq,
				pending.Start,
				pending.End,
			)
		}
	}

	r.pending.items = remaining
}

func (r *Reconciler) isFullyCovered(
	start,
	end uint64,
	ranges []ByteRange,
) bool {
	if end <= start {
		return false
	}

	for _, dataRange := range ranges {
		if dataRange.Start <= start &&
			dataRange.End >= end {
			return true
		}

		if dataRange.Start > start {
			break
		}
	}

	return false
}
