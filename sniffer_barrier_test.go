package main

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func makeLegacyCaptureRegressionTS(packetCount int) []byte {
	data := make([]byte, packetCount*tsPacketSize)

	for i := 0; i < packetCount; i++ {
		packet := data[i*tsPacketSize : (i+1)*tsPacketSize]
		for j := range packet {
			packet[j] = byte((i*31 + j*7) & 0xff)
		}

		packet[0] = tsSyncByte
		packet[1] = 0x01
		packet[2] = byte(i)
		// Payload only: adaptation_field_control = 01 (valid).
		packet[3] = 0x10 | byte(i&0x0f)
	}

	return data
}

func receiveLegacyCaptureObserved(t *testing.T, ch <-chan ObservedWrite) ObservedWrite {
	t.Helper()

	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("sniffer output closed unexpectedly")
		}
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for sniffer output")
		return ObservedWrite{}
	}
}

func TestSnifferBarrierPreservesOriginalTSProbeState(t *testing.T) {
	hub := NewHub()
	ctx, cancel := context.WithCancel(context.Background())
	client := hub.Register(ctx)
	defer hub.Close()
	defer cancel()
	defer hub.Unregister(client)

	sniffer := NewSniffer(hub)
	sniffer.Start()
	defer func() {
		close(sniffer.in)
		sniffer.Wait()
	}()

	const firstPhysicalOffset = uint64(0x12345000)
	stream := makeLegacyCaptureRegressionTS(tsProbePackets)
	split := 5 * tsPacketSize

	// The first half is below the original ten-packet detection threshold.
	sniffer.Input() <- WriteEvent{
		Seq:    1,
		Offset: firstPhysicalOffset,
		Data:   stream[:split],
	}

	first := receiveLegacyCaptureObserved(t, sniffer.Output())
	if first.Event.Seq != 1 {
		t.Fatalf("first event sequence = %d, want 1", first.Event.Seq)
	}
	if first.MPEGTS {
		t.Fatal("first half unexpectedly classified as MPEG-TS")
	}

	// A filesystem barrier must pass through without resetting the scanner.
	barrier := make(chan error, 1)
	sniffer.Input() <- WriteEvent{Barrier: barrier}

	barrierOut := receiveLegacyCaptureObserved(t, sniffer.Output())
	if barrierOut.Barrier != barrier {
		t.Fatal("filesystem barrier was not forwarded unchanged")
	}

	// The second half completes the ten-packet probe across the barrier.
	sniffer.Input() <- WriteEvent{
		Seq:    2,
		Offset: firstPhysicalOffset + uint64(split),
		Data:   stream[split:],
	}

	second := receiveLegacyCaptureObserved(t, sniffer.Output())
	if second.Event.Seq != 2 {
		t.Fatalf("second event sequence = %d, want 2", second.Event.Seq)
	}
	if !second.MPEGTS {
		t.Fatal("second half was not classified as MPEG-TS after completing the probe")
	}

	// The original scanner emits the complete detected TS run, including the
	// probe bytes from the first write, even though that first write was
	// already reported to the writer as an ordinary write.
	select {
	case captured := <-client.Ch():
		if !bytes.Equal(captured, stream) {
			t.Fatalf("captured TS differs: got %d bytes, want %d", len(captured), len(stream))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for captured MPEG-TS")
	}
}

func TestTSScannerUsesInitialPhysicalOffset(t *testing.T) {
	const start = uint64(0x76543000)
	stream := makeLegacyCaptureRegressionTS(tsProbePackets)

	scanner := NewTSScanner()
	chunks, detected := scanner.Feed(start, stream)
	if !detected {
		t.Fatal("scanner did not detect a valid ten-packet TS stream")
	}
	if len(chunks) != 1 {
		t.Fatalf("chunk count = %d, want 1", len(chunks))
	}
	if chunks[0].Start != start {
		t.Fatalf("chunk start = %#x, want %#x", chunks[0].Start, start)
	}
	if chunks[0].End != start+uint64(len(stream)) {
		t.Fatalf("chunk end = %#x, want %#x", chunks[0].End, start+uint64(len(stream)))
	}
	if !bytes.Equal(chunks[0].Data, stream) {
		t.Fatalf("chunk payload differs: got %d bytes, want %d", len(chunks[0].Data), len(stream))
	}
}

func TestTSScannerStartsNewSegmentAfterPhysicalDiscontinuity(t *testing.T) {
	const firstOffset = uint64(0x100000)
	const unrelatedOffset = uint64(0x800000)
	const secondOffset = uint64(0xA00000)

	firstStream := makeLegacyCaptureRegressionTS(tsProbePackets)
	secondStream := makeLegacyCaptureRegressionTS(tsProbePackets)
	for packet := 0; packet < tsProbePackets; packet++ {
		start := packet*tsPacketSize + 4 // preserve sync and TS header bytes
		for i := start; i < (packet+1)*tsPacketSize; i++ {
			secondStream[i] ^= 0x5a
		}
	}

	scanner := NewTSScanner()
	firstChunks, detected := scanner.Feed(firstOffset, firstStream)
	if !detected || len(firstChunks) != 1 {
		t.Fatalf("first stream detection = %t, chunks = %d; want true, 1", detected, len(firstChunks))
	}

	// A short unrelated write at another physical location must not be
	// appended to the detected stream.
	unrelated := bytes.Repeat([]byte{0xa5}, tsPacketSize)
	chunks, detected := scanner.Feed(unrelatedOffset, unrelated)
	if detected || len(chunks) != 0 {
		t.Fatalf("unrelated write detection = %t, chunks = %d; want false, 0", detected, len(chunks))
	}

	// A later independently located TS segment is probed on its own.
	secondChunks, detected := scanner.Feed(secondOffset, secondStream)
	if !detected || len(secondChunks) != 1 {
		t.Fatalf("second stream detection = %t, chunks = %d; want true, 1", detected, len(secondChunks))
	}
	if secondChunks[0].Start != secondOffset {
		t.Fatalf("second segment start = %#x, want %#x", secondChunks[0].Start, secondOffset)
	}
	if !bytes.Equal(secondChunks[0].Data, secondStream) {
		t.Fatal("second segment contains bytes from another physical region")
	}
}
