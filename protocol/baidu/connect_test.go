package baidu

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type trickleReader struct {
	data []byte
	pos  int
}

func (r *trickleReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	p[0] = r.data[r.pos]
	r.pos++
	return 1, nil
}

func TestReadConnectResponseStatusAndHeaders(t *testing.T) {
	// Header where '\r' lands at exact byte 4095 and '\n' at byte 4096 (buffer boundary).
	boundaryHeaderPrefix := "X-Boundary: "
	boundaryValueLen := connectReaderBufferSize - len(boundaryHeaderPrefix) - 1
	boundaryCRLFHeader := boundaryHeaderPrefix + strings.Repeat("a", boundaryValueLen) + "\r\n"
	boundaryBareCRHeader := boundaryHeaderPrefix + strings.Repeat("a", boundaryValueLen) + "\rb\r\n"

	// Exact maxResponseHeaderBytes response (including terminating \r\n\r\n).
	exactPrefix := "HTTP/1.1 200 OK\r\nX-Exact: "
	exactSuffix := "\r\n\r\n"
	exactMaxResp := exactPrefix + strings.Repeat("z", maxResponseHeaderBytes-len(exactPrefix)-len(exactSuffix)) + exactSuffix
	if len(exactMaxResp) != maxResponseHeaderBytes {
		t.Fatalf("test setup error: len(exactMaxResp)=%d", len(exactMaxResp))
	}
	oversizedByOneResp := exactPrefix + strings.Repeat("z", maxResponseHeaderBytes-len(exactPrefix)-len(exactSuffix)+1) + exactSuffix

	t.Run("valid", func(t *testing.T) {
		cases := []struct {
			name     string
			response string
			wantCode int
			wantRest string
		}{
			{"http11_200", "HTTP/1.1 200 Connection Established\r\nProxy-Agent: test\r\n\r\n", 200, ""},
			{"http10_200", "HTTP/1.0 200 OK\r\n\r\n", 200, ""},
			{"no_reason_no_space", "HTTP/1.1 200\r\n\r\n", 200, ""},
			{"empty_reason_with_space", "HTTP/1.1 200 \r\n\r\n", 200, ""},
			{"lf_only", "HTTP/1.1 200 OK\nX-Test: 1\n\nrest", 200, "rest"},
			{"empty_and_tab_header_values", "HTTP/1.1 201 Created\r\nX-Empty:\r\nX-Tab:\tval\t\r\n\r\n", 201, ""},
			{"status_100", "HTTP/1.1 100 Continue\r\n\r\n", 100, ""},
			{"status_599", "HTTP/1.1 599 Edge\r\n\r\n", 599, ""},
			{"long_header_over_4k", "HTTP/1.1 200 OK\r\nX-Long: " + strings.Repeat("v", 10000) + "\r\n\r\ntail", 200, "tail"},
			{"crlf_at_4k_boundary", "HTTP/1.1 200 OK\r\n" + boundaryCRLFHeader + "\r\nok", 200, "ok"},
			{"long_reason_over_4k", "HTTP/1.1 200 " + strings.Repeat("r", 5000) + "\r\nX-H: 1\r\n\r\nend", 200, "end"},
			{"exact_max_header_bytes", exactMaxResp, 200, ""},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				for _, trickle := range []bool{false, true} {
					var src io.Reader
					if trickle {
						src = &trickleReader{data: []byte(tc.response)}
					} else {
						src = strings.NewReader(tc.response)
					}
					lr := io.LimitedReader{R: src, N: maxResponseHeaderBytes}
					br := bufio.NewReaderSize(&lr, connectReaderBufferSize)
					code, err := readConnectResponse(br, &lr)
					if err != nil {
						t.Fatalf("trickle=%v: unexpected error: %v", trickle, err)
					}
					if code != tc.wantCode {
						t.Fatalf("trickle=%v: status=%d, want %d", trickle, code, tc.wantCode)
					}
					rest, err := io.ReadAll(br)
					if err != nil {
						t.Fatalf("trickle=%v: ReadAll rest: %v", trickle, err)
					}
					if string(rest) != tc.wantRest {
						t.Fatalf("trickle=%v: rest=%q, want %q", trickle, rest, tc.wantRest)
					}
				}
			})
		}
	})

	t.Run("malformed_and_oversized", func(t *testing.T) {
		cases := []struct {
			name     string
			response string
		}{
			{"empty_first_line", "\r\nHTTP/1.1 200 OK\r\n\r\n"},
			{"http2_version", "HTTP/2.0 200 OK\r\n\r\n"},
			{"http09_version", "HTTP/0.9 200 OK\r\n\r\n"},
			{"http12_version", "HTTP/1.2 200 OK\r\n\r\n"},
			{"lowercase_proto", "http/1.1 200 OK\r\n\r\n"},
			{"wrong_scheme", "RTSP/1.0 200 OK\r\n\r\n"},
			{"double_space", "HTTP/1.1  200 OK\r\n\r\n"},
			{"tab_separator", "HTTP/1.1\t200 OK\r\n\r\n"},
			{"missing_space_after_code", "HTTP/1.1 200OK\r\n\r\n"},
			{"two_digit_code", "HTTP/1.1 20 OK\r\n\r\n"},
			{"four_digit_code", "HTTP/1.1 2000 OK\r\n\r\n"},
			{"code_below_100", "HTTP/1.1 099 Low\r\n\r\n"},
			{"code_above_599", "HTTP/1.1 600 High\r\n\r\n"},
			{"non_digit_code", "HTTP/1.1 20a Bad\r\n\r\n"},
			{"negative_code", "HTTP/1.1 -20 Bad\r\n\r\n"},
			{"bare_cr_in_reason", "HTTP/1.1 200 OK\rBad\r\n\r\n"},
			{"nul_in_reason", "HTTP/1.1 200 OK\x00\r\n\r\n"},
			{"del_in_reason", "HTTP/1.1 200 OK\x7f\r\n\r\n"},
			{"secret_in_malformed_status", "HTTP/1.1 bad " + testSecret + "\r\n\r\n"},
			{"header_missing_colon", "HTTP/1.1 200 OK\r\nNoColonHeader\r\n\r\n"},
			{"header_empty_name", "HTTP/1.1 200 OK\r\n: empty\r\n\r\n"},
			{"header_space_before_colon", "HTTP/1.1 200 OK\r\nX-Test : val\r\n\r\n"},
			{"header_space_in_name", "HTTP/1.1 200 OK\r\nBad Name: val\r\n\r\n"},
			{"header_obs_fold", "HTTP/1.1 200 OK\r\nX-A: 1\r\n folded\r\n\r\n"},
			{"header_bare_cr_value", "HTTP/1.1 200 OK\r\nX-A: v\rsmuggle\r\n\r\n"},
			{"header_bare_cr_at_4k_boundary", "HTTP/1.1 200 OK\r\n" + boundaryBareCRHeader + "\r\n"},
			{"header_nul_with_secret", "HTTP/1.1 200 OK\r\nX-A: v\x00" + testSecret + "\r\n\r\n"},
			{"header_double_cr_blank_line", "HTTP/1.1 200 OK\r\nX-A: 1\r\n\r\r\n"},
			{"header_name_over_4k", "HTTP/1.1 200 OK\r\n" + strings.Repeat("A", 5000) + ": val\r\n\r\n"},
			{"oversized_by_one", oversizedByOneResp},
			{"oversized_multi_headers", "HTTP/1.1 200 OK\r\n" + strings.Repeat("X-Pad: "+strings.Repeat("p", 90)+"\r\n", 700) + "\r\n"},
			{"oversized_status_line", "HTTP/1.1 200 " + strings.Repeat("s", maxResponseHeaderBytes) + "\r\n\r\n"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lr := io.LimitedReader{R: strings.NewReader(tc.response), N: maxResponseHeaderBytes}
				br := bufio.NewReaderSize(&lr, connectReaderBufferSize)
				_, err := readConnectResponse(br, &lr)
				if !errors.Is(err, errInvalidConnectResponse) {
					t.Fatalf("err = %v, want %v", err, errInvalidConnectResponse)
				}
				if strings.Contains(err.Error(), testSecret) {
					t.Fatalf("error leaked secret: %v", err)
				}
			})
		}
	})

	t.Run("truncated_eof", func(t *testing.T) {
		cases := []struct {
			name     string
			response string
		}{
			{"empty", ""},
			{"partial_status", "HTTP/1.1 200 OK"},
			{"missing_blank_line", "HTTP/1.1 200 OK\r\nX-A: 1\r\n"},
			{"partial_header", "HTTP/1.1 200 OK\r\nX-A: partial"},
			{"partial_long_header", "HTTP/1.1 200 OK\r\nX-Long: " + strings.Repeat("x", 5000)},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				lr := io.LimitedReader{R: strings.NewReader(tc.response), N: maxResponseHeaderBytes}
				br := bufio.NewReaderSize(&lr, connectReaderBufferSize)
				_, err := readConnectResponse(br, &lr)
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
				}
			})
		}
	})
}

