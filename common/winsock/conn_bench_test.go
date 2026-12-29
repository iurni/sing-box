package winsock

import (
	"bytes"
	"io"
	"net"
	"testing"

	"github.com/sagernet/sing/common/bufio"
	N "github.com/sagernet/sing/common/network"
)

type benchWinsockReader struct {
	chunk []byte
}

func (r *benchWinsockReader) Read(p []byte) (int, error) {
	return copy(p, r.chunk), nil
}

func BenchmarkOverlappedReadWaiter(b *testing.B) {
	const chunkSize = 16 * 1024
	waiter := &overlappedReadWaiter{
		reader: &benchWinsockReader{chunk: bytes.Repeat([]byte{0x7e}, chunkSize)},
	}
	waiter.InitializeReadWaiter(N.ReadWaitOptions{
		FrontHeadroom: 16,
		RearHeadroom:  8,
	})

	b.ReportAllocs()
	b.SetBytes(chunkSize)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buffer, err := waiter.WaitReadBuffer()
		if err != nil {
			b.Fatal(err)
		}
		buffer.Release()
	}
	b.StopTimer()
}

func benchWinsockTCPLoopbackPair(b *testing.B) (*net.TCPConn, *net.TCPConn) {
	b.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan *net.TCPConn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- conn.(*net.TCPConn)
	}()

	rawClient, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	client := rawClient.(*net.TCPConn)
	select {
	case err := <-acceptErr:
		_ = client.Close()
		b.Fatal(err)
		return nil, nil
	case server := <-accepted:
		_ = client.SetNoDelay(true)
		_ = server.SetNoDelay(true)
		return client, server
	}
}

func BenchmarkOverlappedTCPConnReadWrite(b *testing.B) {
	const chunkSize = 256 * 1024
	client, server := benchWinsockTCPLoopbackPair(b)
	wrappedClient := wrapConn(client)
	wrappedServer := wrapConn(server)

	serverWaiter, ok := bufio.CreateReadWaiter(wrappedServer)
	if !ok {
		_ = wrappedClient.Close()
		_ = wrappedServer.Close()
		b.Fatal("CreateReadWaiter returned false")
	}
	serverWaiter.InitializeReadWaiter(N.ReadWaitOptions{
		FrontHeadroom: 16,
		RearHeadroom:  8,
	})

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		var ack [1]byte
		ack[0] = 1
		for {
			remaining := chunkSize
			for remaining > 0 {
				buffer, err := serverWaiter.WaitReadBuffer()
				if err != nil {
					return
				}
				remaining -= buffer.Len()
				buffer.Release()
			}
			if _, err := wrappedServer.Write(ack[:]); err != nil {
				return
			}
		}
	}()

	defer func() {
		_ = wrappedClient.Close()
		_ = wrappedServer.Close()
		<-serverDone
	}()

	payload := bytes.Repeat([]byte{0x55}, chunkSize)
	var ack [1]byte
	if _, err := wrappedClient.Write(payload); err != nil {
		b.Fatalf("warmup Write: %v", err)
	}
	if _, err := io.ReadFull(wrappedClient, ack[:]); err != nil {
		b.Fatalf("warmup ReadFull: %v", err)
	}

	b.ReportAllocs()
	b.SetBytes(chunkSize)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := wrappedClient.Write(payload); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(wrappedClient, ack[:]); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}

func BenchmarkOverlappedUDPConnReadPacket(b *testing.B) {
	const pktSize = 1200
	srcConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	defer srcConn.Close()

	dstConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	defer dstConn.Close()

	wrapped := wrapPacketConn(srcConn)
	packetConn := bufio.NewPacketConn(wrapped)
	waiter, ok := bufio.CreatePacketReadWaiter(packetConn)
	if !ok {
		b.Fatal("CreatePacketReadWaiter returned false")
	}
	waiter.InitializeReadWaiter(N.ReadWaitOptions{
		FrontHeadroom: 16,
		RearHeadroom:  8,
	})

	srcAddr := srcConn.LocalAddr().(*net.UDPAddr)
	payload := bytes.Repeat([]byte{0x9a}, pktSize)

	b.ReportAllocs()
	b.SetBytes(pktSize)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := dstConn.WriteToUDP(payload, srcAddr); err != nil {
			b.Fatal(err)
		}
		packet, _, err := waiter.WaitReadPacket()
		if err != nil {
			b.Fatal(err)
		}
		packet.Release()
	}
	b.StopTimer()
}
