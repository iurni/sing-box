package process

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/sagernet/sing-box/adapter"
	E "github.com/sagernet/sing/common/exceptions"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/winiphlpapi"

	"golang.org/x/sys/windows"
)

const (
	initialProcessPathBufLen = 512
	initialTableBufSize      = 64 * 1024
	maxPooledTableBufSize    = 4 * 1024 * 1024
	maxTableBufSize          = 64 * 1024 * 1024
	maxTableFetchAttempts    = 8
	pidPathCacheTTL          = 200 * time.Millisecond
	pidPathCacheMaxEntries   = 512

	offsetOfMibTcpTableOwnerPid  = unsafe.Offsetof(winiphlpapi.MibTcpTableOwnerPid{}.Table)
	offsetOfMibTcp6TableOwnerPid = unsafe.Offsetof(winiphlpapi.MibTcp6TableOwnerPid{}.Table)
	offsetOfMibUdpTableOwnerPid  = unsafe.Offsetof(winiphlpapi.MibUdpTableOwnerPid{}.Table)
	offsetOfMibUdp6TableOwnerPid = unsafe.Offsetof(winiphlpapi.MibUdp6TableOwnerPid{}.Table)
)

var (
	modiphlpapi             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = modiphlpapi.NewProc("GetExtendedTcpTable")
	procGetExtendedUdpTable = modiphlpapi.NewProc("GetExtendedUdpTable")

	ipTableBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, initialTableBufSize)
			return &buf
		},
	}
)

var _ Searcher = (*windowsSearcher)(nil)

type pidPathCacheEntry struct {
	path      string
	expiresAt time.Time
}

type pidPathCache struct {
	mu      sync.RWMutex
	entries map[uint32]pidPathCacheEntry
	ttl     time.Duration
	maxSize int
	now     func() time.Time
}

func newPIDPathCache(ttl time.Duration, maxSize int) *pidPathCache {
	return &pidPathCache{
		entries: make(map[uint32]pidPathCacheEntry),
		ttl:     ttl,
		maxSize: maxSize,
		now:     time.Now,
	}
}

func (c *pidPathCache) get(pid uint32) (string, bool) {
	now := c.now()
	c.mu.RLock()
	entry, ok := c.entries[pid]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return "", false
	}
	return entry.path, true
}

func (c *pidPathCache) set(pid uint32, path string) {
	now := c.now()
	c.mu.Lock()
	if len(c.entries) >= c.maxSize {
		for k, entry := range c.entries {
			if !now.Before(entry.expiresAt) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= c.maxSize {
			clear(c.entries)
		}
	}
	c.entries[pid] = pidPathCacheEntry{
		path:      path,
		expiresAt: now.Add(c.ttl),
	}
	c.mu.Unlock()
}

func (c *pidPathCache) reset() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

type windowsSearcher struct {
	pathCache *pidPathCache
}

func NewSearcher(_ Config) (Searcher, error) {
	err := initWin32API()
	if err != nil {
		return nil, E.Cause(err, "init win32 api")
	}
	return &windowsSearcher{
		pathCache: newPIDPathCache(pidPathCacheTTL, pidPathCacheMaxEntries),
	}, nil
}

func initWin32API() error {
	if err := modiphlpapi.Load(); err != nil {
		return err
	}
	if err := procGetExtendedTcpTable.Find(); err != nil {
		return err
	}
	if err := procGetExtendedUdpTable.Find(); err != nil {
		return err
	}
	return nil
}

func (s *windowsSearcher) ResetCache() {
	if s.pathCache != nil {
		s.pathCache.reset()
	}
}

func (s *windowsSearcher) Close() error {
	s.ResetCache()
	return nil
}

func (s *windowsSearcher) FindProcessInfo(ctx context.Context, network string, source netip.AddrPort, destination netip.AddrPort) (*adapter.ConnectionOwner, error) {
	pid, err := findPidPooled(network, source)
	if err != nil {
		return nil, err
	}
	path, err := s.lookupProcessPath(pid)
	if err != nil {
		return &adapter.ConnectionOwner{ProcessID: pid, UserId: -1}, err
	}
	return &adapter.ConnectionOwner{ProcessID: pid, ProcessPath: path, UserId: -1}, nil
}

func (s *windowsSearcher) lookupProcessPath(pid uint32) (string, error) {
	switch pid {
	case 0:
		return ":System Idle Process", nil
	case 4:
		return ":System", nil
	}
	if s.pathCache != nil {
		if path, ok := s.pathCache.get(pid); ok {
			return path, nil
		}
	}
	path, err := getProcessPath(pid)
	if err != nil {
		return "", err
	}
	if s.pathCache != nil {
		s.pathCache.set(pid, path)
	}
	return path, nil
}

func getExtendedTcpTable(pTcpTable *byte, pdwSize *uint32, ulAf uint64, tableClass uint32) error {
	r0, _, _ := syscall.SyscallN(
		procGetExtendedTcpTable.Addr(),
		uintptr(unsafe.Pointer(pTcpTable)),
		uintptr(unsafe.Pointer(pdwSize)),
		0,
		uintptr(ulAf),
		uintptr(tableClass),
		0,
	)
	if r0 != 0 {
		return syscall.Errno(r0)
	}
	return nil
}

func getExtendedUdpTable(pUdpTable *byte, pdwSize *uint32, ulAf uint64, tableClass uint32) error {
	r0, _, _ := syscall.SyscallN(
		procGetExtendedUdpTable.Addr(),
		uintptr(unsafe.Pointer(pUdpTable)),
		uintptr(unsafe.Pointer(pdwSize)),
		0,
		uintptr(ulAf),
		uintptr(tableClass),
		0,
	)
	if r0 != 0 {
		return syscall.Errno(r0)
	}
	return nil
}

func fetchTablePooled(
	syscallName string,
	fetch func(buf *byte, size *uint32) error,
	scan func(table []byte) (uint32, bool),
) (uint32, bool, error) {
	bufPtr := ipTableBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer func() {
		if cap(buf) <= maxPooledTableBufSize {
			*bufPtr = buf[:cap(buf)]
			ipTableBufPool.Put(bufPtr)
		}
	}()
	for range maxTableFetchAttempts {
		if len(buf) == 0 {
			buf = make([]byte, initialTableBufSize)
		}
		size := uint32(len(buf))
		err := fetch(&buf[0], &size)
		if err != nil {
			if errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
				needed := uint64(size)
				// Add headroom so concurrent socket creation does not force another retry.
				nextCap := needed + needed/4 + 4096
				if nextCap <= uint64(len(buf)) {
					nextCap = uint64(len(buf)) * 2
				}
				if nextCap > maxTableBufSize {
					if needed > maxTableBufSize {
						return 0, false, os.NewSyscallError(syscallName, err)
					}
					nextCap = maxTableBufSize
				}
				buf = make([]byte, int(nextCap))
				continue
			}
			return 0, false, os.NewSyscallError(syscallName, err)
		}
		pid, found := scan(buf)
		return pid, found, nil
	}
	return 0, false, os.NewSyscallError(syscallName, windows.ERROR_INSUFFICIENT_BUFFER)
}

