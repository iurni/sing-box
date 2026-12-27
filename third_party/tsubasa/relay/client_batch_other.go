// SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0

//go:build !linux

package relay

import "net"

type clientBatchWriter struct{}

func newClientBatchWriter(*net.UDPConn) *clientBatchWriter { return nil }

func (*clientBatchWriter) write([][]byte) error { return nil }

type serverPacketReader struct {
	conn packetWire
	buf  []byte
}

func newServerPacketReader(conn packetWire) *serverPacketReader {
	return &serverPacketReader{conn: conn, buf: make([]byte, maxDatagram)}
}

func (r *serverPacketReader) read() ([]byte, *net.UDPAddr, error) {
	n, addr, err := r.conn.ReadFromUDP(r.buf)
	if err != nil {
		return nil, nil, err
	}
	return r.buf[:n], addr, nil
}
