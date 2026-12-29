package baidu

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sagernet/sing/common/buf"
	singbufio "github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

const (
	maxResponseHeaderBytes  = 64 * 1024
	connectReaderBufferSize = 4096
	connectRequestBufSize   = 512
)

var errInvalidConnectResponse = errors.New("read baidu CONNECT response: invalid or oversized HTTP headers")

// RFC 9110 Section 5.6.2 token character table (tchar).
var httpTokenTable = [256]bool{
	'!': true, '#': true, '$': true, '%': true, '&': true, '\'': true, '*': true,
	'+': true, '-': true, '.': true, '^': true, '_': true, '`': true, '|': true, '~': true,
	'0': true, '1': true, '2': true, '3': true, '4': true, '5': true, '6': true, '7': true, '8': true, '9': true,
	'A': true, 'B': true, 'C': true, 'D': true, 'E': true, 'F': true, 'G': true, 'H': true, 'I': true, 'J': true,
	'K': true, 'L': true, 'M': true, 'N': true, 'O': true, 'P': true, 'Q': true, 'R': true, 'S': true, 'T': true,
	'U': true, 'V': true, 'W': true, 'X': true, 'Y': true, 'Z': true,
	'a': true, 'b': true, 'c': true, 'd': true, 'e': true, 'f': true, 'g': true, 'h': true, 'i': true, 'j': true,
	'k': true, 'l': true, 'm': true, 'n': true, 'o': true, 'p': true, 'q': true, 'r': true, 's': true, 't': true,
	'u': true, 'v': true, 'w': true, 'x': true, 'y': true, 'z': true,
}

type connectWatchdog struct {
	conn  net.Conn
	timer *time.Timer
}

func (w *connectWatchdog) fire() {
	w.conn.Close()
}

type connectReader struct {
	lr       io.LimitedReader
	br       *bufio.Reader
	reqBuf   [connectRequestBufSize]byte
	watchdog *connectWatchdog
}

var connectReaderPool = sync.Pool{
	New: func() any {
		r := &connectReader{}
		r.br = bufio.NewReaderSize(&r.lr, connectReaderBufferSize)
		return r
	},
}

// StatusError never includes gateway response bodies or authentication headers.
type StatusError struct {
	StatusCode int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("baidu CONNECT rejected with HTTP status %d", e.StatusCode)
}

func isUnsupportedDeadlineError(err error) bool {
	return errors.Is(err, os.ErrInvalid) || errors.Is(err, errors.ErrUnsupported)
}

func isDirectTCPConn(conn net.Conn) bool {
	if _, ok := conn.(*net.TCPConn); ok {
		return true
	}
	if _, ok := N.UnwrapReader(conn).(*net.TCPConn); ok {
		if _, ok := N.UnwrapWriter(conn).(*net.TCPConn); ok {
			return true
		}
	}
	return false
}

func watchContextCancel(ctx context.Context, conn net.Conn) func() bool {
	return context.AfterFunc(ctx, func() {
		conn.Close()
	})
}

