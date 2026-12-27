package route

import (
	"context"
	"net"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/sagernet/sing-box/common/iponly"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type stubPacketReadWaiter struct{}

func (w *stubPacketReadWaiter) InitializeReadWaiter(options N.ReadWaitOptions) bool {
	return false
}

func (w *stubPacketReadWaiter) WaitReadPacket() (*buf.Buffer, M.Socksaddr, error) {
	return nil, M.Socksaddr{}, net.ErrClosed
}

type stubWaitCreatorPacketConn struct {
	*bufio.ExtendedUDPConn
	waiter *stubPacketReadWaiter
}

func (c *stubWaitCreatorPacketConn) CreateReadWaiter() (N.PacketReadWaiter, bool) {
	return c.waiter, true
}

func (c *stubWaitCreatorPacketConn) Upstream() any {
	return c.ExtendedUDPConn
}

func (c *stubWaitCreatorPacketConn) ReaderReplaceable() bool {
	return true
}

func (c *stubWaitCreatorPacketConn) WriterReplaceable() bool {
	return true
}

func TestTrackPacketConnPreservesUnwrapAndWaiters(t *testing.T) {
	manager := NewConnectionManager(context.Background(), logger.NOP())

	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()

	// Simulate Windows winsock.WrapPacketConn -> TrackPacketConn -> iponly.NewPacketConn -> bufio.NewPacketConn.
	expectedWaiter := &stubPacketReadWaiter{}
	customConn := &stubWaitCreatorPacketConn{
		ExtendedUDPConn: &bufio.ExtendedUDPConn{UDPConn: udpConn},
		waiter:          expectedWaiter,
	}
	tracked := manager.TrackPacketConn(customConn)
	if manager.Count() != 1 {
		t.Fatalf("Count() = %d, want 1", manager.Count())
	}

	var readBytes, writeBytes atomic.Int64
	counted := bufio.NewNetPacketConn(bufio.NewCounterPacketConn(
		bufio.NewPacketConn(tracked),
		[]N.CountFunc{func(n int64) { readBytes.Add(n) }},
		[]N.CountFunc{func(n int64) { writeBytes.Add(n) }},
	))
	wrapped := bufio.NewPacketConn(iponly.NewPacketConn(logger.NOP(), counted))

	unwrappedReader, readCounters := N.UnwrapCountPacketReader(wrapped, nil)
	if len(readCounters) != 1 {
		t.Fatalf("len(readCounters) = %d, want 1", len(readCounters))
	}
	if unwrappedReader != customConn {
		t.Fatalf("UnwrapCountPacketReader returned %T, want *stubWaitCreatorPacketConn", unwrappedReader)
	}
	gotWaiter, ok := bufio.CreatePacketReadWaiter(unwrappedReader)
	if !ok || gotWaiter != expectedWaiter {
		t.Fatalf("CreatePacketReadWaiter = (%T, %v), want (*stubPacketReadWaiter, true)", gotWaiter, ok)
	}

	if err := tracked.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if manager.Count() != 0 {
		t.Fatalf("Count() after Close = %d, want 0", manager.Count())
	}
}

func TestTrackPacketConnPreservesRawUDPBatchAndExtendedUDPConn(t *testing.T) {
	manager := NewConnectionManager(context.Background(), logger.NOP())

	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()

	tracked := manager.TrackPacketConn(udpConn)
	defer tracked.Close()

	wrapped := bufio.NewPacketConn(iponly.NewPacketConn(logger.NOP(), tracked))

	unwrappedReader, _ := N.UnwrapCountPacketReader(wrapped, nil)
	if _, ok := unwrappedReader.(*bufio.ExtendedUDPConn); !ok {
		t.Fatalf("UnwrapCountPacketReader returned %T, want *bufio.ExtendedUDPConn", unwrappedReader)
	}

	if runtime.GOOS == "linux" {
		if _, ok := bufio.CreatePacketBatchReadWaiter(unwrappedReader); !ok {
			t.Fatal("CreatePacketBatchReadWaiter returned false on Linux; recvmmsg path was broken")
		}
		if _, ok := bufio.CreatePacketBatchWriter(wrapped); !ok {
			t.Fatal("CreatePacketBatchWriter returned false on Linux; sendmmsg path was broken")
		}
	}
}
