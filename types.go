package main

type ByteRange struct {
	Start uint64
	End   uint64
}

type WriteEvent struct {
	Barrier chan error // non-nil for an ordered sniffer barrier
	Seq     uint64

	Offset uint64
	Data   []byte

	/*
		Exact SHM generation representing this write.
	*/
	Staged ShmExtent

	/*
		Snapshot taken by FUSE Write().

		This tells the reconciler whether this write touched
		the currently-known physical MFT mapping.
	*/
	TouchesMFT bool
}

type ObservedWrite struct {
	Event   WriteEvent
	MPEGTS  bool
	Barrier chan error
}

type PendingTSWrite struct {
	Seq uint64

	Start uint64
	End   uint64

	Staged ShmExtent
}