func isNetworkOrEOFError(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func buildConnectRequestSuffix(host, userAgent, secret string) []byte {
	n := len(" HTTP/1.1\r\nHost: ") + len(host) + len("\r\nUser-Agent: ") + len(userAgent) + len("\r\nX-T5-Auth: ") + len(secret) + len("\r\n\r\n")
	b := make([]byte, 0, n)
	b = append(b, " HTTP/1.1\r\nHost: "...)
	b = append(b, host...)
	b = append(b, "\r\nUser-Agent: "...)
	b = append(b, userAgent...)
	b = append(b, "\r\nX-T5-Auth: "...)
	b = append(b, secret...)
	b = append(b, "\r\n\r\n"...)
	return b
}

func appendSocksaddr(dst []byte, addr M.Socksaddr) []byte {
	if addr.Addr.IsValid() {
		if addr.Addr.Is6() {
			dst = append(dst, '[')
			dst = addr.Addr.AppendTo(dst)
			dst = append(dst, ']', ':')
		} else {
			dst = addr.Addr.AppendTo(dst)
			dst = append(dst, ':')
		}
	} else if strings.IndexByte(addr.Fqdn, ':') >= 0 {
		dst = append(dst, '[')
		dst = append(dst, addr.Fqdn...)
		dst = append(dst, ']', ':')
	} else {
		dst = append(dst, addr.Fqdn...)
		dst = append(dst, ':')
	}
	return strconv.AppendUint(dst, uint64(addr.Port), 10)
}

func connect(ctx context.Context, conn net.Conn, destination M.Socksaddr, host, userAgent, secret string, timeout time.Duration) (net.Conn, error) {
	cr := connectReaderPool.Get().(*connectReader)
	req := append(cr.reqBuf[:0], "CONNECT "...)
	req = appendSocksaddr(req, destination)
	req = append(req, " HTTP/1.1\r\nHost: "...)
	req = append(req, host...)
	req = append(req, "\r\nUser-Agent: "...)
	req = append(req, userAgent...)
	req = append(req, "\r\nX-T5-Auth: "...)
	req = append(req, secret...)
	req = append(req, "\r\n\r\n"...)
	return connectExec(ctx, conn, cr, req, timeout)
}

func connectWithSuffix(ctx context.Context, conn net.Conn, destination M.Socksaddr, requestSuffix []byte, timeout time.Duration) (net.Conn, error) {
	cr := connectReaderPool.Get().(*connectReader)
	req := append(cr.reqBuf[:0], "CONNECT "...)
	req = appendSocksaddr(req, destination)
	req = append(req, requestSuffix...)
	return connectExec(ctx, conn, cr, req, timeout)
}

func disarmConnectWatchdog(cr *connectReader, armed *bool) bool {
	if !*armed {
		return true
	}
	*armed = false
	w := cr.watchdog
	if w.timer.Stop() {
		w.conn = nil
		return true
	}
	// Timer already fired; abandon this watchdog so fire() finishes without racing.
	cr.watchdog = nil
	return false
}

func connectExec(ctx context.Context, conn net.Conn, cr *connectReader, request []byte, timeout time.Duration) (net.Conn, error) {
	fullRequest := request
	success := false
	watchdogArmed := false
	var stopCancel func() bool

	defer func() {
		disarmConnectWatchdog(cr, &watchdogArmed)
		if stopCancel != nil {
			stopCancel()
		}
		if !success {
			conn.Close()
		}
		cr.lr.R = nil
		cr.lr.N = 0
		cr.br.Reset(nil)
		if len(fullRequest) > len(cr.reqBuf) {
			clear(fullRequest)
			clear(cr.reqBuf[:])
		} else {
			clear(cr.reqBuf[:len(fullRequest)])
		}
		connectReaderPool.Put(cr)
	}()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	now := time.Now()
	deadlineTime := now.Add(timeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadlineTime) {
		deadlineTime = contextDeadline
	}

	deadlineSet := false
	if err := conn.SetDeadline(deadlineTime); err == nil {
		deadlineSet = true
	} else if !isUnsupportedDeadlineError(err) {
		return nil, err
	}

	if ctx.Done() != nil {
		stopCancel = watchContextCancel(ctx, conn)
	}

	if !deadlineSet || !isDirectTCPConn(conn) {
		remaining := deadlineTime.Sub(now)
		if remaining <= 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("write baidu CONNECT: %w", context.DeadlineExceeded)
		}
		if cr.watchdog == nil {
			w := &connectWatchdog{conn: conn}
			w.timer = time.AfterFunc(remaining, w.fire)
			cr.watchdog = w
		} else {
			w := cr.watchdog
			w.conn = conn
			w.timer.Reset(remaining)
		}
		watchdogArmed = true
	}

	for len(request) > 0 {
		n, err := conn.Write(request)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if !disarmConnectWatchdog(cr, &watchdogArmed) || errors.Is(err, os.ErrDeadlineExceeded) {
				return nil, fmt.Errorf("write baidu CONNECT: %w", context.DeadlineExceeded)
			}
			return nil, fmt.Errorf("write baidu CONNECT: %w", err)
		}
		if n <= 0 {
			return nil, io.ErrShortWrite
		}
		request = request[n:]
	}

	// Bound response parsing while retaining bytes received after the headers.
	cr.lr.R = conn
	cr.lr.N = maxResponseHeaderBytes
	cr.br.Reset(&cr.lr)

	statusCode, err := readConnectResponse(cr.br, &cr.lr)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if !disarmConnectWatchdog(cr, &watchdogArmed) || errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, fmt.Errorf("read baidu CONNECT response: %w", context.DeadlineExceeded)
		}
		if errors.Is(err, errInvalidConnectResponse) {
			return nil, errInvalidConnectResponse
		}
		if isNetworkOrEOFError(err) {
			return nil, fmt.Errorf("read baidu CONNECT response: %w", err)
		}
		// Parser errors may quote response bytes. A gateway could echo the
		// authentication header there, so do not include untrusted text in logs.
		return nil, errInvalidConnectResponse
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, &StatusError{StatusCode: statusCode}
	}

	watchdogOK := disarmConnectWatchdog(cr, &watchdogArmed)
	cancelOK := true
	if stopCancel != nil {
		cancelOK = stopCancel()
		stopCancel = nil
	}
	if !cancelOK || ctx.Err() != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, context.Canceled
	}
	if !watchdogOK {
		return nil, fmt.Errorf("read baidu CONNECT response: %w", context.DeadlineExceeded)
	}

	if deadlineSet {
		if err = conn.SetDeadline(time.Time{}); err != nil && !isUnsupportedDeadlineError(err) {
			return nil, err
		}
	}
	if buffered := cr.br.Buffered(); buffered > 0 {
		buffer := buf.NewSize(buffered)
		if _, err = buffer.ReadFullFrom(cr.br, buffered); err != nil {
			buffer.Release()
			return nil, err
		}
		success = true
		return singbufio.NewCachedConn(conn, buffer), nil
	}
	success = true
	return conn, nil
}