func TestConnectPipelinedBytesAfterHeaders(t *testing.T) {
	binarySmall := []byte("\x16\x03\x03\x00\x0a\r\n\x00\xffhello!")
	largePayload := bytes.Repeat([]byte{0x00, 0x0d, 0x0a, 0xfe, 0x42, 0x7f, 0x80}, 3000) // 21,000 bytes (> 4096 buffer)

	cases := []struct {
		name    string
		headers string
		payload []byte
	}{
		{"small_binary", "HTTP/1.1 200 Connection Established\r\nX-Test: 1\r\n\r\n", binarySmall},
		{"large_over_4k_buffer", "HTTP/1.1 200 OK\r\n\r\n", largePayload},
		{"after_long_header", "HTTP/1.1 200 OK\r\nX-Big: " + strings.Repeat("b", 6000) + "\r\n\r\n", largePayload[:8192]},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gateway := mockGateway(t, func(conn net.Conn, request string) {
				combined := make([]byte, 0, len(tc.headers)+len(tc.payload))
				combined = append(combined, tc.headers...)
				combined = append(combined, tc.payload...)
				_, _ = conn.Write(combined)
			})
			client := newTestOutbound(t, gateway, nil)
			conn, err := client.DialContext(context.Background(), "tcp", M.ParseSocksaddr("example.test:443"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			got, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if !bytes.Equal(got, tc.payload) {
				t.Fatalf("pipelined payload mismatch: got %d bytes, want %d bytes", len(got), len(tc.payload))
			}
			if _, isTCP := N.UnwrapReader(conn).(*net.TCPConn); !isTCP {
				t.Fatalf("UnwrapReader after drain = %T, want *net.TCPConn", N.UnwrapReader(conn))
			}
		})
	}
}

