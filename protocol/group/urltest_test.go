package group

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/urltest"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/observable"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

type testOutbound struct {
	tag  string
	dial func(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error)
}

func (o *testOutbound) Type() string                                      { return "test" }
func (o *testOutbound) Tag() string                                       { return o.tag }
func (o *testOutbound) Network() []string                                 { return []string{N.NetworkTCP} }
func (o *testOutbound) Dependencies() []string                            { return nil }
func (o *testOutbound) DialContext(ctx context.Context, n string, d M.Socksaddr) (net.Conn, error) {
	return o.dial(ctx, n, d)
}
func (o *testOutbound) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, context.Canceled
}

type testOutboundGroup struct {
	tag      string
	all      []string
	selected adapter.Outbound
}

func (g *testOutboundGroup) Type() string           { return "selector" }
func (g *testOutboundGroup) Tag() string            { return g.tag }
func (g *testOutboundGroup) Network() []string      { return []string{N.NetworkTCP} }
func (g *testOutboundGroup) Dependencies() []string { return g.all }
func (g *testOutboundGroup) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return nil, context.Canceled
}
func (g *testOutboundGroup) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	return nil, context.Canceled
}
func (g *testOutboundGroup) All() []string                   { return g.all }
func (g *testOutboundGroup) Selected(string) adapter.Outbound { return g.selected }
func (g *testOutboundGroup) AttachConnection(io.Closer) func() {
	return func() {}
}

type testOutboundManager struct {
	outbounds map[string]adapter.Outbound
	order     []adapter.Outbound
}

func (m *testOutboundManager) Start(adapter.StartStage, *adapter.Scope) error { return nil }
func (m *testOutboundManager) Close() error                   { return nil }
func (m *testOutboundManager) Outbounds() []adapter.Outbound  { return m.order }
func (m *testOutboundManager) Outbound(tag string) (adapter.Outbound, bool) {
	ob, ok := m.outbounds[tag]
	return ob, ok
}
func (m *testOutboundManager) Default() adapter.Outbound {
	if len(m.order) == 0 {
		return nil
	}
	return m.order[0]
}
func (m *testOutboundManager) Create(context.Context, adapter.Router, log.ContextLogger, string, string, any) error {
	return nil
}

func newTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	return server, server.URL
}