func mapConnectReadError(err error, lr *io.LimitedReader) error {
	if errors.Is(err, io.EOF) {
		if lr.N <= 0 {
			return errInvalidConnectResponse
		}
		return io.ErrUnexpectedEOF
	}
	return err
}

func validHTTPFieldNameBytes(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if !httpTokenTable[c] {
			return false
		}
	}
	return true
}

func validHTTPFieldValueBytes(b []byte) bool {
	for _, c := range b {
		if (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

func parseConnectStatusLine(line []byte) (int, bool) {
	// RFC 9112 Section 4:
	// status-line = HTTP-version SP status-code [ SP [ reason-phrase ] ]
	if len(line) < 12 {
		return 0, false
	}
	if line[0] != 'H' || line[1] != 'T' || line[2] != 'T' || line[3] != 'P' ||
		line[4] != '/' || line[5] != '1' || line[6] != '.' ||
		(line[7] != '0' && line[7] != '1') || line[8] != ' ' {
		return 0, false
	}
	d0, d1, d2 := line[9], line[10], line[11]
	if d0 < '1' || d0 > '5' || d1 < '0' || d1 > '9' || d2 < '0' || d2 > '9' {
		return 0, false
	}
	if len(line) > 12 {
		if line[12] != ' ' {
			return 0, false
		}
		if !validHTTPFieldValueBytes(line[13:]) {
			return 0, false
		}
	}
	return int(d0-'0')*100 + int(d1-'0')*10 + int(d2-'0'), true
}

func drainConnectLine(br *bufio.Reader, lr *io.LimitedReader, pendingCR bool) error {
	for {
		chunk, err := br.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull {
			return mapConnectReadError(err, lr)
		}
		if pendingCR {
			if err != nil || len(chunk) != 1 || chunk[0] != '\n' {
				return errInvalidConnectResponse
			}
			return nil
		}
		if err == nil {
			chunk = chunk[:len(chunk)-1]
			if len(chunk) > 0 && chunk[len(chunk)-1] == '\r' {
				chunk = chunk[:len(chunk)-1]
			}
			if !validHTTPFieldValueBytes(chunk) {
				return errInvalidConnectResponse
			}
			return nil
		}
		if len(chunk) > 0 && chunk[len(chunk)-1] == '\r' {
			pendingCR = true
			chunk = chunk[:len(chunk)-1]
		}
		if !validHTTPFieldValueBytes(chunk) {
			return errInvalidConnectResponse
		}
	}
}

func readConnectResponse(br *bufio.Reader, lr *io.LimitedReader) (int, error) {
	line, err := br.ReadSlice('\n')
	if err != nil && err != bufio.ErrBufferFull {
		return 0, mapConnectReadError(err, lr)
	}
	if err == bufio.ErrBufferFull {
		pendingCR := false
		if len(line) > 0 && line[len(line)-1] == '\r' {
			pendingCR = true
			line = line[:len(line)-1]
		}
		statusCode, ok := parseConnectStatusLine(line)
		if !ok {
			return 0, errInvalidConnectResponse
		}
		if err = drainConnectLine(br, lr, pendingCR); err != nil {
			return 0, err
		}
		return readConnectHeaders(br, lr, statusCode)
	}
	line = line[:len(line)-1]
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	statusCode, ok := parseConnectStatusLine(line)
	if !ok {
		return 0, errInvalidConnectResponse
	}
	return readConnectHeaders(br, lr, statusCode)
}

func readConnectHeaders(br *bufio.Reader, lr *io.LimitedReader, statusCode int) (int, error) {
	for {
		line, err := br.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull {
			return 0, mapConnectReadError(err, lr)
		}
		if err == bufio.ErrBufferFull {
			pendingCR := false
			if len(line) > 0 && line[len(line)-1] == '\r' {
				pendingCR = true
				line = line[:len(line)-1]
			}
			colon := bytes.IndexByte(line, ':')
			if colon <= 0 || !validHTTPFieldNameBytes(line[:colon]) || !validHTTPFieldValueBytes(line[colon+1:]) {
				return 0, errInvalidConnectResponse
			}
			if err = drainConnectLine(br, lr, pendingCR); err != nil {
				return 0, err
			}
			continue
		}
		line = line[:len(line)-1]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			return statusCode, nil
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 || !validHTTPFieldNameBytes(line[:colon]) || !validHTTPFieldValueBytes(line[colon+1:]) {
			return 0, errInvalidConnectResponse
		}
	}
}