func TestConnectNon200ErrorsAndSecretScrubbing(t *testing.T) {
	for _, code := range []int{100, 199, 300, 301, 400, 401, 403, 407, 500, 502, 503} {
		t.Run(fmt.Sprintf("status_%d", code), func(t *testing.T) {
			local, remote := net.Pipe()
			defer remote.Close()
			go func() {
				r := bufio.NewReader(remote)
				for {
					line, err := r.ReadString('\n')
					if err != nil || line == "\r\n" {
						break
					}
				}
				_, _ = fmt.Fprintf(remote, "HTTP/1.1 %d %s\r\nX-Echo: %s\r\n\r\nsecret body %s", code, testSecret, testSecret, testSecret)
			}()
			conn, err := connect(context.Background(), local, M.ParseSocksaddr("example.test:443"), "gateway:443", "ua", testSecret, time.Second)
			if conn != nil || err == nil {
				t.Fatalf("expected error for status %d, got conn=%v err=%v", code, conn, err)
			}
			var statusErr *StatusError
			if !errors.As(err, &statusErr) || statusErr.StatusCode != code {
				t.Fatalf("err = %v, want *StatusError{%d}", err, code)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Fatalf("error exposed secret: %v", err)
			}
			// Verify connection was closed on failure.
			_ = remote.SetReadDeadline(time.Now().Add(time.Second))
			if _, readErr := remote.Read(make([]byte, 1)); readErr == nil {
				t.Fatal("failed handshake leaked open connection")
			}
		})
	}
}