func findPidPooled(network string, source netip.AddrPort) (uint32, error) {
	source = netip.AddrPortFrom(source.Addr().Unmap(), source.Port())
	var (
		pid   uint32
		found bool
		err   error
	)
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		if source.Addr().Is4() {
			pid, found, err = fetchTablePooled(
				"GetExtendedTcpTable",
				func(buf *byte, size *uint32) error {
					return getExtendedTcpTable(buf, size, windows.AF_INET, winiphlpapi.TcpTableOwnerPidConnections)
				},
				func(table []byte) (uint32, bool) {
					return scanTCP4Table(table, source)
				},
			)
		} else {
			pid, found, err = fetchTablePooled(
				"GetExtendedTcpTable",
				func(buf *byte, size *uint32) error {
					return getExtendedTcpTable(buf, size, windows.AF_INET6, winiphlpapi.TcpTableOwnerPidConnections)
				},
				func(table []byte) (uint32, bool) {
					return scanTCP6Table(table, source)
				},
			)
		}
	case N.NetworkUDP:
		if source.Addr().Is4() {
			pid, found, err = fetchTablePooled(
				"GetExtendedUdpTable",
				func(buf *byte, size *uint32) error {
					return getExtendedUdpTable(buf, size, windows.AF_INET, winiphlpapi.UdpTableOwnerPid)
				},
				func(table []byte) (uint32, bool) {
					return scanUDP4Table(table, source)
				},
			)
		} else {
			pid, found, err = fetchTablePooled(
				"GetExtendedUdpTable",
				func(buf *byte, size *uint32) error {
					return getExtendedUdpTable(buf, size, windows.AF_INET6, winiphlpapi.UdpTableOwnerPid)
				},
				func(table []byte) (uint32, bool) {
					return scanUDP6Table(table, source)
				},
			)
		}
	}
	if err != nil {
		return 0, err
	}
	if found {
		return pid, nil
	}
	return 0, E.New("process not found for ", source)
}

func tableEntryCount(table []byte, offset uintptr, rowSize uintptr) int {
	if uintptr(len(table)) < offset {
		return 0
	}
	numEntries := uint64(*(*uint32)(unsafe.Pointer(&table[0])))
	maxEntries := uint64(uintptr(len(table))-offset) / uint64(rowSize)
	if numEntries > maxEntries {
		numEntries = maxEntries
	}
	return int(numEntries)
}

