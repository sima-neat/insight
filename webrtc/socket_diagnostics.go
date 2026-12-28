package main

// What the kernel reports about a channel's RTP socket. Datagrams the kernel
// discards when the receive buffer is full never reach vf, so they show up in
// no other counter.
type socketDiagnostics struct {
	// What the kernel granted, after capping the request at its limit.
	receiveBufferBytes int
	overflowDrops      uint64
	// False where the platform cannot count overflow drops.
	overflowDropsKnown bool
	// The kernel's own count, a 32-bit value that wraps.
	lastKernelDrops uint32
}

// recordKernelDrops folds the kernel's cumulative 32-bit drop count into
// overflowDrops, across wraparound. Reports whether the count moved.
func (d *socketDiagnostics) recordKernelDrops(count uint32) bool {
	delta := count - d.lastKernelDrops
	if delta == 0 {
		return false
	}
	d.lastKernelDrops = count
	d.overflowDrops += uint64(delta)
	return true
}

func (d socketDiagnostics) overflowDropsPointer() *uint64 {
	if !d.overflowDropsKnown {
		return nil
	}
	drops := d.overflowDrops
	return &drops
}