func TestConnectRequestFormattingAndLargeRequest(t *testing.T) {
	addrs := []M.Socksaddr{
		M.ParseSocksaddr("www.example.test:443"),
		M.ParseSocksaddr("127.0.0.1:8080"),
		M.ParseSocksaddr("[2001:db8::1]:8443"),
		M.SocksaddrFrom(netip.MustParseAddr("::ffff:192.0.2.1"), 443),
	}
	for _, addr := range addrs {
		got := string(appendSocksaddr(nil, addr))
		want := addr.String()
		if got != want {
			t.Fatalf("appendSocksaddr(%v) = %q, want %q", addr, got, want)
		}
	}

	// Request larger than connectRequestBufSize (512 bytes) exercises heap growth + buffer clearing.
	longHost := strings.Repeat("h", 200) + ".example:443"
	longUA := strings.Repeat("u", 250)
	longSecret := strings.Repeat("s", 250)
	dest := M.ParseSocksaddrHostPort(strings.Repeat("d", 100)+".example.test", 443)
	wantReq := "CONNECT " + dest.String() + " HTTP/1.1\r\nHost: " + longHost + "\r\nUser-Agent: " + longUA + "\r\nX-T5-Auth: " + longSecret + "\r\n\r\n"
	if len(wantReq) <= connectRequestBufSize {
		t.Fatalf("test setup error: len(wantReq)=%d <= %d", len(wantReq), connectRequestBufSize)
	}

	suffix := buildConnectRequestSuffix(longHost, longUA, longSecret)
	for _, useSuffix := range []bool{false, true} {
		t.Run(fmt.Sprintf("useSuffix_%v", useSuffix), func(t *testing.T) {
			local, remote := net.Pipe()
			defer remote.Close()
			gotReqCh := make(chan string, 1)
			go func() {
				r := bufio.NewReader(remote)
				var sb strings.Builder
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					sb.WriteString(line)
					if line == "\r\n" {
						break
					}
				}
				gotReqCh <- sb.String()
				_, _ = io.WriteString(remote, "HTTP/1.1 200 OK\r\n\r\n")
			}()
			var (
				conn net.Conn
				err  error
			)
			if useSuffix {
				conn, err = connectWithSuffix(context.Background(), local, dest, suffix, time.Second)
			} else {
				conn, err = connect(context.Background(), local, dest, longHost, longUA, longSecret, time.Second)
			}
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
			if gotReq := <-gotReqCh; gotReq != wantReq {
				t.Fatalf("wire request mismatch:\ngot  %q\nwant %q", gotReq, wantReq)
			}
		})
	}
}

