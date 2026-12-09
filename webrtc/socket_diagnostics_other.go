//go:build !linux

package main

import "net"

const rtpSocketControlBytes = 0

func prepareRTPSocket(conn *net.UDPConn) socketDiagnostics {
	return socketDiagnostics{}
}

func readRTPDatagram(conn *net.UDPConn, buf, control []byte) (n int, from net.Addr, drops uint64, haveDrops bool, err error) {
	n, from, err = conn.ReadFrom(buf)
	return n, from, 0, false, err
}
