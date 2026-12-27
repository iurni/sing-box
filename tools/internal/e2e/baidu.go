package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

func unusedTCPPort() (int, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func readUntil(conn net.Conn, delimiter []byte, timeout time.Duration) ([]byte, error) {
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	var buf bytes.Buffer
	tmp := make([]byte, 4096)
	for {
		n, err := conn.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			if buf.Len() > 65536 {
				return nil, errors.New("Unexpected fixture response size")
			}
			if bytes.Contains(buf.Bytes(), delimiter) {
				return buf.Bytes(), nil
			}
		}
		if err != nil {
			return nil, fmt.Errorf("readUntil(%q): %w (buffered=%q)", string(delimiter), err, buf.String())
		}
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func stopProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	_ = cmd.Process.Signal(os.Interrupt)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

// RunBaidu exercises the compiled sing-box binary through mixed -> baidu outbound
// using synthetic loopback fixtures only.
func RunBaidu(binaryPath string) error {
	binary, err := filepath.Abs(binaryPath)
	if err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp("", "baidu-loopback-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Echo server for fallback verification.
	echoLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer echoLn.Close()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = conn.Write([]byte("fallback-ready\n"))
				buf := make([]byte, 4096)
				for {
					n, err := conn.Read(buf)
					if n > 0 {
						_, _ = conn.Write(append([]byte("fallback:"), buf[:n]...))
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()

	// Mock Baidu CONNECT gateway supporting combined header+greeting, 403, and TCP half-close.
	var reqMu sync.Mutex
	var requests []string
	gwLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer gwLn.Close()
	gatewayPort := gwLn.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := gwLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				var headerBuf strings.Builder
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					headerBuf.WriteString(line)
					if strings.HasSuffix(headerBuf.String(), "\r\n\r\n") {
						break
					}
					if headerBuf.Len() > 65536 {
						return
					}
				}
				rawReq := headerBuf.String()
				reqMu.Lock()
				requests = append(requests, rawReq)
				reqMu.Unlock()

				switch {
				case strings.HasPrefix(rawReq, fmt.Sprintf("CONNECT 127.0.0.1:%d ", echoPort)):
					_, _ = conn.Write([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n"))
				case strings.HasPrefix(rawReq, "CONNECT half-close.invalid:443 "):
					_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\nready-for-request\n"))
					body, _ := io.ReadAll(reader)
					_, _ = conn.Write(append([]byte("after-eof:"), body...))
				default:
					// Header and tunnel greeting intentionally share one write.
					_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\ngateway-ready\n"))
					buf := make([]byte, 4096)
					for {
						n, err := reader.Read(buf)
						if n > 0 {
							_, _ = conn.Write(append([]byte("gateway:"), buf[:n]...))
						}
						if err != nil {
							return
						}
					}
				}
			}(c)
		}
	}()

	mixedPort, err := unusedTCPPort()
	if err != nil {
		return err
	}
	cfg := map[string]any{
		"log": map[string]any{"level": "error"},
		"inbounds": []any{
			map[string]any{"type": "mixed", "tag": "test-in", "listen": "127.0.0.1", "listen_port": mixedPort},
		},
		"outbounds": []any{
			map[string]any{
				"type": "baidu", "tag": "baidu-test", "server": "127.0.0.1", "server_port": gatewayPort,
				"secret": "dummy-fixture-secret", "host": "fixture.invalid:443", "user_agent": "local-test-agent",
				"fallback": "direct", "fallback_host_ttl": 300,
			},
			map[string]any{"type": "direct", "tag": "direct"},
		},
		"route": map[string]any{"final": "baidu-test"},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	cfgPath := filepath.Join(tmpDir, "loopback.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		return err
	}

	var logBuf lockedBuffer
	cmd := exec.Command(binary, "run", "-c", cfgPath)
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		return err
	}
	defer stopProcess(cmd)

	ready := false
	for range 100 {
		probe, dialErr := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", mixedPort), 100*time.Millisecond)
		if dialErr == nil {
			_ = probe.Close()
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		return fmt.Errorf("Core mixed inbound did not start: %s", logBuf.String())
	}

	doRequest := func(destination, expectedGreeting, payload, expectedReply string) error {
		conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", mixedPort), 5*time.Second)
		if err != nil {
			return err
		}
		defer conn.Close()
		reqLine := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", destination, destination)
		if _, err := conn.Write([]byte(reqLine)); err != nil {
			return err
		}
		resp, err := readUntil(conn, []byte(expectedGreeting), 5*time.Second)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(string(resp), "HTTP/1.1 200 ") || !strings.HasSuffix(string(resp), expectedGreeting) {
			return fmt.Errorf("unexpected CONNECT greeting response: %q", string(resp))
		}
		if _, err := conn.Write([]byte(payload)); err != nil {
			return err
		}
		reply, err := readUntil(conn, []byte(expectedReply), 5*time.Second)
		if err != nil {
			return err
		}
		if string(reply) != expectedReply {
			return fmt.Errorf("reply = %q, want %q", string(reply), expectedReply)
		}
		return nil
	}

	if err := doRequest("target.invalid:443", "gateway-ready\n", "ping\n", "gateway:ping\n"); err != nil {
		return err
	}
	reqMu.Lock()
	firstReq := ""
	if len(requests) > 0 {
		firstReq = requests[0]
	}
	reqMu.Unlock()
	wantFirst := "CONNECT target.invalid:443 HTTP/1.1\r\nHost: fixture.invalid:443\r\nUser-Agent: local-test-agent\r\nX-T5-Auth: dummy-fixture-secret\r\n\r\n"
	if firstReq != wantFirst {
		return fmt.Errorf("gateway request = %q, want %q", firstReq, wantFirst)
	}

	echoDest := fmt.Sprintf("127.0.0.1:%d", echoPort)
	if err := doRequest(echoDest, "fallback-ready\n", "one\n", "fallback:one\n"); err != nil {
		return err
	}
	reqMu.Lock()
	count1 := len(requests)
	reqMu.Unlock()
	if count1 != 2 {
		return fmt.Errorf("expected 2 gateway requests after 403 fallback, got %d", count1)
	}
	if err := doRequest(echoDest, "fallback-ready\n", "two\n", "fallback:two\n"); err != nil {
		return err
	}
	reqMu.Lock()
	count2 := len(requests)
	reqMu.Unlock()
	if count2 != 2 {
		return fmt.Errorf("expected cached fallback to skip gateway (still 2), got %d", count2)
	}

	// Half-close test.
	hcConn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", mixedPort), 5*time.Second)
	if err != nil {
		return err
	}
	defer hcConn.Close()
	if _, err := hcConn.Write([]byte("CONNECT half-close.invalid:443 HTTP/1.1\r\nHost: half-close.invalid:443\r\n\r\n")); err != nil {
		return err
	}
	greet, err := readUntil(hcConn, []byte("ready-for-request\n"), 5*time.Second)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(greet), "HTTP/1.1 200 ") {
		return fmt.Errorf("unexpected half-close greeting: %q", string(greet))
	}
	if _, err := hcConn.Write([]byte("request\n")); err != nil {
		return err
	}
	if err := hcConn.(*net.TCPConn).CloseWrite(); err != nil {
		return err
	}
	reply, err := readUntil(hcConn, []byte("after-eof:request\n"), 5*time.Second)
	if err != nil {
		return err
	}
	if string(reply) != "after-eof:request\n" {
		return fmt.Errorf("half-close reply = %q, want %q", string(reply), "after-eof:request\n")
	}

	fmt.Println("Compiled core loopback E2E passed: CONNECT framing, buffered data, TCP half-close, 403 fallback and cache.")
	return nil
}
