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

func exerciseTsubasaMode(binaryPath, name string, outExtra map[string]any, useDetour bool, tcpEchoPort, udpEchoPort int) error {
	tsubasaPort, err := unusedUDPPort()
	if err != nil {
		return err
	}
	socksPort, err := unusedTCPPort()
	if err != nil {
		return err
	}
	var relayPort int
	if useDetour {
		relayPort, err = unusedTCPPort()
		if err != nil {
			return err
		}
	}

	tsubasaOut := map[string]any{
		"type":            "tsubasa",
		"tag":             "tsubasa-out",
		"server":          "tsubasa-test.invalid",
		"server_port":     tsubasaPort,
		"password":        "tsubasa-e2e-user-secret",
		"domain_resolver": map[string]any{"server": "hosts", "strategy": "ipv4_only"},
		"fec":             map[string]any{"enabled": true, "harq": true},
	}
	if useDetour {
		tsubasaOut["detour"] = "relay"
	}
	for k, v := range outExtra {
		tsubasaOut[k] = v
	}

	inbounds := []any{
		map[string]any{
			"type":        "tsubasa",
			"tag":         "tsubasa-in",
			"listen":      "127.0.0.1",
			"listen_port": tsubasaPort,
			"users": []any{
				map[string]any{"name": "e2e-user", "password": "tsubasa-e2e-user-secret"},
			},
		},
		map[string]any{"type": "socks", "tag": "client", "listen": "127.0.0.1", "listen_port": socksPort},
	}
	outbounds := []any{
		tsubasaOut,
		map[string]any{"type": "direct", "tag": "direct"},
	}
	directInbounds := []string{"tsubasa-in"}
	if useDetour {
		inbounds = append(inbounds, map[string]any{"type": "socks", "tag": "relay-in", "listen": "127.0.0.1", "listen_port": relayPort})
		outbounds = append(outbounds, map[string]any{"type": "socks", "tag": "relay", "server": "127.0.0.1", "server_port": relayPort})
		directInbounds = append(directInbounds, "relay-in")
	}

	cfg := map[string]any{
		"log": map[string]any{"level": "info"},
		"dns": map[string]any{
			"servers": []any{
				map[string]any{
					"type": "hosts", "tag": "hosts",
					"predefined": map[string]any{"tsubasa-test.invalid": "127.0.0.1"},
				},
			},
		},
		"inbounds":  inbounds,
		"outbounds": outbounds,
		"route": map[string]any{
			"rules": []any{
				map[string]any{"inbound": directInbounds, "outbound": "direct"},
				map[string]any{"inbound": "client", "outbound": "tsubasa-out"},
			},
		},
	}

	tmpDir, err := os.MkdirTemp("", "tsubasa-e2e-*")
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

	// TCP echo through SOCKS -> tsubasa outbound -> (optional SOCKS detour) -> tsubasa inbound -> direct.
	tcpConn, err := socksConnect(socksPort)
	if err != nil {
		return dumpLogOnErr(err)
	}
	if _, _, err := socksRequest(tcpConn, 1, net.IPv4(127, 0, 0, 1), uint16(tcpEchoPort)); err != nil {
		_ = tcpConn.Close()
		return dumpLogOnErr(err)
	}
	const tcpMsg = "tsubasa tcp echo payload"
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

	// UDP echo through SOCKS UDP ASSOCIATE -> tsubasa outbound -> (optional SOCKS detour) -> tsubasa inbound -> direct.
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
	packet := append(header, []byte("tsubasa udp echo payload")...)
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
	logText := string(logBytes)
	if !strings.Contains(logText, "[e2e-user] inbound connection from") ||
		!strings.Contains(logText, "[e2e-user] inbound packet connection from") {
		return dumpLogOnErr(errors.New("expected tsubasa inbound user-attributed TCP and UDP logs"))
	}
	if useDetour {
		expectedLog := fmt.Sprintf("inbound/socks[relay-in]: inbound packet connection to 127.0.0.1:%d", tsubasaPort)
		if !strings.Contains(logText, expectedLog) {
			return dumpLogOnErr(fmt.Errorf("traffic did not pass through the SOCKS detour with expected log %q", expectedLog))
		}
	}
	fmt.Printf("tsubasa %s: TCP and UDP loopback E2E passed\n", name)
	return nil
}

// RunTsubasa exercises tsubasa inbound and outbound TCP/UDP over loopback,
// including obfs multipath, QUIC mimic look, and native SOCKS detour chaining.
func RunTsubasa(binaryPath string) error {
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

	if err := exerciseTsubasaMode(binary, "obfs", map[string]any{"obfs": true, "paths": 2}, false, tcpPort, udpPort); err != nil {
		return err
	}
	if err := exerciseTsubasaMode(binary, "quic-look", map[string]any{"look": "quic", "look_name": "www.example.com"}, false, tcpPort, udpPort); err != nil {
		return err
	}
	if err := exerciseTsubasaMode(binary, "detour-socks", map[string]any{"obfs": true}, true, tcpPort, udpPort); err != nil {
		return err
	}
	return nil
}