func scanTCP4Table(table []byte, source netip.AddrPort) (uint32, bool) {
	count := tableEntryCount(table, offsetOfMibTcpTableOwnerPid, unsafe.Sizeof(winiphlpapi.MibTcpRowOwnerPid{}))
	if count == 0 {
		return 0, false
	}
	sourcePort := source.Port()
	sourceAddr := source.Addr()
	rows := unsafe.Slice((*winiphlpapi.MibTcpRowOwnerPid)(unsafe.Pointer(&table[offsetOfMibTcpTableOwnerPid])), count)
	for i := range rows {
		row := &rows[i]
		if winiphlpapi.DwordToPort(row.DwLocalPort) != sourcePort {
			continue
		}
		if winiphlpapi.DwordToAddr(row.DwLocalAddr) == sourceAddr {
			return row.DwOwningPid, true
		}
	}
	return 0, false
}

func scanTCP6Table(table []byte, source netip.AddrPort) (uint32, bool) {
	count := tableEntryCount(table, offsetOfMibTcp6TableOwnerPid, unsafe.Sizeof(winiphlpapi.MibTcp6RowOwnerPid{}))
	if count == 0 {
		return 0, false
	}
	sourcePort := source.Port()
	sourceAddr := source.Addr()
	rows := unsafe.Slice((*winiphlpapi.MibTcp6RowOwnerPid)(unsafe.Pointer(&table[offsetOfMibTcp6TableOwnerPid])), count)
	for i := range rows {
		row := &rows[i]
		if winiphlpapi.DwordToPort(row.DwLocalPort) != sourcePort {
			continue
		}
		if netip.AddrFrom16(row.UcLocalAddr) == sourceAddr {
			return row.DwOwningPid, true
		}
	}
	return 0, false
}

func scanUDP4Table(table []byte, source netip.AddrPort) (uint32, bool) {
	count := tableEntryCount(table, offsetOfMibUdpTableOwnerPid, unsafe.Sizeof(winiphlpapi.MibUdpRowOwnerPid{}))
	if count == 0 {
		return 0, false
	}
	sourcePort := source.Port()
	sourceAddr := source.Addr()
	var (
		wildcardPid uint32
		hasWildcard bool
	)
	rows := unsafe.Slice((*winiphlpapi.MibUdpRowOwnerPid)(unsafe.Pointer(&table[offsetOfMibUdpTableOwnerPid])), count)
	for i := range rows {
		row := &rows[i]
		if winiphlpapi.DwordToPort(row.DwLocalPort) != sourcePort {
			continue
		}
		localAddr := winiphlpapi.DwordToAddr(row.DwLocalAddr)
		if localAddr == sourceAddr {
			return row.DwOwningPid, true
		}
		if !hasWildcard && localAddr == netip.IPv4Unspecified() {
			wildcardPid = row.DwOwningPid
			hasWildcard = true
		}
	}
	return wildcardPid, hasWildcard
}

func scanUDP6Table(table []byte, source netip.AddrPort) (uint32, bool) {
	count := tableEntryCount(table, offsetOfMibUdp6TableOwnerPid, unsafe.Sizeof(winiphlpapi.MibUdp6RowOwnerPid{}))
	if count == 0 {
		return 0, false
	}
	sourcePort := source.Port()
	sourceAddr := source.Addr()
	var (
		wildcardPid uint32
		hasWildcard bool
	)
	rows := unsafe.Slice((*winiphlpapi.MibUdp6RowOwnerPid)(unsafe.Pointer(&table[offsetOfMibUdp6TableOwnerPid])), count)
	for i := range rows {
		row := &rows[i]
		if winiphlpapi.DwordToPort(row.DwLocalPort) != sourcePort {
			continue
		}
		localAddr := netip.AddrFrom16(row.UcLocalAddr)
		if localAddr == sourceAddr {
			return row.DwOwningPid, true
		}
		if !hasWildcard && localAddr == netip.IPv6Unspecified() {
			wildcardPid = row.DwOwningPid
			hasWildcard = true
		}
	}
	return wildcardPid, hasWildcard
}

func getProcessPath(pid uint32) (string, error) {
	switch pid {
	case 0:
		return ":System Idle Process", nil
	case 4:
		return ":System", nil
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	var stackBuf [initialProcessPathBufLen]uint16
	size := uint32(len(stackBuf))
	err = windows.QueryFullProcessImageName(handle, 0, &stackBuf[0], &size)
	if err == nil {
		return windows.UTF16ToString(stackBuf[:size]), nil
	}
	if err != windows.ERROR_INSUFFICIENT_BUFFER {
		return "", err
	}
	return getLongProcessPath(handle)
}

// Keep the MAX_LONG_PATH fallback out-of-line so its 64 KiB buffer does not
// inflate getProcessPath's stack frame on the hot path.
//
//go:noinline
func getLongProcessPath(handle windows.Handle) (string, error) {
	size := uint32(syscall.MAX_LONG_PATH)
	buf := make([]uint16, syscall.MAX_LONG_PATH)
	err := windows.QueryFullProcessImageName(handle, 0, &buf[0], &size)
	if err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:size]), nil
}
