//go:build linux

package main

import (
	"net"
	"testing"
	"time"
)

func TestRTPSocketReportsDatagramsTheKernelDropped(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The kernel raises this to its minimum, a few kilobytes.
	if err := conn.SetReadBuffer(1); err != nil {
		t.Fatal(err)
	}
	diagnostics := prepareRTPSocket(conn)
	if !diagnostics.overflowDropsKnown || diagnostics.receiveBufferBytes <= 0 {
		t.Fatalf("expected socket diagnostics on Linux: %#v", diagnostics)
	}

	sender, err := net.DialUDP("udp", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	datagram := make([]byte, 1400)
	for i := 0; i < 200; i++ {
		if _, err := sender.Write(datagram); err != nil {
			t.Fatal(err)
		}
	}

	// The kernel stamps the count on a datagram as it queues it, so the ones
	// queued before the buffer filled carry none: drain them, then read one
	// sent after the drops.
	buf := make([]byte, 4096)
	control := make([]byte, rtpSocketControlBytes)
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	for {
		if _, _, _, _, err := readRTPDatagram(conn, buf, control); err != nil {
			break
		}
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Write(datagram); err != nil {
		t.Fatal(err)
	}
	n, _, drops, haveDrops, err := readRTPDatagram(conn, buf, control)
	if err != nil || n != len(datagram) {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	if !haveDrops || drops == 0 {
		t.Fatalf("expected the kernel to report dropped datagrams, got %d (reported: %v)", drops, haveDrops)
	}
}

func TestIngestStatsReportSocketDiagnostics(t *testing.T) {
	stats := NewIngestStats(0, 9000, 9100)
	stats.RecordSocketDiagnostics(socketDiagnostics{receiveBufferBytes: 425984, overflowDrops: 7, overflowDropsKnown: true})
	diagnostics := stats.Snapshot(true, false, stats.lastPacketAt).Diagnostics
	if diagnostics.SocketReceiveBufferBytes != 425984 || diagnostics.SocketOverflowDrops == nil ||
		*diagnostics.SocketOverflowDrops != 7 {
		t.Fatalf("unexpected socket diagnostics: %#v", diagnostics)
	}
}
