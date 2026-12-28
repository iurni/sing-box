package winsock

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func tcpLoopbackPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	accepted := make(chan *net.TCPConn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- conn.(*net.TCPConn)
	}()

	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	select {
	case err := <-acceptErr:
		t.Fatal(err)
		return nil, nil
	case server := <-accepted:
		t.Cleanup(func() { _ = server.Close() })
		return client.(*net.TCPConn), server
	}
}

func TestOverlappedTCPConnWaiterAndUnwrap(t *testing.T) {
	client, server := tcpLoopbackPair(t)
	wrapped := wrapConn(client)

	if _, ok := wrapped.(*overlappedTCPConn); !ok {
		t.Fatalf("wrapConn(*net.TCPConn) returned %T, want *overlappedTCPConn", wrapped)
	}
	if got := N.UnwrapReader(wrapped); got != client {
		t.Fatalf("UnwrapReader = %T, want original *net.TCPConn", got)
	}
	if got := N.UnwrapWriter(wrapped); got != client {
		t.Fatalf("UnwrapWriter = %T, want original *net.TCPConn", got)
	}
	if got, ok := common.Cast[*net.TCPConn](wrapped); !ok || got != client {
		t.Fatalf("common.Cast[*net.TCPConn] = (%v, %v), want original *net.TCPConn", got, ok)
	}

	readWaiter, ok := bufio.CreateReadWaiter(wrapped)
	if !ok {
		t.Fatal("CreateReadWaiter returned false")
	}
	if _, ok := readWaiter.(*overlappedReadWaiter); !ok {
		t.Fatalf("CreateReadWaiter returned %T, want *overlappedReadWaiter", readWaiter)
	}
	if vecWaiter, ok := bufio.CreateVectorisedReadWaiter(wrapped); ok || vecWaiter != nil {
		t.Fatalf("CreateVectorisedReadWaiter = (%T, %v), want (nil, false)", vecWaiter, ok)
	}

	// Verify counters and CachedConn unwrap cleanly to our overlapped ReadWaitCreator.
	var readCount atomic.Int64
	cachedBuf := buf.NewSize(5)
	common.Must1(cachedBuf.Write([]byte("hello")))
	counted := bufio.NewCounterConn(
		bufio.NewCachedConn(wrapped, cachedBuf),
		[]N.CountFunc{func(n int64) { readCount.Add(n) }},
		nil,
	)

	unwrapped, counters := N.UnwrapCountReader(counted, nil)
	if len(counters) != 1 {
		t.Fatalf("len(counters) = %d, want 1", len(counters))
	}
	cachedReader, isCached := unwrapped.(N.CachedReader)
	if !isCached {
		t.Fatalf("expected CachedReader before drain, got %T", unwrapped)
	}
	drained := cachedReader.ReadCached()
	if drained == nil || string(drained.Bytes()) != "hello" {
		t.Fatalf("drained cached bytes = %v, want hello", drained)
	}
	drained.Release()

	unwrappedAfter, _ := N.UnwrapCountReader(unwrapped, nil)
	if unwrappedAfter != wrapped {
		t.Fatalf("UnwrapCountReader after cache drain = %T, want *overlappedTCPConn", unwrappedAfter)
	}
	unwrappedWriter, _ := N.UnwrapCountWriter(counted, nil)
	if _, ok := N.UnwrapWriter(unwrappedWriter).(N.WriteCloser); !ok {
		t.Fatal("UnwrapWriter lost N.WriteCloser")
	}
	_ = server.Close()
}