func newFastOutbound(tag string, addr string) *testOutbound {
	return &testOutbound{
		tag: tag,
		dial: func(ctx context.Context, network string, _ M.Socksaddr) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
}

func newBlockingOutbound(tag string, release <-chan struct{}, started chan<- struct{}) *testOutbound {
	return &testOutbound{
		tag: tag,
		dial: func(ctx context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
				return nil, context.DeadlineExceeded
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
}

func waitForFastHistory(t *testing.T, history *urltest.HistoryStorage, updates <-chan struct{}, tag string, done <-chan map[string]uint16) *adapter.URLTestHistory {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		if h := history.LoadURLTestHistory(tag); h != nil {
			return h
		}
		select {
		case <-updates:
		case <-done:
			t.Fatalf("URLTest finished before %q was stored in history", tag)
		case <-timer.C:
			t.Fatalf("timed out waiting for %q history update while slow node is blocked", tag)
		}
	}
}

func TestURLTestOutboundsStreamsHealthyBeforeSlowNodeFinishes(t *testing.T) {
	server, url := newTestServer(t)
	history := urltest.NewHistoryStorage()
	defer history.Close()

	subscriber := observable.NewSubscriber[struct{}](1)
	defer subscriber.Close()
	observer := observable.NewObserver(subscriber, 1)
	updates, _, err := observer.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer observer.UnSubscribe(updates)
	history.AddUpdateHook(subscriber)

	history.StoreURLTestHistory("slow", &adapter.URLTestHistory{
		Time:  time.Now(),
		Delay: 999,
	})
	// Drain the initial notification triggered by pre-populating stale history.
	select {
	case <-updates:
	default:
	}

	releaseSlow := make(chan struct{})
	slowStarted := make(chan struct{}, 1)
	fast := newFastOutbound("fast", server.Listener.Addr().String())
	slow := newBlockingOutbound("slow", releaseSlow, slowStarted)
	manager := &testOutboundManager{
		outbounds: map[string]adapter.Outbound{"fast": fast, "slow": slow},
		order:     []adapter.Outbound{slow, fast},
	}

	done := make(chan map[string]uint16, 1)
	go func() {
		done <- URLTestOutbounds(context.Background(), manager, history, log.NewNOPFactory().Logger(), []adapter.Outbound{slow, fast}, url, 0, true)
	}()

	<-slowStarted
	fastHistory := waitForFastHistory(t, history, updates, "fast", done)
	if fastHistory == nil {
		t.Fatal("expected fast outbound history before slow node finished")
	}
	select {
	case <-done:
		t.Fatal("URLTestOutbounds returned before slow node was released")
	default:
	}

	close(releaseSlow)
	result := <-done
	if history.LoadURLTestHistory("slow") != nil {
		t.Fatal("expected stale history for slow outbound to be deleted")
	}
	if _, ok := result["fast"]; !ok {
		t.Fatalf("expected fast delay in result map, got %v", result)
	}
	if _, ok := result["slow"]; ok {
		t.Fatalf("did not expect slow node in result map, got %v", result)
	}
}

func TestURLTestOutboundsNestedSelectorStreamsAndReturnsGroupDelay(t *testing.T) {
	server, url := newTestServer(t)
	history := urltest.NewHistoryStorage()
	defer history.Close()

	subscriber := observable.NewSubscriber[struct{}](1)
	defer subscriber.Close()
	observer := observable.NewObserver(subscriber, 1)
	updates, _, err := observer.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer observer.UnSubscribe(updates)
	history.AddUpdateHook(subscriber)

	releaseSlow := make(chan struct{})
	slowStarted := make(chan struct{}, 1)
	fast := newFastOutbound("fast", server.Listener.Addr().String())
	slow := newBlockingOutbound("slow", releaseSlow, slowStarted)
	selector := &testOutboundGroup{
		tag:      "group",
		all:      []string{"slow", "fast"},
		selected: fast,
	}
	manager := &testOutboundManager{
		outbounds: map[string]adapter.Outbound{
			"fast":  fast,
			"slow":  slow,
			"group": selector,
		},
		order: []adapter.Outbound{selector, slow, fast},
	}

	done := make(chan map[string]uint16, 1)
	go func() {
		done <- URLTestOutbounds(context.Background(), manager, history, log.NewNOPFactory().Logger(), []adapter.Outbound{selector}, url, 0, true)
	}()

	<-slowStarted
	waitForFastHistory(t, history, updates, "fast", done)
	select {
	case <-done:
		t.Fatal("URLTestOutbounds returned before nested slow node was released")
	default:
	}

	close(releaseSlow)
	result := <-done
	if _, ok := result["fast"]; !ok {
		t.Fatalf("expected fast delay in result map, got %v", result)
	}
	if _, ok := result["group"]; !ok {
		t.Fatalf("expected nested selector group delay in result map, got %v", result)
	}
}

func TestURLTestGroupStreamsHistoryAndSelectsFastNode(t *testing.T) {
	server, url := newTestServer(t)
	history := urltest.NewHistoryStorage()
	defer history.Close()

	subscriber := observable.NewSubscriber[struct{}](1)
	defer subscriber.Close()
	observer := observable.NewObserver(subscriber, 1)
	updates, _, err := observer.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer observer.UnSubscribe(updates)
	history.AddUpdateHook(subscriber)

	ctx := service.ContextWithPtr(context.Background(), history)
	ctx = pause.WithDefaultManager(ctx)

	releaseSlow := make(chan struct{})
	slowStarted := make(chan struct{}, 1)
	fast := newFastOutbound("fast", server.Listener.Addr().String())
	slow := newBlockingOutbound("slow", releaseSlow, slowStarted)
	manager := &testOutboundManager{
		outbounds: map[string]adapter.Outbound{"fast": fast, "slow": slow},
		order:     []adapter.Outbound{slow, fast},
	}

	urlTestGroup, err := NewURLTestGroup(ctx, manager, log.NewNOPFactory().Logger(), []adapter.Outbound{slow, fast}, url, 0, 50, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer urlTestGroup.Close()

	done := make(chan map[string]uint16, 1)
	go func() {
		result, _ := urlTestGroup.URLTest(ctx)
		done <- result
	}()

	<-slowStarted
	waitForFastHistory(t, history, updates, "fast", done)
	select {
	case <-done:
		t.Fatal("URLTestGroup.URLTest returned before slow node was released")
	default:
	}

	close(releaseSlow)
	result := <-done
	if _, ok := result["fast"]; !ok {
		t.Fatalf("expected fast delay in result map, got %v", result)
	}
	selected, ok := urlTestGroup.Select(N.NetworkTCP)
	if !ok || selected == nil || selected.Tag() != "fast" {
		t.Fatalf("expected selected outbound fast, got selected=%v ok=%v", selected, ok)
	}
}

func TestURLTestOutboundsStaleTimeoutDoesNotOverwriteNewerSuccess(t *testing.T) {
	server, url := newTestServer(t)
	history := urltest.NewHistoryStorage()
	defer history.Close()

	releaseSlow := make(chan struct{})
	slowStarted := make(chan struct{}, 1)
	slow := newBlockingOutbound("node", releaseSlow, slowStarted)
	fast := newFastOutbound("node", server.Listener.Addr().String())
	slowManager := &testOutboundManager{
		outbounds: map[string]adapter.Outbound{"node": slow},
		order:     []adapter.Outbound{slow},
	}
	fastManager := &testOutboundManager{
		outbounds: map[string]adapter.Outbound{"node": fast},
		order:     []adapter.Outbound{fast},
	}

	doneSlow := make(chan map[string]uint16, 1)
	go func() {
		doneSlow <- URLTestOutbounds(context.Background(), slowManager, history, log.NewNOPFactory().Logger(), []adapter.Outbound{slow}, url, 0, true)
	}()

	<-slowStarted
	time.Sleep(2 * time.Millisecond)

	fastResult := URLTestOutbounds(context.Background(), fastManager, history, log.NewNOPFactory().Logger(), []adapter.Outbound{fast}, url, 0, true)
	if _, ok := fastResult["node"]; !ok {
		t.Fatalf("expected fast batch to record node delay, got %v", fastResult)
	}
	fresh := history.LoadURLTestHistory("node")
	if fresh == nil {
		t.Fatal("expected fresh history entry after fast batch")
	}

	close(releaseSlow)
	<-doneSlow

	after := history.LoadURLTestHistory("node")
	if after == nil {
		t.Fatal("stale timeout deleted newer successful URLTest history")
	}
	if !after.Time.Equal(fresh.Time) || after.Delay != fresh.Delay {
		t.Fatalf("expected history to remain %+v, got %+v", fresh, after)
	}
}

var _ adapter.Outbound = (*testOutbound)(nil)
var _ adapter.OutboundGroup = (*testOutboundGroup)(nil)
var _ adapter.OutboundManager = (*testOutboundManager)(nil)
var _ = option.URLTestOutboundOptions{}
