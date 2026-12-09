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
	// queued before the buffer filled carry none. Keep sending and reading until
	// a datagram sent after the drops arrives; nothing here depends on timing.
	buf := make([]byte, 4096)
	control := make([]byte, rtpSocketControlBytes)
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 1000; attempt++ {
		if _, err := sender.Write(datagram); err != nil {
			t.Fatal(err)
		}
		n, _, drops, haveDrops, err := readRTPDatagram(conn, buf, control)
		if err != nil || n != len(datagram) {
			t.Fatalf("read %d bytes: %v", n, err)
		}
		if haveDrops {
			if drops == 0 {
				t.Fatal("expected the kernel to report a nonzero drop count")
			}
			return
		}
	}
	t.Fatal("expected the kernel to report dropped datagrams")
}

func TestRTPSocketReportsTheReceiveBufferItGranted(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Below the default net.core.rmem_max, so the kernel grants it whole.
	const requested = 65536
	if err := conn.SetReadBuffer(requested); err != nil {
		t.Fatal(err)
	}
	if granted := prepareRTPSocket(conn).receiveBufferBytes; granted != requested {
		t.Fatalf("expected the %d-byte buffer the kernel granted, got %d", requested, granted)
	}
}

func TestSocketDropCountSurvivesKernelWraparound(t *testing.T) {
	var diagnostics socketDiagnostics
	if !diagnostics.recordKernelDrops(0xfffffffe) || diagnostics.overflowDrops != 0xfffffffe {
		t.Fatalf("unexpected count: %d", diagnostics.overflowDrops)
	}
	if diagnostics.recordKernelDrops(0xfffffffe) {
		t.Fatal("an unchanged count must not be reported as new drops")
	}
	if !diagnostics.recordKernelDrops(1) || diagnostics.overflowDrops != 0x100000001 {
		t.Fatalf("expected the count to keep rising across the wrap, got %d", diagnostics.overflowDrops)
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