func TestConnectDirectTCPTimeoutAndCancel(t *testing.T) {
	t.Run("direct_tcp_timeout", func(t *testing.T) {
		stalled := make(chan struct{})
		gateway := mockGateway(t, func(conn net.Conn, request string) {
			<-stalled
		})
		defer close(stalled)

		tcpConn, err := net.Dial("tcp", gateway.String())
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		conn, err := connect(context.Background(), tcpConn, M.ParseSocksaddr("example.test:443"), "gateway:443", "ua", testSecret, 50*time.Millisecond)
		if conn != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got conn=%v err=%v, want context.DeadlineExceeded", conn, err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("direct TCP timeout took too long: %v", elapsed)
		}
	})

	t.Run("direct_tcp_cancel", func(t *testing.T) {
		gotRequest := make(chan struct{})
		release := make(chan struct{})
		gateway := mockGateway(t, func(conn net.Conn, request string) {
			close(gotRequest)
			<-release
		})
		defer close(release)

		tcpConn, err := net.Dial("tcp", gateway.String())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-gotRequest
			cancel()
		}()
		conn, err := connect(ctx, tcpConn, M.ParseSocksaddr("example.test:443"), "gateway:443", "ua", testSecret, 2*time.Second)
		if conn != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("got conn=%v err=%v, want context.Canceled", conn, err)
		}
	})

	t.Run("direct_tcp_deadline_cleared_after_success", func(t *testing.T) {
		gateway := mockGateway(t, func(conn net.Conn, request string) {
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
			time.Sleep(80 * time.Millisecond)
			_, _ = io.WriteString(conn, "late-data")
		})
		tcpConn, err := net.Dial("tcp", gateway.String())
		if err != nil {
			t.Fatal(err)
		}
		conn, err := connect(context.Background(), tcpConn, M.ParseSocksaddr("example.test:443"), "gateway:443", "ua", testSecret, 40*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, ok := conn.(*net.TCPConn); !ok {
			t.Fatalf("expected raw *net.TCPConn, got %T", conn)
		}
		got, err := io.ReadAll(conn)
		if err != nil || string(got) != "late-data" {
			t.Fatalf("got=(%q, %v), want (\"late-data\", nil)", got, err)
		}
	})
}

func TestConnectConcurrentPoolSafety(t *testing.T) {
	// Exercise concurrent pool borrowing/returning across:
	// - direct *net.TCPConn with pipelined payloads
	// - non-TCP net.Pipe() (watchdog reset/stop reuse)
	// - malformed, oversized, and non-200 responses
	// - expired watchdog timer (abandon path) under -race
	gateway := mockGateway(t, func(conn net.Conn, request string) {
		// Echo destination line back as unique pipelined marker.
		firstLine, _, _ := strings.Cut(request, "\r\n")
		switch {
		case strings.Contains(firstLine, "malformed"):
			_, _ = io.WriteString(conn, "GARBAGE\r\n\r\n")
		case strings.Contains(firstLine, "status403"):
			_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\n\r\n")
		case strings.Contains(firstLine, "oversized"):
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nX-Big: "+strings.Repeat("x", maxResponseHeaderBytes)+"\r\n\r\n")
		default:
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nX-Worker: ok\r\n\r\n"+firstLine)
		}
	})

	client := newTestOutbound(t, gateway, nil)
	var wg sync.WaitGroup
	const workers = 16
	const iters = 32

	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range iters {
				switch i % 6 {
				case 0: // Direct TCP with unique pipelined payload (checks zero cross-conn bleed).
					dest := M.ParseSocksaddrHostPort(fmt.Sprintf("w%d-i%d.example.test", worker, i), 443)
					conn, err := client.DialContext(context.Background(), "tcp", dest)
					if err != nil {
						t.Errorf("worker %d iter %d dial: %v", worker, i, err)
						return
					}
					payload, err := io.ReadAll(conn)
					_ = conn.Close()
					want := "CONNECT " + dest.String() + " HTTP/1.1"
					if err != nil || string(payload) != want {
						t.Errorf("worker %d iter %d payload=%q err=%v, want %q", worker, i, payload, err, want)
						return
					}
				case 1: // Non-TCP net.Pipe (exercises pooled watchdog arm + stop reuse).
					local, remote := net.Pipe()
					marker := fmt.Sprintf("pipe-%d-%d", worker, i)
					writeDone := make(chan struct{})
					go func() {
						defer close(writeDone)
						r := bufio.NewReader(remote)
						for {
							line, err := r.ReadString('\n')
							if err != nil || line == "\r\n" {
								break
							}
						}
						_, _ = io.WriteString(remote, "HTTP/1.1 200 OK\r\n\r\n"+marker)
					}()
					conn, err := connect(context.Background(), local, M.ParseSocksaddr("pipe.test:443"), "gw:443", "ua", testSecret, time.Second)
					<-writeDone
					_ = remote.Close()
					if err != nil {
						t.Errorf("worker %d iter %d pipe connect: %v", worker, i, err)
						return
					}
					got, err := io.ReadAll(conn)
					_ = conn.Close()
					if err != nil || string(got) != marker {
						t.Errorf("worker %d iter %d pipe payload=%q err=%v, want %q", worker, i, got, err, marker)
						return
					}
				case 2: // Malformed response.
					conn, err := client.DialContext(context.Background(), "tcp", M.ParseSocksaddr("malformed.test:443"))
					if conn != nil || err == nil {
						t.Errorf("worker %d iter %d expected malformed error", worker, i)
						return
					}
				case 3: // Non-200 error.
					conn, err := client.DialContext(context.Background(), "tcp", M.ParseSocksaddr("status403.test:443"))
					var statusErr *StatusError
					if conn != nil || !errors.As(err, &statusErr) || statusErr.StatusCode != 403 {
						t.Errorf("worker %d iter %d expected 403 StatusError, got %v", worker, i, err)
						return
					}
				case 4: // Oversized response.
					conn, err := client.DialContext(context.Background(), "tcp", M.ParseSocksaddr("oversized.test:443"))
					if conn != nil || err == nil {
						t.Errorf("worker %d iter %d expected oversized error", worker, i)
						return
					}
				case 5: // Watchdog expiry + abandon on ignoreSet conn (only once per worker to stay fast).
					if i == 5 {
						c1, c2 := net.Pipe()
						go func() {
							buf := make([]byte, 512)
							_, _ = c2.Read(buf)
							time.Sleep(60 * time.Millisecond)
							_ = c2.Close()
						}()
						conn, err := connect(context.Background(), &customDeadlineConn{Conn: c1, ignoreSet: true}, M.ParseSocksaddr("timeout.test:443"), "gw:443", "ua", testSecret, 15*time.Millisecond)
						if conn != nil || !errors.Is(err, context.DeadlineExceeded) {
							t.Errorf("worker %d iter %d expected DeadlineExceeded, got conn=%v err=%v", worker, i, conn, err)
							return
						}
					}
				}
			}
		}(w)
	}
	wg.Wait()
}

