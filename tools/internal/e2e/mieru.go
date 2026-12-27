package e2e

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func unusedUDPPort() (int, error) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return 0, err
	}
	port := c.LocalAddr().(*net.UDPAddr).Port
	_ = c.Close()
	return port, nil
}

func socksConnect(port int) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 10*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		_ = conn.Close()
		return nil, fmt.Errorf("SOCKS negotiation failed: %x", resp)
	}
	return conn, nil
}

func socksRequest(conn net.Conn, command byte, ip net.IP, port uint16) (string, uint16, error) {
	ip4 := ip.To4()
	if ip4 == nil {
		return "", 0, fmt.Errorf("invalid IPv4 address: %v", ip)
	}
	req := make([]byte, 10)
	req[0] = 0x05
	req[1] = command
	req[2] = 0x00
	req[3] = 0x01
	copy(req[4:8], ip4)
	binary.BigEndian.PutUint16(req[8:10], port)
	if _, err := conn.Write(req); err != nil {
		return "", 0, err
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return "", 0, err
	}
	if head[0] != 0x05 || head[1] != 0x00 || head[3] != 0x01 {
		return "", 0, fmt.Errorf("SOCKS request rejected: %x", head)
	}
	addr := make([]byte, 6)
	if _, err := io.ReadFull(conn, addr); err != nil {
		return "", 0, err
	}
	return net.IP(addr[:4]).String(), binary.BigEndian.Uint16(addr[4:6]), nil
}

func exerciseMieruTransport(binaryPath, transport string, tcpEchoPort, udpEchoPort int) error {
	var mieruPort int
	var err error
	if transport == "TCP" {
		mieruPort, err = unusedTCPPort()
	} else {
		mieruPort, err = unusedUDPPort()
	}
	if err != nil {
		return err
	}
	socksPort, err := unusedTCPPort()
	if err != nil {
		return err
	}
	relayPort, err := unusedTCPPort()
	if err != nil {
		return err
	}
	mieruOut := map[string]any{
		"type": "mieru", "tag": "m", "server": "mieru-test.invalid", "server_port": mieruPort,
		"transport": transport, "username": "test-user", "password": "test-password", "detour": "relay",
	}
	if transport == "UDP" {
		mieruOut["domain_resolver"] = map[string]any{"server": "hosts", "strategy": "ipv4_only"}
	}
	cfg := map[string]any{
		"log": map[string]any{"level": "info"},
		"dns": map[string]any{
			"servers": []any{
				map[string]any{
					"type": "hosts", "tag": "hosts",
					"predefined": map[string]any{"mieru-test.invalid": "127.0.0.1"},
				},
			},
		},
		"inbounds": []any{
			map[string]any{
				"type": "mieru", "tag": "server", "listen": "127.0.0.1", "listen_port": mieruPort,
				"reuse_addr": true, "udp_timeout": "30s",
				"transport": transport, "users": []any{map[string]any{"name": "test-user", "password": "test-password"}},
			},
			map[string]any{"type": "socks", "tag": "client", "listen": "127.0.0.1", "listen_port": socksPort},
			map[string]any{"type": "socks", "tag": "relay-in", "listen": "127.0.0.1", "listen_port": relayPort},
		},
		"outbounds": []any{
			mieruOut,
			map[string]any{"type": "socks", "tag": "relay", "server": "127.0.0.1", "server_port": relayPort},
			map[string]any{"type": "direct", "tag": "direct"},
		},
		"route": map[string]any{
			"rules": []any{
				map[string]any{"inbound": []string{"server", "relay-in"}, "outbound": "direct"},
				map[string]any{"inbound": "client", "outbound": "m"},
			},
		},
	}

	tmpDir, err := os.MkdirTemp("", "mieru-e2e-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	cfgPath := filepath.Join(tmpDir, "config.json")
	logPath := filepath.Join(tmpDir, "output.log")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		return err
	}
	logFile, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := exec.Command(binaryPath, "run", "-c", cfgPath)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		return err
	}
	defer stopProcess(cmd)

	dumpLogOnErr := func(e error) error {
		_ = logFile.Sync()
		raw, _ := os.ReadFile(logPath)
		fmt.Fprintln(os.Stderr, string(raw))
		return e
	}

	ready := false
	for range 100 {
		probe, dialErr := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", socksPort), 200*time.Millisecond)
		if dialErr == nil {
			_ = probe.Close()
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		return dumpLogOnErr(errors.New("sing-box SOCKS listener did not start"))
	}

	// TCP echo through mieru + SOCKS detour.
	tcpConn, err := socksConnect(socksPort)
	if err != nil {
		return dumpLogOnErr(err)
	}
	if _, _, err := socksRequest(tcpConn, 1, net.IPv4(127, 0, 0, 1), uint16(tcpEchoPort)); err != nil {
		_ = tcpConn.Close()
		return dumpLogOnErr(err)
	}
	const tcpMsg = "mieru tcp echo"
	if _, err := tcpConn.Write([]byte(tcpMsg)); err != nil {
		_ = tcpConn.Close()
		return dumpLogOnErr(err)
	}
	gotTCP := make([]byte, len(tcpMsg))
	if _, err := io.ReadFull(tcpConn, gotTCP); err != nil {
		_ = tcpConn.Close()
		return dumpLogOnErr(err)
	}
	_ = tcpConn.Close()
	if string(gotTCP) != tcpMsg {
		return dumpLogOnErr(fmt.Errorf("TCP echo mismatch: got %q, want %q", string(gotTCP), tcpMsg))
	}

	// UDP echo through mieru + SOCKS detour.
	ctrlConn, err := socksConnect(socksPort)
	if err != nil {
		return dumpLogOnErr(err)
	}
	defer ctrlConn.Close()
	relayHost, relayUDPPort, err := socksRequest(ctrlConn, 3, net.IPv4zero, 0)
	if err != nil {
		return dumpLogOnErr(err)
	}
	udpConn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP(relayHost), Port: int(relayUDPPort)})
	if err != nil {
		return dumpLogOnErr(err)
	}
	defer udpConn.Close()
	_ = udpConn.SetDeadline(time.Now().Add(10 * time.Second))
	header := make([]byte, 10)
	header[3] = 0x01
	copy(header[4:8], net.IPv4(127, 0, 0, 1).To4())
	binary.BigEndian.PutUint16(header[8:10], uint16(udpEchoPort))
	packet := append(header, []byte("mieru udp echo")...)
	if _, err := udpConn.Write(packet); err != nil {
		return dumpLogOnErr(err)
	}
	recvBuf := make([]byte, 65536)
	n, err := udpConn.Read(recvBuf)
	if err != nil {
		return dumpLogOnErr(err)
	}
	if !bytes.Equal(recvBuf[:n], packet) {
		return dumpLogOnErr(fmt.Errorf("UDP echo mismatch: got %x, want %x", recvBuf[:n], packet))
	}

	_ = logFile.Sync()
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		return err
	}
	relayAction := "inbound connection to"
	relayDest := fmt.Sprintf("mieru-test.invalid:%d", mieruPort)
	if transport == "UDP" {
		relayAction = "inbound packet connection to"
		relayDest = fmt.Sprintf("127.0.0.1:%d", mieruPort)
	}
	expectedLog := "inbound/socks[relay-in]: " + relayAction + " " + relayDest
	if !strings.Contains(string(logBytes), expectedLog) {
		return dumpLogOnErr(fmt.Errorf("traffic did not pass through the SOCKS detour with expected log %q", expectedLog))
	}
	fmt.Printf("%s transport: TCP and UDP through mieru and SOCKS detour passed\n", transport)
	return nil
}

