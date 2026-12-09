package main

// What the kernel reports about a channel's RTP socket. Datagrams the kernel
// discards when the receive buffer is full never reach vf, so they show up in
// no other counter.
type socketDiagnostics struct {
	// As the kernel reports it, after capping the request at its limit.
	receiveBufferBytes int
	overflowDrops      uint64
	// False where the platform cannot count overflow drops.
	overflowDropsKnown bool
}

func (d socketDiagnostics) overflowDropsPointer() *uint64 {
	if !d.overflowDropsKnown {
		return nil
	}
	drops := d.overflowDrops
	return &drops
}