func TestOverlappedTCPConnBulkCopyAboveIncreaseBufferThreshold(t *testing.T) {
	// Transfer 2 MiB (4x bufio.DefaultIncreaseBufferAfter) to exercise the
	// IncreaseBuffer transition in copyWaitWithPool and verify we never fall
	// back to vectorised syscall reads.
	const payloadSize = 2 * 1024 * 1024
	const prefix = "cached-first-chunk:"

	payload := make([]byte, payloadSize)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}

	srcClient, srcServer := tcpLoopbackPair(t)
	dstClient, dstServer := tcpLoopbackPair(t)

	prefixBuf := buf.NewSize(len(prefix))
	common.Must1(prefixBuf.Write([]byte(prefix)))

	var readTotal, writeTotal atomic.Int64
	wrappedSrc := bufio.NewCounterConn(
		bufio.NewCachedConn(wrapConn(srcServer), prefixBuf),
		[]N.CountFunc{func(n int64) { readTotal.Add(n) }},
		nil,
	)
	wrappedDst := bufio.NewCounterConn(
		wrapConn(dstClient),
		nil,
		[]N.CountFunc{func(n int64) { writeTotal.Add(n) }},
	)

	writeDone := make(chan error, 1)
	go func() {
		_, err := srcClient.Write(payload)
		closeErr := srcClient.CloseWrite()
		if err == nil {
			err = closeErr
		}
		writeDone <- err
	}()

	copyDone := make(chan error, 1)
	go func() {
		_, err := bufio.CopyWithIncreateBuffer(wrappedDst, wrappedSrc, bufio.DefaultIncreaseBufferAfter, bufio.DefaultBatchSize)
		if err == nil {
			dstWriter, _ := N.UnwrapCountWriter(wrappedDst, nil)
			err = N.UnwrapWriter(dstWriter).(N.WriteCloser).CloseWrite()
		}
		copyDone <- err
	}()

	received, err := io.ReadAll(dstServer)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("writer: %v", err)
	}
	if err := <-copyDone; err != nil {
		t.Fatalf("copy: %v", err)
	}

	expected := append([]byte(prefix), payload...)
	if !bytes.Equal(received, expected) {
		t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(received), len(expected))
	}
	if readTotal.Load() != int64(len(expected)) || writeTotal.Load() != int64(len(expected)) {
		t.Fatalf("counters = (%d, %d), want %d", readTotal.Load(), writeTotal.Load(), len(expected))
	}
}

type scriptedReader struct {
	steps []struct {
		data []byte
		err  error
	}
	index int
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if r.index >= len(r.steps) {
		return 0, io.EOF
	}
	step := r.steps[r.index]
	r.index++
	n := copy(p, step.data)
	return n, step.err
}

func TestOverlappedReadWaiterPartialDataAndErrors(t *testing.T) {
	sentinel := errors.New("read failed after partial chunk")
	reader := &scriptedReader{
		steps: []struct {
			data []byte
			err  error
		}{
			{data: nil, err: nil}, // spurious empty read should retry
			{data: []byte("chunk-with-err"), err: sentinel},
		},
	}

	waiter := &overlappedReadWaiter{reader: reader}
	waiter.InitializeReadWaiter(N.ReadWaitOptions{
		FrontHeadroom: 16,
		RearHeadroom:  8,
	})

	buffer, err := waiter.WaitReadBuffer()
	if err != nil {
		t.Fatalf("first WaitReadBuffer err = %v, want nil", err)
	}
	if string(buffer.Bytes()) != "chunk-with-err" {
		t.Fatalf("got %q, want %q", buffer.Bytes(), "chunk-with-err")
	}
	if buffer.Start() != 16 {
		t.Fatalf("FrontHeadroom not preserved: start = %d, want 16", buffer.Start())
	}
	if buffer.FreeLen() < 8 {
		t.Fatalf("RearHeadroom not restored: free = %d, want >= 8", buffer.FreeLen())
	}
	buffer.Release()

	buffer, err = waiter.WaitReadBuffer()
	if !errors.Is(err, sentinel) || buffer != nil {
		t.Fatalf("second WaitReadBuffer = (%v, %v), want (nil, %v)", buffer, err, sentinel)
	}

	// Guard against infinite loop on broken io.Reader returning (0, nil).
	emptySteps := make([]struct {
		data []byte
		err  error
	}, maxConsecutiveEmptyReads+2)
	stuckWaiter := &overlappedReadWaiter{reader: &scriptedReader{steps: emptySteps}}
	stuckWaiter.InitializeReadWaiter(N.ReadWaitOptions{})
	if _, err := stuckWaiter.WaitReadBuffer(); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("stuck reader err = %v, want io.ErrNoProgress", err)
	}
}