func TestFallbackHostsAtomicFastPathAndSocksaddrKeys(t *testing.T) {
	client := newTestOutbound(t, M.ParseSocksaddr("127.0.0.1:443"), nil)
	clock := time.Unix(1000, 0)
	client.now = func() time.Time { return clock }
	client.fallbackTTL = time.Minute

	v4 := M.ParseSocksaddr("192.0.2.1:443")
	v4OtherPort := M.ParseSocksaddr("192.0.2.1:8443")
	v6 := M.ParseSocksaddr("[2001:db8::1]:443")
	v6Canonical := M.ParseSocksaddr("[2001:0db8:0000::1]:443")

	if client.hasFallbackHosts.Load() {
		t.Fatal("expected hasFallbackHosts to start false")
	}
	if client.useFallback(v4) {
		t.Fatal("empty fallback cache unexpectedly matched")
	}

	client.rememberFallback(v4)
	if !client.hasFallbackHosts.Load() {
		t.Fatal("expected hasFallbackHosts true after rememberFallback")
	}
	if !client.useFallback(v4) || client.useFallback(v4OtherPort) {
		t.Fatal("port isolation failed on Socksaddr key")
	}

	// Expire the only entry -> should reset atomic fast-path flag to false.
	clock = clock.Add(2 * time.Minute)
	if client.useFallback(v4) {
		t.Fatal("expired entry still matched")
	}
	if client.hasFallbackHosts.Load() {
		t.Fatal("expected hasFallbackHosts reset to false after last entry expired")
	}

	// Canonical IPv6 keys match.
	client.rememberFallback(v6)
	if !client.useFallback(v6Canonical) {
		t.Fatal("canonical IPv6 Socksaddr key did not match")
	}

	// InterfaceUpdated clears map and atomic flag.
	client.InterfaceUpdated(context.Background())
	if client.hasFallbackHosts.Load() || client.useFallback(v6) {
		t.Fatal("InterfaceUpdated did not clear fallbackHosts fast-path flag")
	}
}
