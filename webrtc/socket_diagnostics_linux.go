//go:build linux

package main

import (
	"encoding/binary"
	"net"
	"syscall"
)

// Enough room for the SO_RXQ_OVFL control message.
const rtpSocketControlBytes = 64

// prepareRTPSocket asks the kernel to attach its overflow drop count to the
// datagrams it delivers, and reads back the receive buffer it granted.
func prepareRTPSocket(conn *net.UDPConn) socketDiagnostics {
	var diagnostics socketDiagnostics
	raw, err := conn.SyscallConn()
	if err != nil {
		return diagnostics
	}
	_ = raw.Control(func(fd uintptr) {
		// Linux reports twice the buffer it granted, the extra half covering
		// its bookkeeping; halve it to compare with net.core.rmem_max.
		if size, err := syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF); err == nil {
			diagnostics.receiveBufferBytes = size / 2
		}
		diagnostics.overflowDropsKnown =
			syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RXQ_OVFL, 1) == nil
	})
	return diagnostics
}

// readRTPDatagram reads one datagram. drops is the socket's cumulative drop
// count (32 bits, wrapping) when the kernel attached one; the kernel attaches
// it only once a drop has happened.
func readRTPDatagram(conn *net.UDPConn, buf, control []byte) (n int, from net.Addr, drops uint32, haveDrops bool, err error) {
	n, controlBytes, _, addr, err := conn.ReadMsgUDP(buf, control)
	if err != nil {
		return 0, nil, 0, false, err
	}
	drops, haveDrops = socketOverflowDrops(control[:controlBytes])
	return n, addr, drops, haveDrops, nil
}

func socketOverflowDrops(control []byte) (uint32, bool) {
	messages, err := syscall.ParseSocketControlMessage(control)
	if err != nil {
		return 0, false
	}
	for _, message := range messages {
		if message.Header.Level == syscall.SOL_SOCKET && message.Header.Type == syscall.SO_RXQ_OVFL &&
			len(message.Data) >= 4 {
			return binary.NativeEndian.Uint32(message.Data), true
		}
	}
	return 0, false
}