// RunMieru exercises mieru TCP and UDP inbound/outbound + SOCKS detour over loopback.
func RunMieru(binaryPath string) error {
	binary, err := filepath.Abs(binaryPath)
	if err != nil {
		return err
	}
	tcpEcho, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer tcpEcho.Close()
	go func() {
		for {
			c, err := tcpEcho.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	udpEcho, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return err
	}
	defer udpEcho.Close()
	go func() {
		buf := make([]byte, 65536)
		for {
			n, addr, err := udpEcho.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = udpEcho.WriteToUDP(buf[:n], addr)
		}
	}()

	tcpPort := tcpEcho.Addr().(*net.TCPAddr).Port
	udpPort := udpEcho.LocalAddr().(*net.UDPAddr).Port
	for _, transport := range []string{"TCP", "UDP"} {
		if err := exerciseMieruTransport(binary, transport, tcpPort, udpPort); err != nil {
			return err
		}
	}
	return nil
}

// RunCLI executes `e2e <baidu|mieru|tsubasa> <compiled-sing-box>`.
func RunCLI(args []string) error {
	if len(args) != 2 {
		return errors.New("Usage: baiductl e2e <baidu|mieru|tsubasa> <compiled-sing-box>")
	}
	switch args[0] {
	case "baidu":
		return RunBaidu(args[1])
	case "mieru":
		return RunMieru(args[1])
	case "tsubasa":
		return RunTsubasa(args[1])
	default:
		return fmt.Errorf("Unknown e2e suite: %s", args[0])
	}
}
