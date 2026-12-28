package process

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/sagernet/sing/common/winiphlpapi"

	"golang.org/x/sys/windows"
)

func portToDword(port uint16) uint32 {
	var b [4]byte
	binary.BigEndian.PutUint16(b[:2], port)
	return *(*uint32)(unsafe.Pointer(&b[0]))
}

func addr4ToDword(addr netip.Addr) uint32 {
	b := addr.As4()
	return *(*uint32)(unsafe.Pointer(&b[0]))
}

func TestScanMIBTables(t *testing.T) {
	// TCP4
	{
		rowSize := unsafe.Sizeof(winiphlpapi.MibTcpRowOwnerPid{})
		table := make([]byte, offsetOfMibTcpTableOwnerPid+2*rowSize)
		*(*uint32)(unsafe.Pointer(&table[0])) = 2
		rows := unsafe.Slice((*winiphlpapi.MibTcpRowOwnerPid)(unsafe.Pointer(&table[offsetOfMibTcpTableOwnerPid])), 2)
		rows[0] = winiphlpapi.MibTcpRowOwnerPid{
			DwLocalAddr: addr4ToDword(netip.MustParseAddr("127.0.0.1")),
			DwLocalPort: portToDword(12345),
			DwOwningPid: 4242,
		}
		rows[1] = winiphlpapi.MibTcpRowOwnerPid{
			DwLocalAddr: addr4ToDword(netip.MustParseAddr("10.0.0.2")),
			DwLocalPort: portToDword(54321),
			DwOwningPid: 9001,
		}
		pid, ok := scanTCP4Table(table, netip.MustParseAddrPort("10.0.0.2:54321"))
		if !ok || pid != 9001 {
			t.Fatalf("scanTCP4Table = (%d, %v), want (9001, true)", pid, ok)
		}
		if _, ok := scanTCP4Table(table, netip.MustParseAddrPort("10.0.0.2:9999")); ok {
			t.Fatal("scanTCP4Table matched absent port")
		}
		// Truncated buffer with inflated count must not panic.
		*(*uint32)(unsafe.Pointer(&table[0])) = 9999
		if pid, ok := scanTCP4Table(table, netip.MustParseAddrPort("127.0.0.1:12345")); !ok || pid != 4242 {
			t.Fatalf("scanTCP4Table with clamped count = (%d, %v), want (4242, true)", pid, ok)
		}
	}

	// TCP6
	{
		rowSize := unsafe.Sizeof(winiphlpapi.MibTcp6RowOwnerPid{})
		table := make([]byte, offsetOfMibTcp6TableOwnerPid+rowSize)
		*(*uint32)(unsafe.Pointer(&table[0])) = 1
		rows := unsafe.Slice((*winiphlpapi.MibTcp6RowOwnerPid)(unsafe.Pointer(&table[offsetOfMibTcp6TableOwnerPid])), 1)
		rows[0] = winiphlpapi.MibTcp6RowOwnerPid{
			UcLocalAddr: netip.MustParseAddr("2001:db8::1").As16(),
			DwLocalPort: portToDword(4433),
			DwOwningPid: 7777,
		}
		pid, ok := scanTCP6Table(table, netip.MustParseAddrPort("[2001:db8::1]:4433"))
		if !ok || pid != 7777 {
			t.Fatalf("scanTCP6Table = (%d, %v), want (7777, true)", pid, ok)
		}
	}

	// UDP4 including unspecified 0.0.0.0 fallback and exact-match priority
	{
		rowSize := unsafe.Sizeof(winiphlpapi.MibUdpRowOwnerPid{})
		table := make([]byte, offsetOfMibUdpTableOwnerPid+2*rowSize)
		*(*uint32)(unsafe.Pointer(&table[0])) = 2
		rows := unsafe.Slice((*winiphlpapi.MibUdpRowOwnerPid)(unsafe.Pointer(&table[offsetOfMibUdpTableOwnerPid])), 2)
		rows[0] = winiphlpapi.MibUdpRowOwnerPid{
			DwLocalAddr: addr4ToDword(netip.IPv4Unspecified()),
			DwLocalPort: portToDword(5353),
			DwOwningPid: 8888,
		}
		rows[1] = winiphlpapi.MibUdpRowOwnerPid{
			DwLocalAddr: addr4ToDword(netip.MustParseAddr("192.168.1.10")),
			DwLocalPort: portToDword(5353),
			DwOwningPid: 8899,
		}
		pid, ok := scanUDP4Table(table, netip.MustParseAddrPort("192.168.1.5:5353"))
		if !ok || pid != 8888 {
			t.Fatalf("scanUDP4Table unspecified fallback = (%d, %v), want (8888, true)", pid, ok)
		}
		pid, ok = scanUDP4Table(table, netip.MustParseAddrPort("192.168.1.10:5353"))
		if !ok || pid != 8899 {
			t.Fatalf("scanUDP4Table exact priority = (%d, %v), want (8899, true)", pid, ok)
		}
	}

	// UDP6 including unspecified [::] fallback
	{
		rowSize := unsafe.Sizeof(winiphlpapi.MibUdp6RowOwnerPid{})
		table := make([]byte, offsetOfMibUdp6TableOwnerPid+rowSize)
		*(*uint32)(unsafe.Pointer(&table[0])) = 1
		rows := unsafe.Slice((*winiphlpapi.MibUdp6RowOwnerPid)(unsafe.Pointer(&table[offsetOfMibUdp6TableOwnerPid])), 1)
		rows[0] = winiphlpapi.MibUdp6RowOwnerPid{
			UcLocalAddr: netip.IPv6Unspecified().As16(),
			DwLocalPort: portToDword(5354),
			DwOwningPid: 8889,
		}
		pid, ok := scanUDP6Table(table, netip.MustParseAddrPort("[2001:db8::2]:5354"))
		if !ok || pid != 8889 {
			t.Fatalf("scanUDP6Table unspecified fallback = (%d, %v), want (8889, true)", pid, ok)
		}
	}
}