func TestOverlappedUDPConnWaiterAndCopy(t *testing.T) {
	srcConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer srcConn.Close()

	dstConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer dstConn.Close()

	wrapped := wrapPacketConn(srcConn)
	if _, ok := wrapped.(*overlappedUDPConn); !ok {
		t.Fatalf("wrapPacketConn(*net.UDPConn) returned %T, want *overlappedUDPConn", wrapped)
	}
	packetConn := bufio.NewPacketConn(wrapped)
	waiter, ok := bufio.CreatePacketReadWaiter(packetConn)
	if !ok {
		t.Fatal("CreatePacketReadWaiter returned false")
	}
	if _, ok := waiter.(*overlappedPacketReadWaiter); !ok {
		t.Fatalf("CreatePacketReadWaiter returned %T, want *overlappedPacketReadWaiter", waiter)
	}
	waiter.InitializeReadWaiter(N.ReadWaitOptions{FrontHeadroom: 12})

	if err := srcConn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := dstConn.WriteToUDP([]byte("udp-hello"), srcConn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	packet, from, err := waiter.WaitReadPacket()
	if err != nil {
		t.Fatalf("WaitReadPacket: %v", err)
	}
	defer packet.Release()
	if string(packet.Bytes()) != "udp-hello" {
		t.Fatalf("packet = %q, want udp-hello", packet.Bytes())
	}
	if packet.Start() != 12 {
		t.Fatalf("packet FrontHeadroom = %d, want 12", packet.Start())
	}
	wantFrom := M.SocksaddrFromNet(dstConn.LocalAddr()).Unwrap()
	if from != wantFrom {
		t.Fatalf("from = %v, want %v", from, wantFrom)
	}

	// Verify 0-byte UDP datagram is also delivered without error.
	if _, err := dstConn.WriteToUDP(nil, srcConn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	emptyPacket, emptyFrom, err := waiter.WaitReadPacket()
	if err != nil {
		t.Fatalf("empty WaitReadPacket: %v", err)
	}
	defer emptyPacket.Release()
	if emptyPacket.Len() != 0 || emptyFrom != wantFrom {
		t.Fatalf("empty datagram = (len=%d, from=%v), want (0, %v)", emptyPacket.Len(), emptyFrom, wantFrom)
	}
}

func TestOverlappedSyscallConnPreservesSyscallAndZeroByteUDP(t *testing.T) {
	dstConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer dstConn.Close()

	udpConn, err := net.DialUDP("udp4", nil, dstConn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()

	wrapped := wrapConn(udpConn)
	sc, ok := wrapped.(syscall.Conn)
	if !ok {
		t.Fatalf("wrapConn(*net.UDPConn) (%T) lost syscall.Conn", wrapped)
	}
	if _, err := sc.SyscallConn(); err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}

	waiter, ok := bufio.CreateReadWaiter(wrapped)
	if !ok {
		t.Fatal("CreateReadWaiter returned false")
	}
	waiter.InitializeReadWaiter(N.ReadWaitOptions{})

	if err := udpConn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := dstConn.WriteToUDP(nil, udpConn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	buffer, err := waiter.WaitReadBuffer()
	if err != nil {
		t.Fatalf("0-byte connected UDP WaitReadBuffer: %v", err)
	}
	defer buffer.Release()
	if buffer.Len() != 0 {
		t.Fatalf("buffer.Len() = %d, want 0", buffer.Len())
	}
}
