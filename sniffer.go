package main

import (
	"log"
	"sync"
)

const snifferQueueDepth = 1024

type Sniffer struct {
	in chan WriteEvent

	out chan ObservedWrite

	hub *Hub

	scanner *TSScanner
	wg      sync.WaitGroup
}

func NewSniffer(hub *Hub) *Sniffer {
	return &Sniffer{
		in:      make(chan WriteEvent, snifferQueueDepth),
		out:     make(chan ObservedWrite, snifferQueueDepth),
		hub:     hub,
		scanner: NewTSScanner(),
	}
}

func (s *Sniffer) Start() {
	s.wg.Add(1)
	go s.run()
}

func (s *Sniffer) Input() chan<- WriteEvent {
	return s.in
}

func (s *Sniffer) Output() <-chan ObservedWrite {
	return s.out
}

func (s *Sniffer) Wait() {
	s.wg.Wait()
}

func (s *Sniffer) run() {
	defer s.wg.Done()
	defer close(s.out)

	for ev := range s.in {
		/*
			The barrier is an ordering marker introduced by the newer
			pipeline. It must pass through unchanged: a filesystem Flush/Fsync
			is not an MPEG-TS boundary and must not modify scanner state.
		*/
		if ev.Barrier != nil {
			s.out <- ObservedWrite{Barrier: ev.Barrier}
			continue
		}

		chunks, isMPEGTS := s.scanner.Feed(
			ev.Offset,
			ev.Data,
		)

		for _, chunk := range chunks {
			s.hub.Broadcast(
				chunk.Data,
			)

			if verbLog {
				log.Printf(
					"MPEG-TS capture seq=%d phys=[%d,%d)",
					ev.Seq,
					chunk.Start,
					chunk.End,
				)
			}
		}

		s.out <- ObservedWrite{
			Event:  ev,
			MPEGTS: isMPEGTS,
		}
	}
}