func TestFetchTablePooledGrowthRetry(t *testing.T) {
	calls := 0
	required := uint32(initialTableBufSize + 8192)
	pid, found, err := fetchTablePooled(
		"MockTable",
		func(buf *byte, size *uint32) error {
			calls++
			if *size < required {
				*size = required
				return windows.ERROR_INSUFFICIENT_BUFFER
			}
			return nil
		},
		func(table []byte) (uint32, bool) {
			if uint32(len(table)) < required {
				t.Fatalf("table len = %d, want >= %d", len(table), required)
			}
			return 1234, true
		},
	)
	if err != nil || !found || pid != 1234 {
		t.Fatalf("fetchTablePooled = (%d, %v, %v), want (1234, true, nil)", pid, found, err)
	}
	if calls != 2 {
		t.Fatalf("fetch calls = %d, want 2", calls)
	}

	// Persistent ERROR_INSUFFICIENT_BUFFER with size=0 must terminate instead of looping until OOM.
	stuckCalls := 0
	if _, _, err := fetchTablePooled(
		"MockStuckTable",
		func(buf *byte, size *uint32) error {
			stuckCalls++
			*size = 0
			return windows.ERROR_INSUFFICIENT_BUFFER
		},
		func(table []byte) (uint32, bool) {
			return 0, false
		},
	); err == nil {
		t.Fatal("expected error for stuck ERROR_INSUFFICIENT_BUFFER")
	}
	if stuckCalls != maxTableFetchAttempts {
		t.Fatalf("stuckCalls = %d, want %d", stuckCalls, maxTableFetchAttempts)
	}
}

func TestPIDPathCacheLifecycleAndConcurrency(t *testing.T) {
	current := time.Unix(1000, 0)
	cache := newPIDPathCache(time.Second, 2)
	cache.now = func() time.Time { return current }

	cache.set(100, `C:\app\a.exe`)
	if got, ok := cache.get(100); !ok || got != `C:\app\a.exe` {
		t.Fatalf("cache.get(100) = (%q, %v), want hit", got, ok)
	}

	current = current.Add(1500 * time.Millisecond)
	if _, ok := cache.get(100); ok {
		t.Fatal("expected expired entry to miss")
	}

	// Evicts expired entries before clearing live ones.
	cache.set(200, `C:\app\b.exe`)
	cache.set(300, `C:\app\c.exe`)
	if got, ok := cache.get(200); !ok || got != `C:\app\b.exe` {
		t.Fatalf("cache.get(200) = (%q, %v), want hit", got, ok)
	}
	if got, ok := cache.get(300); !ok || got != `C:\app\c.exe` {
		t.Fatalf("cache.get(300) = (%q, %v), want hit", got, ok)
	}

	// Exceeding maxSize clears full map cleanly.
	cache.set(400, `C:\app\d.exe`)
	if got, ok := cache.get(400); !ok || got != `C:\app\d.exe` {
		t.Fatalf("cache.get(400) = (%q, %v), want hit", got, ok)
	}

	cache.reset()
	if _, ok := cache.get(400); ok {
		t.Fatal("expected reset to clear cache")
	}

	// Concurrent access under -race.
	liveCache := newPIDPathCache(time.Second, 64)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id uint32) {
			defer wg.Done()
			for i := uint32(0); i < 100; i++ {
				liveCache.set(id*100+i, `C:\app\worker.exe`)
				liveCache.get(id*100 + i)
			}
		}(uint32(g + 1))
	}
	wg.Wait()
}

func TestWindowsSearcherLiveLoopback(t *testing.T) {
	searcher, err := NewSearcher(Config{})
	if err != nil {
		t.Fatalf("NewSearcher: %v", err)
	}
	defer searcher.Close()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	client, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	server := <-accepted
	defer server.Close()

	src := client.LocalAddr().(*net.TCPAddr).AddrPort()
	dst := client.RemoteAddr().(*net.TCPAddr).AddrPort()
	owner, err := searcher.FindProcessInfo(context.Background(), "tcp", src, dst)
	if err != nil {
		t.Fatalf("FindProcessInfo TCP: %v", err)
	}
	if owner.ProcessID != uint32(os.Getpid()) {
		t.Fatalf("TCP ProcessID = %d, want %d", owner.ProcessID, os.Getpid())
	}
	exePath, err := os.Executable()
	if err == nil && !strings.EqualFold(owner.ProcessPath, exePath) {
		t.Fatalf("TCP ProcessPath = %q, want %q", owner.ProcessPath, exePath)
	}

	// Second call hits PID path cache.
	owner2, err := searcher.FindProcessInfo(context.Background(), "tcp", src, dst)
	if err != nil || owner2.ProcessPath != owner.ProcessPath {
		t.Fatalf("cached FindProcessInfo = (%+v, %v), want %q", owner2, err, owner.ProcessPath)
	}

	// UDP live lookup.
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer udpConn.Close()
	udpSrc := udpConn.LocalAddr().(*net.UDPAddr).AddrPort()
	udpOwner, err := searcher.FindProcessInfo(context.Background(), "udp", udpSrc, netip.AddrPort{})
	if err != nil {
		t.Fatalf("FindProcessInfo UDP: %v", err)
	}
	if udpOwner.ProcessID != uint32(os.Getpid()) {
		t.Fatalf("UDP ProcessID = %d, want %d", udpOwner.ProcessID, os.Getpid())
	}
}
